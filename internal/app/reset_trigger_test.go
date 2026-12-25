package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeprecated/usagent/internal/config"
	"github.com/jeprecated/usagent/internal/model"
	"github.com/jeprecated/usagent/internal/providers"
)

const testLeadMs = int64(20 * time.Minute / time.Millisecond)

func expiryFixture(t *testing.T) *resetFixture {
	t.Helper()
	f := newResetFixture(t)
	f.now = time.Date(2031, 4, 5, 6, 0, 0, 0, time.UTC)
	f.app.resetNow = func() time.Time { return f.now }
	f.usage.Store(weeklyUsage(39))
	f.credits.Store(`{"available_count":6,"credits":[
		{"id":"expired","status":"available","expires_at":"2031-04-05T06:00:00Z"},
		{"id":"unknown","status":"available","expires_at":"bad"},
		{"id":"limit","status":"available","expires_at":"2031-04-05T06:15:00Z","use_requires_limit":true},
		{"id":"blocked","status":"available","expires_at":"2031-04-05T06:12:00Z","usable_now":false},
		{"id":"later","status":"available","expires_at":"2031-07-01T00:00:00Z"},
		{"id":"target","status":"available","expires_at":"2031-04-05T08:30:00+02:00"}]}`)
	if _, err := f.app.ArmChatGPTResetOnce(f.now, testLeadMs); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestResetExpiryDeadlineAndRestart(t *testing.T) {
	f := expiryFixture(t)
	due := f.now.Add(10 * time.Minute)
	f.now = due.Add(-time.Nanosecond)
	f.refresh()
	s := f.state()
	if s.Status != "armed" || s.CreditID != "" || s.ExpiryTriggerAt != due.UnixMilli() || s.CreditExpiresAt != due.UnixMilli()+testLeadMs || f.posts.Load() != 0 {
		t.Fatalf("premature spend or wrong deadline: %+v", s)
	}
	if _, err := f.app.ArmChatGPTResetOnce(f.now, 0); err != nil || f.state() != s {
		t.Fatal("repeated arm changed the trigger")
	}
	if _, err := f.app.ArmChatGPTResetOnce(f.now, 2*testLeadMs); err == nil || f.state() != s {
		t.Fatal("changed the lead without a cancel")
	}
	f.restart(true)
	f.app.resetNow = func() time.Time { return due }
	f.refresh()
	if s := f.state(); s.Status != "consumed" || s.CreditID != "target" || s.TriggeredBy != "credit-expiry" || s.ExpiryLeadMs != testLeadMs {
		t.Fatalf("at deadline: %+v", s)
	}
	f.usage.Store(weeklyUsage(100))
	f.restart(true)
	f.refresh()
	if f.posts.Load() != 1 {
		t.Fatal("second trigger reused the authorization")
	}
}

func TestResetExpiryZeroFirstAndConcurrentTriggers(t *testing.T) {
	for _, offset := range []time.Duration{0, 10 * time.Minute} {
		t.Run(offset.String(), func(t *testing.T) {
			f := expiryFixture(t)
			f.now = f.now.Add(offset)
			f.usage.Store(weeklyUsage(100))
			var wg sync.WaitGroup
			for i := 0; i < 6; i++ {
				a := New(f.app.Cfg, f.app.Logger)
				a.EnableResetOnce()
				a.resetNow = func() time.Time { return f.now }
				wg.Add(1)
				go func() {
					defer wg.Done()
					a.RefreshOne(context.Background(), a.chatGPTProvider(), f.now)
				}()
			}
			wg.Wait()
			if s := f.state(); s.Status != "consumed" || s.CreditID != "limit" || s.TriggeredBy != "weekly-zero" || f.posts.Load() != 1 {
				t.Fatalf("posts=%d state=%+v", f.posts.Load(), s)
			}
		})
	}
}

func TestResetExpiryNeverUsesStaleAuthority(t *testing.T) {
	for name, prepare := range map[string]func(*resetFixture){
		"expired":        func(f *resetFixture) { f.now = f.now.Add(20 * time.Minute) },
		"missing weekly": func(f *resetFixture) { f.usage.Store(`{}`) },
		"missing percent": func(f *resetFixture) {
			f.usage.Store(`{"rate_limit":{"primary_window":{"limit_window_seconds":604800,"reset_after_seconds":3600}}}`)
		},
		"invalid weekly":      func(f *resetFixture) { f.usage.Store(weeklyUsage(101)) },
		"unavailable listing": func(f *resetFixture) { f.listCode.Store(503) },
		"credit replaced": func(f *resetFixture) {
			f.listHook = func() {
				if f.lists.Load() == 3 {
					f.credits.Store(`{"available_count":1,"credits":[{"id":"replacement","status":"available","expires_at":"2031-04-05T06:22:00Z"}]}`)
				}
			}
		},
		"cancelled": func(f *resetFixture) {
			if _, err := f.app.CancelChatGPTResetOnce(false, f.now); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := expiryFixture(t)
			f.refresh()
			f.now = f.now.Add(10 * time.Minute)
			prepare(f)
			f.refresh()
			if f.posts.Load() != 0 {
				t.Fatalf("spent using a stale deadline: %+v", f.state())
			}
		})
	}
}

func TestResetExpiryUnknownIsNotReconciledByLapse(t *testing.T) {
	f := expiryFixture(t)
	f.now = f.now.Add(10 * time.Minute)
	f.consumeBody.Store(`{}`)
	f.refresh()
	f.restart(true)
	f.credits.Store(`{"available_count":0,"credits":[]}`)
	f.refresh()
	if s := f.state(); s.Status != "unknown" || s.TriggeredBy != "credit-expiry" || f.posts.Load() != 1 {
		t.Fatalf("expiry misreported as a spend: %+v", s)
	}
	if _, err := f.app.ArmChatGPTResetOnce(f.now, testLeadMs); err == nil {
		t.Fatal("rearmed an ambiguous redemption")
	}
}

func claudeResetApp(t *testing.T, url string) *App {
	t.Helper()
	cfg := config.Default()
	dir := t.TempDir()
	cfg.Server.StatePath = filepath.Join(dir, "snapshot")
	cfg.Providers.ClaudeOAuth = config.ClaudeOAuthConfig{
		Enabled: true, EndpointURL: url + "/usage", ResetConsumeEndpointURL: url + "/consume",
		CredentialsPath: filepath.Join(dir, "credentials"), AccountPath: filepath.Join(dir, "account"),
	}
	for file, data := range map[string]string{"credentials": `{"claudeAiOauth":{"accessToken":"fake"}}`, "account": `{"oauthAccount":{"organizationUuid":"test-org"}}`} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a := New(cfg, nil)
	a.EnableResetOnce()
	return a
}

func TestClaudeArmAlwaysCoversExpiry(t *testing.T) {
	now := time.Date(2031, 4, 5, 6, 0, 0, 0, time.UTC)
	custom := int64(35 * time.Minute / time.Millisecond)
	saved := func(leadMs int64) model.ResetOnceState {
		s, err := armResetOnce(model.ResetOnceState{}, "org", now.Add(-time.Hour), leadMs)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	for name, tc := range map[string]struct {
		saved      model.ResetOnceState
		lead, want int64
		rearmed    bool
	}{
		"new arm":                        {want: testLeadMs, rearmed: true},
		"upgrades a zero-only arm":       {saved: saved(0), want: testLeadMs, rearmed: true},
		"explicit lead on zero-only arm": {saved: saved(0), lead: custom, want: custom, rearmed: true},
		"keeps an earlier lead":          {saved: saved(custom), want: custom},
	} {
		got, err := armClaudeReset(tc.saved, "org", now, tc.lead)
		if err != nil || got.Status != "armed" || got.ExpiryLeadMs != tc.want || (got.ArmedAt == now.UnixMilli()) != tc.rearmed {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
	if got, err := armClaudeReset(saved(custom), "org", now, testLeadMs); err == nil {
		t.Errorf("changed the lead without a cancel: %+v", got)
	}
}

// Covering expiry by default must not cost plain arms their automatic
// confirmation. Once the credit's deadline passes, its absence proves nothing.
func TestClaudeUnknownSpendConfirmedOnlyBeforeExpiry(t *testing.T) {
	expires := time.Date(2031, 4, 5, 9, 0, 0, 0, time.UTC)
	for want, next := range map[string]time.Time{"consumed": expires.Add(-time.Hour), "unknown": expires} {
		t.Run(want, func(t *testing.T) {
			var spent atomic.Bool
			var posts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				used, grants := 100, `{"id":"holiday","resets_left":1,"usable_now":true,"clears":["seven_day"],"ends_at":"2031-04-05T09:00:00Z"}`
				if spent.Load() {
					used, grants = 3, ""
				}
				if r.URL.Path == "/consume" {
					posts.Add(1)
					spent.Store(true)
					fmt.Fprint(w, `{}`)
					return
				}
				fmt.Fprintf(w, `{"seven_day":{"utilization":%d,"resets_at":"2031-04-08T06:00:00Z"},"cedar_ember":{"eligible":true,"grants":[%s]}}`, used, grants)
			}))
			defer srv.Close()
			a := claudeResetApp(t, srv.URL)
			now := expires.Add(-2 * time.Hour)
			a.resetNow = func() time.Time { return now }
			if _, err := a.ArmClaudeResetOnce(now, 0); err != nil {
				t.Fatal(err)
			}
			a.RefreshOne(context.Background(), a.claudeProvider(), now)
			if s := a.ClaudeResetOnceStatus(); s.Status != "unknown" || s.TriggeredBy != "weekly-zero" {
				t.Fatalf("expected an unconfirmed spend: %+v", s)
			}
			now = next
			a.RefreshOne(context.Background(), a.claudeProvider(), now)
			if s := a.ClaudeResetOnceStatus(); s.Status != want || posts.Load() != 1 {
				t.Fatalf("got %+v after %d posts, want %s", s, posts.Load(), want)
			}
		})
	}
}

func TestClaudeResetExpiry(t *testing.T) {
	now := time.Date(2031, 4, 5, 6, 0, 0, 0, time.UTC)
	var posts, reads atomic.Int32
	var requiresLimit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/usage":
			reads.Add(1)
			fmt.Fprintf(w, `{"seven_day":{"utilization":42,"resets_at":"2031-04-05T06:01:00Z"},
			"cedar_ember":{"eligible":true,"grants":[
				{"id":"paused","resets_left":1,"usable_now":true,"paused":true,"ends_at":"2031-04-05T06:05:00Z"},
				{"id":"limit","resets_left":1,"usable_now":true,"use_requires_limit":true,"ends_at":"2031-04-05T06:06:00Z"},
				{"id":"fable","resets_left":1,"usable_now":true,"clears":["seven_day_overage_included"],"ends_at":"2031-04-05T06:07:00Z"},
				{"id":"disabled","resets_left":1,"usable_now":false,"ends_at":"2031-04-05T06:08:00Z"},
				{"id":"holiday","resets_left":1,"usable_now":true,"use_requires_limit":%t,"clears":["seven_day"],"ends_at":"2031-04-05T06:15:00Z"}]}}`, requiresLimit.Load())
		case "/consume":
			if r.Header.Get("x-organization-uuid") != "test-org" || r.Method != "POST" {
				t.Error("unbound spend")
			}
			posts.Add(1)
			fmt.Fprint(w, `{"result":"reset"}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	a := claudeResetApp(t, srv.URL)
	a.resetNow = func() time.Time { return now }
	if s, err := a.ArmClaudeResetOnce(now, 0); err != nil || s.ExpiryLeadMs != testLeadMs {
		t.Fatalf("plain arm ignores expiry: %+v %v", s, err)
	}
	requiresLimit.Store(true)
	a.RefreshOne(context.Background(), a.claudeProvider(), now)
	if s := a.ClaudeResetOnceStatus(); s.Status != "armed" || s.ExpiryTriggerAt != 0 || s.CreditExpiresAt == 0 || s.NoCredit || posts.Load() != 0 || reads.Load() != 1 {
		t.Fatalf("early trigger for an exhaustion-only grant: %+v", s)
	}
	requiresLimit.Store(false)
	a.RefreshOne(context.Background(), a.claudeProvider(), now)
	if s := a.ClaudeResetOnceStatus(); s.Status != "consumed" || s.CreditID != "holiday" || posts.Load() != 1 {
		t.Fatalf("wrong grant: %+v", s)
	}
}

func TestResetExpiryDoesNotBroadenLegacyArm(t *testing.T) {
	f := newResetFixture(t)
	f.arm()
	f.app.resetNow = func() time.Time { return time.Date(2098, 12, 31, 23, 55, 0, 0, time.UTC) }
	f.usage.Store(weeklyUsage(99.9))
	if _, err := f.app.ArmChatGPTResetOnce(f.now, 0); err != nil {
		t.Fatal(err)
	}
	f.refresh()
	if f.posts.Load() != 0 || f.lists.Load() != 0 || f.state().ExpiryLeadMs != 0 {
		t.Fatal("legacy arm checked expiry")
	}
	if got := (resetCheck{weekly: providers.WeeklyRemaining, credit: resetCredit{id: "soon", expires: f.now.Add(time.Second)}}).trigger(0, f.now); got != "" {
		t.Fatalf("legacy trigger %q", got)
	}
	if s, err := f.app.ArmChatGPTResetOnce(f.now, testLeadMs); err != nil || s.ExpiryLeadMs != testLeadMs {
		t.Fatalf("an explicit lead did not add expiry: %+v %v", s, err)
	}
}

func TestResetExpiryDuringClaim(t *testing.T) {
	f := expiryFixture(t)
	s := f.state()
	s.CreditExpiresAt = f.now.Add(time.Second).UnixMilli()
	s.TriggeredBy = "credit-expiry"
	err := f.app.claimReset(&s, "target", "", f.now, func(claim model.ResetOnceState) error {
		if claim.Status == "unknown" {
			f.now = time.UnixMilli(claim.CreditExpiresAt)
		}
		return f.app.saveResetOnce(claim)
	})
	if err == nil || f.state().Status != "failed" {
		t.Fatalf("claim permitted a POST at expiry: %+v, %v", f.state(), err)
	}
	f.refresh()
	if f.posts.Load() != 0 {
		t.Fatal("retried an expired claim")
	}
}
