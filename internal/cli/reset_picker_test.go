package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jeprecated/usagent/internal/model"
)

func (f *resetProxy) pick(keys string, args ...string) (string, error) {
	var out bytes.Buffer
	err := runResetOnce(context.Background(), append(args, "--config", f.configPath, "--daemon-url", f.server.URL), strings.NewReader(keys), true, &out, io.Discard)
	return out.String(), err
}

func TestResetAccountPicker(t *testing.T) {
	f := newResetProxy(t)
	refreshProxy(f.daemon)
	claudeExpires := time.Date(2099, 12, 1, 0, 0, 0, 0, time.UTC).Local().Format("Jan _2 15:04")
	for _, tc := range []struct {
		action, keys, want string
	}{
		{"arm", "\x1b[A\r", "CLIProxy Codex OSD reset-once: armed"},
		{"status", "jjj\n", "CLIProxy Codex OSD reset-once: armed"},
		{"cancel", "k\r", "CLIProxy Codex OSD reset-once: cancelled"},
		{"arm", "\x1b[B\x1b[B\r", "CLIProxy Codex OJ reset-once: consumed"},
	} {
		out, err := f.pick(tc.keys, tc.action)
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{"Codex OJ", "Codex OSD", "31%", "Claude Claude & Co", "WEEK LEFT", "RESETS", "EXPIRES", claudeExpires, tc.want} {
			if !strings.Contains(out, text) {
				t.Fatalf("missing %q in %q", text, out)
			}
		}
		for _, text := range []string{"private-", "idx-", "Disabled", "No ID", "[y/N]"} {
			if strings.Contains(out, text) {
				t.Fatalf("unexpected %q in %q", text, out)
			}
		}
	}
	if f.ojPosts.Load() != 1 || f.osdPosts.Load() != 0 || f.claudePosts.Load() != 0 {
		t.Fatal("selector sent unexpected redemption")
	}
}

func TestResetPickerAbortAndExplicitAccount(t *testing.T) {
	f := newResetProxy(t)
	for _, keys := range []string{"q", "\x1b", "\x03", "j\x1b"} {
		out, err := f.pick(keys, "arm", "--provider", "cliproxy")
		if err != nil || !strings.Contains(out, "Enter select") || strings.Contains(out, "Fable") || !strings.HasSuffix(out, "\x1b[?1049l") {
			t.Fatalf("abort: %q, %v", out, err)
		}
	}
	if len(f.daemon.Usage(time.Now()).CLIProxyResetOnce) != 0 || f.ojChecks.Load() != 0 {
		t.Fatal("picker mutated state on abort")
	}
	out, err := f.pick("q", "arm", "--account", "OSD")
	if err != nil || strings.Contains(out, "Enter select") || !strings.Contains(out, "reset-once: armed") {
		t.Fatalf("explicit: %q %v", out, err)
	}
}

func TestResetPickerBlocksReplacement(t *testing.T) {
	f := newResetProxy(t)
	rows, err := f.daemon.ResetChoices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Label != "Codex OJ" {
			continue
		}
		f.changed.Store(true)
		_, err = f.daemon.CLIProxyResetOnce(context.Background(), "arm", row.Account, row.Binding, false, 0)
		if err == nil || f.ojChecks.Load() != 0 {
			t.Fatal("stale selection was used")
		}
		f.want("status", "OJ", "off")
		return
	}
	t.Fatal("no OJ account")
}

func TestResetPickerOnlyOneAccount(t *testing.T) {
	var out bytes.Buffer
	row := model.ResetChoice{Provider: "cliproxy", Account: "idx", Label: "Only"}
	got, ok, err := pickResetAccount(context.Background(), strings.NewReader("q"), &out, "arm", []model.ResetChoice{row})
	if err != nil || !ok || got != row || out.Len() != 0 {
		t.Fatalf("single selection: %+v %v %q", got, err, out.String())
	}
}

func TestResetPickerNoninteractive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request %s", r.URL) }))
	defer srv.Close()
	for _, tty := range []bool{false, true} {
		args := []string{"arm", "--provider", "cliproxy", "--config", resetCLIConfig(t), "--daemon-url", srv.URL}
		if tty {
			args = append(args, "--json")
		}
		if err := runResetOnce(context.Background(), args, strings.NewReader("\r"), tty, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "--account") {
			t.Fatalf("missing account accepted: %v", err)
		}
	}
}

func TestResetPickerSaysWhenTheResetIsUsed(t *testing.T) {
	f := newResetProxy(t)
	refreshProxy(f.daemon)
	for _, tc := range []struct {
		keys, want string
		args       []string
	}{
		{"q", "Enter uses one reset right away, because this quota is at 0%.", []string{"arm"}},
		{"jq", "Enter arms it. One reset will be used when Fable quota hits 0% or soon after ", []string{"arm"}},
		{"jjjq", "Enter arms it. One reset will be used only when weekly quota hits 0%. Otherwise it can expire unused. Add --before-expiry to prevent that.", []string{"arm"}},
		{"jjjq", "Enter arms it. One reset will be used when weekly quota hits 0% or 20 min before it expires, whichever comes first.", []string{"arm", "--before-expiry"}},
		{"jjjq", "Not armed, so no reset will be used automatically.", []string{"status"}},
	} {
		out, err := f.pick(tc.keys, tc.args...)
		if err != nil || !strings.Contains(strings.Join(strings.Fields(out), " "), tc.want) {
			t.Errorf("%q %v: %q %v", tc.keys, tc.args, out, err)
		}
	}
}

func TestArmPreview(t *testing.T) {
	old := time.Local
	time.Local = time.FixedZone("CET", 3600)
	defer func() { time.Local = old }()
	expires := time.Date(2026, 12, 25, 8, 59, 0, 0, time.Local)
	at, none, one, zero, some := expires.UnixMilli(), 0, 1, 0.0, 70.0
	const lead, plan = model.DefaultExpiryLeadMs, "One reset will be used when weekly quota hits 0% or soon after Fri Dec 25 08:39 CET, whichever comes first. It expires Fri Dec 25 08:59 CET."
	claude := model.ResetChoice{Provider: "cliproxy", Status: "off", WeeklyRemaining: &some, Resets: &one, ResetExpiresAt: &at, ArmLeadMs: lead}
	with := func(edit func(*model.ResetChoice)) model.ResetChoice {
		row := claude
		edit(&row)
		return row
	}
	for _, tc := range []struct {
		row  model.ResetChoice
		left time.Duration
		want string
	}{
		{claude, time.Hour, "Enter arms it. " + plan},
		{claude, 20 * time.Minute, "Enter uses one reset right away, because it is about to expire."},
		{with(func(r *model.ResetChoice) { r.WeeklyRemaining = &zero }), time.Hour, "Enter uses one reset right away, because this quota is at 0%."},
		{with(func(r *model.ResetChoice) { r.WeeklyRemaining, r.Provider = &zero, "claude-code" }), time.Hour, "Enter arms it. " + plan},
		{with(func(r *model.ResetChoice) { r.WeeklyRemaining, r.Resets, r.ResetExpiresAt = &zero, &none, nil }), time.Hour, "Enter arms it. No usable reset yet. The next one will be used when weekly quota hits 0% or 20 min before it expires, whichever comes first."},
		{with(func(r *model.ResetChoice) { r.ArmLeadMs = 0 }), time.Hour, "Enter arms it. One reset will be used only when weekly quota hits 0%. Otherwise it expires unused Fri Dec 25 08:59 CET. Add --before-expiry to prevent that."},
		{with(func(r *model.ResetChoice) { r.Status, r.ZeroOnly = "armed", true }), time.Hour, "Armed for 0% only. Enter adds expiry. " + plan},
		{with(func(r *model.ResetChoice) { r.Status, r.Message = "armed", "Saved plan." }), time.Hour, "Already armed. Saved plan."},
		{with(func(r *model.ResetChoice) { r.Status, r.Message = "unknown", "Check it." }), time.Hour, "Check it."},
	} {
		if got := armPreview(tc.row, expires.Add(-tc.left)); got != tc.want {
			t.Errorf("%+v\n got %s\nwant %s", tc.row, got, tc.want)
		}
	}
}

// The plan is the point of the picker, so it wraps instead of being cut off.
func TestResetPickerWrapsThePlan(t *testing.T) {
	const plan = "One reset will be used when weekly quota hits 0% or soon after Fri Dec 25 08:39 CET, whichever comes first. It expires Fri Dec 25 08:59 CET."
	rows := []model.ResetChoice{{Label: "Claude CJ", Status: "armed", ZeroOnly: true, Message: plan}}
	for _, width := range []int{40, 65, 66, 80, 200} {
		screen := renderResetPicker(rows, "status", 0, width, 24, false)
		if !strings.Contains(strings.Join(strings.Fields(screen), " "), plan) || width >= 66 && !strings.Contains(screen, "armed, 0% only") {
			t.Errorf("width %d: %s", width, screen)
		}
	}
}

func TestResetPickerScrolling(t *testing.T) {
	rows := make([]model.ResetChoice, 20)
	rows[19] = model.ResetChoice{Label: "Last account", Status: "armed"}
	screen := renderResetPicker(rows, "cancel", 19, 34, 10, false)
	if !strings.Contains(screen, "› Last account") || !strings.Contains(screen, "armed") || strings.Count(screen, "\n") > 9 {
		t.Fatal(screen)
	}
}
