package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeprecated/usagent/internal/app"
	"github.com/jeprecated/usagent/internal/config"
	"github.com/jeprecated/usagent/internal/httpapi"
	"github.com/jeprecated/usagent/internal/model"
)

// Exercise the actual CLI, loopback API, state file and refresh loop. Only the
// management server is simulated. No provider credentials are needed.
type resetProxy struct {
	t          *testing.T
	cfg        config.Config
	configPath string
	daemon     *app.App
	server     *httptest.Server

	codexExpiry      atomic.Value
	claudeExpiry     atomic.Value
	limitOnly        atomic.Bool
	exhausted        atomic.Bool
	recovered        atomic.Bool
	changed          atomic.Bool
	ambiguous        atomic.Bool
	noCredits        atomic.Bool
	uncertain        atomic.Bool
	fableOnly        atomic.Bool
	noFable          atomic.Bool
	fableUsed        atomic.Int32 // percent, 0 omits the Fable limit
	replaceOnListing atomic.Bool
	ojChecks         atomic.Int32
	ojPosts          atomic.Int32
	osdPosts         atomic.Int32
	claudePosts      atomic.Int32
	fablePosts       atomic.Int32
}

func newResetProxy(t *testing.T) *resetProxy {
	t.Helper()
	f := &resetProxy{t: t, cfg: config.Default(), configPath: resetCLIConfig(t)}
	proxy := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(proxy.Close)
	t.Setenv("USAGENT_TEST_PROXY_KEY", "fake-management-key")
	f.cfg.Server.StatePath = filepath.Join(t.TempDir(), "snapshot.json")
	f.cfg.Providers.CLIProxy = config.CLIProxyConfig{Enabled: true, BaseURL: proxy.URL, ManagementKeyEnv: "USAGENT_TEST_PROXY_KEY"}
	f.start()
	return f
}

func (f *resetProxy) start() {
	f.daemon = app.New(f.cfg, nil)
	f.daemon.EnableResetOnce()
	f.server = httptest.NewServer(httpapi.New(f.daemon, f.configPath))
	f.t.Cleanup(f.server.Close)
}

func (f *resetProxy) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer fake-management-key" {
		f.t.Error("bad management authorization")
		w.WriteHeader(401)
		return
	}
	account := "private-oj"
	if f.changed.Load() {
		account = "replacement"
	}
	switch r.URL.Path {
	case "/v8/management/credentials":
		second := "OSD"
		if f.ambiguous.Load() {
			second = "oj"
		}
		fmt.Fprintf(w, `{"files":[
			{"provider":"codex","auth_index":"idx-1","display_name":"OJ","id_token":{"chatgpt_account_id":%q}},
			{"provider":"codex","auth_index":"idx-2","display_name":%q,"id_token":{"chatgpt_account_id":"private-osd"}},
			{"provider":"claude","auth_index":"idx-3","display_name":"Claude & Co"},
			{"provider":"codex","auth_index":"idx-4","display_name":"Disabled","disabled":true},
			{"provider":"codex","auth_index":"idx-5","display_name":"No ID","account_type":"api_key"}
		]}`, account, second)
		return
	case "/v8/management/requests/api-call":
	case "/v8/management/config/routing/model-routes":
		w.WriteHeader(404) // no model routes configured
		return
	default:
		f.t.Errorf("unexpected path %s", r.URL.Path)
		w.WriteHeader(404)
		return
	}
	var call struct {
		Index             string `json:"auth_index"`
		URL, Method, Data string
		Header            map[string]string
	}
	if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
		f.t.Error(err)
		return
	}
	if call.Header["Authorization"] != "Bearer $TOKEN$" {
		f.t.Error("missing token placeholder")
	}
	if f.replaceOnListing.Load() {
		account = "private-oj"
	}
	if want := map[string]string{"idx-1": account, "idx-2": "private-osd"}[call.Index]; call.Header["chatgpt-account-id"] != want {
		f.t.Errorf("wrong account header for %s", call.Index)
	}
	body := ""
	switch {
	case call.URL == "https://chatgpt.com/backend-api/wham/usage":
		used := 69
		if call.Index == "idx-1" {
			if f.ojChecks.Add(1) == 1 || !f.recovered.Load() {
				used = 100
			}
		} else if f.exhausted.Load() {
			used = 100
		}
		body = fmt.Sprintf(`{"rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000,"reset_after_seconds":3600},"secondary_window":{"used_percent":%d,"limit_window_seconds":604800,"reset_after_seconds":3600}}}`, used)
	case call.URL == "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits":
		body = `{"available_count":2,"credits":[{"id":"later","status":"available","expires_at":"2099-12-01T00:00:00Z"},{"id":"first","status":"available","expires_at":"2099-01-01T00:00:00Z"}]}`
		if expiry := f.codexExpiry.Load(); expiry != nil {
			body = strings.Replace(body, "2099-01-01T00:00:00Z", expiry.(string), 1)
		}
		if f.replaceOnListing.Load() {
			f.changed.Store(true)
		}
		if f.noCredits.Load() {
			body = `{"available_count":0,"credits":[]}`
		}
	case call.URL == "https://api.anthropic.com/api/oauth/profile":
		body = `{"organization":{"uuid":"test-org"}}`
	case strings.HasPrefix(call.URL, "https://api.anthropic.com/api/oauth/usage?cedar_ember="):
		grants := `{"id":"fable","resets_left":1,"usable_now":true,"clears":["seven_day_overage_included"],"ends_at":"2099-01-01T00:00:00Z"}`
		if f.noFable.Load() {
			grants = ""
		}
		if !f.fableOnly.Load() {
			grants += `,{"id":"weekly","resets_left":1,"usable_now":true,"clears":["seven_day"],"ends_at":"2099-12-01T00:00:00Z"}`
		}
		used := 100
		if expiry := f.claudeExpiry.Load(); expiry != nil {
			used = 55
			grants = strings.Replace(grants, `"ends_at":"2099-12-01T00:00:00Z"`, fmt.Sprintf(`"ends_at":%q,"use_requires_limit":%t`, expiry, f.limitOnly.Load()), 1)
		}
		limits := ""
		if fable := f.fableUsed.Load(); fable > 0 {
			limits = fmt.Sprintf(`{"kind":"weekly_scoped","utilization":%d,"resets_at":"2099-10-01T00:00:00Z","scope":{"model":{"display_name":"Fable"}}}`, fable)
		}
		body = fmt.Sprintf(`{"limits":[%s],"seven_day":{"utilization":%d,"resets_at":"2099-10-01T00:00:00Z"},"cedar_ember":{"eligible":true,"grants":[%s]}}`, limits, used, strings.TrimPrefix(grants, ","))
	case call.Method == "POST":
		var payload map[string]string
		if json.Unmarshal([]byte(call.Data), &payload) != nil || call.Header["Content-Type"] != "application/json" {
			f.t.Error("bad consume request")
		}
		id, request := payload["credit_id"], payload["redeem_request_id"]
		if call.Index == "idx-3" {
			id, request = payload["grant_id"], payload["request_id"]
			want, posts := "weekly", &f.claudePosts
			if f.fableUsed.Load() == 100 {
				want, posts, call.Index = "fable", &f.fablePosts, "idx-3:fable"
			}
			if id != want || payload["program"] != "cedar_ember" || call.Header["x-organization-uuid"] != "test-org" || call.URL != "https://api.anthropic.com/api/organizations/test-org/reset_rate_limits" {
				f.t.Errorf("bad Claude redemption %v", call)
			}
			posts.Add(1)
			body = `{"result":"reset"}`
		} else {
			if call.URL != "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume" || id != "first" {
				f.t.Errorf("bad Codex redemption %v", call)
			}
			if call.Index == "idx-1" {
				f.ojPosts.Add(1)
			} else if call.Index == "idx-2" {
				f.osdPosts.Add(1)
			} else {
				f.t.Errorf("unexpected account %s", call.Index)
			}
			body = `{"code":"reset","windows_reset":2,"credit":{"id":"first","redeemed_at":"2026-01-01T00:00:00Z"}}`
		}
		state, err := f.daemon.CLIProxyResetOnce(r.Context(), "status", call.Index, "", false, 0)
		if err != nil || state.Status != "unknown" || request == "" || state.RedeemRequestID != request || state.CreditID != id {
			f.t.Errorf("no durable claim before POST: %#v %v", state, err)
		}
		if f.uncertain.Load() {
			body = `{}`
		}
	default:
		f.t.Errorf("unexpected upstream call %v", call)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"status_code": 200, "body": body})
}

func (f *resetProxy) run(args ...string) (string, error) {
	var out, stderr bytes.Buffer
	err := runResetOnce(context.Background(), append(args, "--config", f.configPath, "--daemon-url", f.server.URL), strings.NewReader(""), true, &out, &stderr)
	return out.String(), err
}

func (f *resetProxy) want(action, account, status string, extra ...string) {
	f.t.Helper()
	out, err := f.run(append([]string{action, "--account", account}, extra...)...)
	if err != nil || !strings.Contains(out, "reset-once: "+status) || strings.Contains(out, "[y/N]") {
		f.t.Fatalf("%s %s got %q %v, want %s", action, account, out, err, status)
	}
}

func refreshProxy(a *app.App) {
	for _, p := range a.Providers {
		if p.ID() == "cliproxy" {
			a.RefreshOne(context.Background(), p, time.Now())
		}
	}
}

func TestCLIProxyAccountResets(t *testing.T) {
	f := newResetProxy(t)
	f.want("arm", "OJ", "consumed")
	f.want("arm", "OSD", "armed", "--provider", "cliproxy")
	f.want("arm", "Codex OSD", "armed")
	if f.ojPosts.Load() != 1 || f.osdPosts.Load() != 0 || f.ojChecks.Load() != 2 {
		t.Fatal("expected only OJ to reset immediately after two live checks")
	}
	u := f.daemon.Usage(time.Now())
	data, _ := json.Marshal(u)
	if strings.Contains(string(data), "private-") || strings.Contains(string(data), "idx-") || !strings.Contains(FormatUsage(u), "CLIProxy Codex OSD reset-once: armed") {
		t.Fatalf("bad public summary %s", data)
	}
	f.server.Close()
	f.start()
	f.want("status", "idx-1", "consumed")
	f.want("status", "OSD", "armed")
	f.exhausted.Store(true)
	refreshProxy(app.New(f.cfg, nil))
	if f.osdPosts.Load() != 0 {
		t.Fatal("offline refresh spent a credit")
	}
	refreshProxy(f.daemon)
	if !f.daemon.Store.NeedsRefresh("cliproxy", time.Now()) {
		t.Fatal("no refresh scheduled after redemption")
	}
	refreshProxy(f.daemon)
	f.want("status", "OSD", "consumed")
	if f.ojPosts.Load() != 1 || f.osdPosts.Load() != 1 || f.claudePosts.Load() != 0 {
		t.Fatal("wrong number of redemptions")
	}
}

func TestCLIProxyRecheckAndCancel(t *testing.T) {
	f := newResetProxy(t)
	f.recovered.Store(true)
	f.want("arm", "OJ", "armed")
	f.want("arm", "OSD", "armed")
	f.want("cancel", "OSD", "cancelled")
	f.want("status", "OJ", "armed")
	f.exhausted.Store(true)
	f.recovered.Store(false)
	f.changed.Store(true)
	refreshProxy(f.daemon)
	f.want("status", "OJ", "failed")
	if f.ojPosts.Load()+f.osdPosts.Load() != 0 {
		t.Fatal("spent after recovery, cancellation or credential replacement")
	}
}

func TestCLIProxyUnknownBlocksRetry(t *testing.T) {
	f := newResetProxy(t)
	f.uncertain.Store(true)
	if _, err := f.run("arm", "--account", "OJ"); err == nil {
		t.Fatal("accepted ambiguous POST")
	}
	f.server.Close()
	f.start()
	refreshProxy(f.daemon)
	f.want("status", "OJ", "unknown")
	for _, action := range []string{"arm", "cancel"} {
		if _, err := f.run(action, "--account", "idx-1"); err == nil {
			t.Fatalf("accepted %s after uncertain POST", action)
		}
	}
	f.want("arm", "OSD", "armed")
	f.want("cancel", "OJ", "cancelled", "--acknowledge-unknown")
	if f.ojPosts.Load() != 1 {
		t.Fatal("retried uncertain POST")
	}
}

func TestCLIProxyAccountValidation(t *testing.T) {
	f := newResetProxy(t)
	f.ambiguous.Store(true)
	for _, args := range [][]string{
		{"arm", "--account", "OJ"},
		{"arm", "--account", "Disabled"},
		{"arm", "--account", "No ID"},
		{"arm", "--account", "missing"},
		{"arm", "--account", " "},
		{"arm", "--provider", "cliproxy", "--json"},
		{"arm", "--account", "idx-1", "--account", "idx-2"},
		{"arm", "--account", "idx-2", "--now"},
		{"arm", "--account", "idx-1", "--provider", "chatgpt"},
	} {
		if _, err := f.run(args...); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	f.noCredits.Store(true)
	f.want("arm", "idx-1", "armed")
	if f.ojPosts.Load() != 0 || f.osdPosts.Load() != 0 {
		t.Fatal("spent without a unique eligible account and credit")
	}
	if err := os.WriteFile(f.cfg.Server.StatePath+".cliproxy-reset-once.json", []byte("null"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("arm", "--account", "idx-1"); err == nil {
		t.Fatal("overwrote corrupt state")
	}
}

func TestCLIProxyClaudeWeeklyOnly(t *testing.T) {
	f := newResetProxy(t)
	f.fableOnly.Store(true)
	f.want("arm", "Claude & Co", "armed")
	if f.claudePosts.Load() != 0 {
		t.Fatal("spent Fable grant")
	}
	f.fableOnly.Store(false)
	out, err := f.run("arm", "--account", "Claude & Co", "--json")
	var state model.ResetOnceState
	if err != nil || json.Unmarshal([]byte(out), &state) != nil || state.Status != "consumed" || f.claudePosts.Load() != 1 {
		t.Fatalf("bad Claude result: %s %v", out, err)
	}
}

func TestCLIProxyRevalidatesBeforeSpending(t *testing.T) {
	f := newResetProxy(t)
	f.replaceOnListing.Store(true)
	if _, err := f.run("arm", "--account", "OJ"); err == nil {
		t.Fatal("accepted a replacement credential")
	}
	f.want("status", "OJ", "failed")
	if f.ojPosts.Load() != 0 {
		t.Fatal("spent after credential change")
	}
}

func TestCLIProxyBeforeExpiry(t *testing.T) {
	f := newResetProxy(t)
	// Fixed inventory for status, then simulate the provider shortening expiry.
	f.claudeExpiry.Store("2099-06-25T07:59:00Z")
	f.want("arm", "Claude & Co", "armed", "--before-expiry")
	f.want("arm", "OSD", "armed", "--before-expiry", "--expiry-lead", "35m")
	f.server.Close()
	f.start()
	for _, tc := range []struct {
		account, expiry string
		lead            time.Duration
	}{
		{"idx-3", "2099-06-25T07:59:00Z", 20 * time.Minute},
		{"OSD", "2099-01-01T00:00:00Z", 35 * time.Minute},
	} {
		out, err := f.run("status", "--account", tc.account, "--json")
		var state model.ResetOnceState
		expires, _ := time.Parse(time.RFC3339, tc.expiry)
		if err != nil || json.Unmarshal([]byte(out), &state) != nil || state.Status != "armed" || state.ExpiryLeadMs != tc.lead.Milliseconds() || state.CreditExpiresAt != expires.UnixMilli() || state.ExpiryTriggerAt != expires.Add(-tc.lead).UnixMilli() {
			t.Fatalf("bad deadline %s %v", out, err)
		}
		out, err = f.run("status", "--account", tc.account)
		if err != nil || !strings.Contains(out, "\nOne reset will be used when weekly quota hits 0% or soon after "+expires.Add(-tc.lead).Local().Format("Mon Jan 2 15:04 MST")) {
			t.Fatalf("bad status %s %v", out, err)
		}
	}
	if _, err := f.run("arm", "--account", "OSD", "--before-expiry"); err == nil {
		t.Fatal("changed the lead of an active authorization")
	}
	soon := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	f.codexExpiry.Store(soon)
	f.claudeExpiry.Store(soon)
	f.limitOnly.Store(true)
	refreshProxy(f.daemon)
	f.want("status", "OSD", "consumed")
	f.want("status", "Claude & Co", "armed")
	if f.ojPosts.Load() != 0 || f.osdPosts.Load() != 1 || f.claudePosts.Load() != 0 {
		t.Fatal("spent on the wrong account or spent a limit-only grant early")
	}
	f.limitOnly.Store(false)
	refreshProxy(f.daemon)
	refreshProxy(f.daemon)
	f.want("status", "Claude & Co", "consumed")
	if f.ojPosts.Load() != 0 || f.osdPosts.Load() != 1 || f.claudePosts.Load() != 1 {
		t.Fatal("expected one spend on each armed account")
	}
}

// A Claude arm saved before expiry was the default only spends at zero. With
// quota left and the credit about to expire, a plain arm must still save it.
func TestCLIProxyPlainClaudeArmCoversExpiry(t *testing.T) {
	f := newResetProxy(t)
	f.claudeExpiry.Store("2099-06-25T07:59:00Z")
	f.want("arm", "Claude & Co", "armed")
	f.want("arm", "OSD", "armed")

	path := f.cfg.Server.StatePath + ".cliproxy-reset-once.json"
	var saved map[string]map[string]map[string]any
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &saved) != nil || saved["idx-3"]["state"]["expiryLeadMs"] == nil || saved["idx-2"]["state"]["expiryLeadMs"] != nil {
		t.Fatalf("want expiry covered for Claude only: %s %v", data, err)
	}
	for _, key := range []string{"expiryLeadMs", "expiryTriggerAt", "creditExpiresAt"} {
		delete(saved["idx-3"]["state"], key)
	}
	data, _ = json.Marshal(saved)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	soon := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	f.claudeExpiry.Store(soon)
	f.codexExpiry.Store(soon)
	refreshProxy(f.daemon)
	f.want("status", "Claude & Co", "armed")
	if f.claudePosts.Load() != 0 {
		t.Fatal("broadened a saved zero-only arm without being asked")
	}
	f.want("arm", "Claude & Co", "consumed")
	f.want("arm", "OSD", "armed")
	if f.claudePosts.Load() != 1 || f.osdPosts.Load() != 0 {
		t.Fatalf("spends: Claude %d, Codex %d", f.claudePosts.Load(), f.osdPosts.Load())
	}
}

// At zero with nothing to use, the arm must outlive the wait for a new reset.
func TestCLIProxyArmWaitsForTheNextReset(t *testing.T) {
	f := newResetProxy(t)
	f.fableOnly.Store(true)
	f.noCredits.Store(true)
	for _, account := range []string{"Claude & Co", "OJ"} {
		out, err := f.run("arm", "--account", account)
		if err != nil || !strings.Contains(out, "reset-once: armed\nNo usable reset yet. The next one will be used ") {
			t.Fatalf("%s: %q %v", account, out, err)
		}
	}
	f.server.Close()
	f.start()
	refreshProxy(f.daemon)
	f.want("status", "Claude & Co", "armed")
	f.want("status", "OJ", "armed")
	f.fableOnly.Store(false)
	f.noCredits.Store(false)
	refreshProxy(f.daemon)
	f.want("status", "Claude & Co", "consumed")
	f.want("status", "OJ", "consumed")
	if f.claudePosts.Load() != 1 || f.ojPosts.Load() != 1 || f.osdPosts.Load() != 0 {
		t.Fatal("expected one spend on each armed account")
	}
}

// Fable resets have their own arm, so neither arm can spend the other's reset.
func TestCLIProxyFableResetsArmSeparately(t *testing.T) {
	f := newResetProxy(t)
	f.claudeExpiry.Store("2099-06-25T07:59:00Z") // Also leaves weekly quota.
	f.fableUsed.Store(40)
	f.want("arm", "Claude & Co Fable", "armed")
	f.want("status", "Claude & Co", "off")
	f.want("arm", "Claude & Co", "armed")
	for account, quota := range map[string]string{"idx-3": "weekly", "Claude Claude & Co Fable": "Fable"} {
		out, err := f.run("status", "--account", account)
		if err != nil || !strings.Contains(out, "used when "+quota+" quota hits 0% or soon after ") {
			t.Fatalf("%s: %q %v", account, out, err)
		}
	}
	f.server.Close()
	f.start()
	f.fableUsed.Store(100)
	refreshProxy(f.daemon)
	f.want("status", "idx-3:fable", "consumed")
	f.want("status", "idx-3", "armed")
	if f.fablePosts.Load() != 1 || f.claudePosts.Load() != 0 {
		t.Fatalf("spends: Fable %d, weekly %d", f.fablePosts.Load(), f.claudePosts.Load())
	}

	// The saved result keeps its row after the last Fable reset is gone.
	f.noFable.Store(true)
	refreshProxy(f.daemon)
	rows, err := f.daemon.ResetChoices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Account == "idx-3:fable" {
			if row.Label != "Claude Claude & Co Fable" || row.Status != "consumed" || row.SavedOnly || row.Resets == nil || *row.Resets != 0 {
				t.Fatalf("bad Fable row: %+v", row)
			}
			return
		}
	}
	t.Fatal("lost the saved Fable result")
}

func TestCLIProxyBeforeExpiryImmediateAndUnknown(t *testing.T) {
	f := newResetProxy(t)
	soon := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	f.claudeExpiry.Store(soon)
	f.codexExpiry.Store(soon)
	f.want("arm", "idx-3", "consumed", "--before-expiry")
	f.uncertain.Store(true)
	if _, err := f.run("arm", "--account", "OSD", "--before-expiry"); err == nil {
		t.Fatal("accepted uncertain response")
	}
	f.server.Close()
	f.start()
	f.exhausted.Store(true)
	refreshProxy(f.daemon)
	f.want("status", "idx-2", "unknown")
	if _, err := f.run("arm", "--account", "OSD", "--before-expiry"); err == nil || f.osdPosts.Load() != 1 || f.claudePosts.Load() != 1 {
		t.Fatal("retried uncertain response")
	}
}
