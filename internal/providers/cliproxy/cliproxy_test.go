package cliproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jeprecated/usagent/internal/config"
	"github.com/jeprecated/usagent/internal/model"
)

const (
	testKey      = "management-secret"
	routesPath   = "/v8/management/config/routing/model-routes"
	fastModePath = "/v8/management/routing/model-routes/fast-mode"
)

type apiCall struct {
	AuthIndex string            `json:"auth_index"`
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Header    map[string]string `json:"header"`
	Data      string            `json:"data"`
}

// fakeProxy is a CLIProxyAPI management API. upstream maps an api-call URL
// prefix to its upstream status and body.
type fakeProxy struct {
	t        *testing.T
	files    []map[string]any
	upstream map[string]func(apiCall) (int, string)
	download map[string]string
	// config path suffix -> JSON body; a missing path answers 404.
	routing map[string]string
	mu      sync.Mutex
	calls   []apiCall
}

func (f *fakeProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testKey {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v8/management/credentials":
		_ = json.NewEncoder(w).Encode(map[string]any{"files": f.files})
	case r.Method == http.MethodGet && r.URL.Path == "/v8/management/credentials/download":
		body, ok := f.download[r.URL.Query().Get("name")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	case r.Method == http.MethodGet && (r.URL.Path == routesPath || r.URL.Path == fastModePath):
		body, ok := f.routing[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	case r.Method == http.MethodPost && r.URL.Path == "/v8/management/requests/api-call":
		var call apiCall
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			f.t.Fatalf("decode api-call: %v", err)
		}
		f.mu.Lock()
		f.calls = append(f.calls, call)
		f.mu.Unlock()
		// The longest matching prefix wins, so overlapping URLs resolve the same
		// way on every run.
		match := ""
		for prefix := range f.upstream {
			if strings.HasPrefix(call.URL, prefix) && len(prefix) > len(match) {
				match = prefix
			}
		}
		if match != "" {
			status, body := f.upstream[match](call)
			_ = json.NewEncoder(w).Encode(map[string]any{"status_code": status, "header": map[string][]string{}, "body": body})
			return
		}
		f.t.Errorf("unexpected upstream %s", call.URL)
		_ = json.NewEncoder(w).Encode(map[string]any{"status_code": 599, "body": ""})
	default:
		f.t.Errorf("unexpected management request %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusNotFound)
	}
}

func fixed(status int, body string) func(apiCall) (int, string) {
	return func(apiCall) (int, string) { return status, body }
}

func newProvider(t *testing.T, proxy *fakeProxy) *Provider {
	t.Helper()
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	t.Setenv("CLIPROXY_MANAGEMENT_KEY", testKey)
	return NewWithClient(config.CLIProxyConfig{Enabled: true, BaseURL: srv.URL, ManagementKeyEnv: "CLIPROXY_MANAGEMENT_KEY", RefreshMs: 300000, StaleMs: 900000}, srv.Client())
}

func itemsByID(items []model.QuotaItem) map[string]model.QuotaItem {
	out := map[string]model.QuotaItem{}
	for _, item := range items {
		out[item.ID] = item
	}
	return out
}

func TestFetchReadsEveryAccountTypeThroughManagementAPI(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	proxy := &fakeProxy{t: t,
		files: []map[string]any{
			{"auth_index": "c1", "name": "claude-a.json", "provider": "claude", "email": "alice@example.com", "account_type": "oauth"},
			{"auth_index": "x1", "name": "codex-b.json", "provider": "codex", "email": "bob@example.com", "id_token": map[string]any{"chatgpt_account_id": "acct-1"}},
			{"auth_index": "g1", "name": "ag.json", "provider": "antigravity", "email": "gina@example.com", "project_id": "proj-1"},
			{"auth_index": "d1", "name": "devin.json", "provider": "devin", "note": "Work Devin"},
			{"auth_index": "k1", "name": "kimi.json", "provider": "kimi-ai", "email": "kim@example.com"},
			{"auth_index": "m1", "name": "meta.json", "provider": "meta", "email": "max@example.com"},
			{"auth_index": "r1", "name": "grok.json", "provider": "grok", "email": "rae@example.com"},
			{"auth_index": "off", "name": "claude-off.json", "provider": "claude", "disabled": true},
			{"auth_index": "key", "name": "claude-key", "provider": "claude", "account_type": "api_key", "account": "sk-secret"},
			{"auth_index": "q1", "name": "qwen.json", "provider": "qwen"},
		},
		download: map[string]string{"meta.json": `{"dca_token":"dca:meta-token"}`},
		upstream: map[string]func(apiCall) (int, string){
			"https://api.anthropic.com/api/oauth/usage":                 fixed(200, `{"limits":[{"kind":"session","percent":25,"resets_at":"2026-10-13T14:00:00Z"},{"kind":"weekly_all","percent":40}]}`),
			"https://chatgpt.com/backend-api/wham/usage":                fixed(200, `{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000,"reset_after_seconds":60},"secondary_window":{"used_percent":50,"limit_window_seconds":604800,"reset_after_seconds":3600}}}`),
			"https://daily-cloudcode-pa.googleapis.com/":                fixed(500, `{}`),
			"https://daily-cloudcode-pa.sandbox.googleapis.com/":        fixed(200, `{"groups":[{"displayName":"Gemini","buckets":[{"bucketId":"g-5h","window":"5h","remainingFraction":"75%","resetTime":"2026-10-13T15:00:00Z"},{"bucketId":"g-w","window":"weekly","remainingFraction":0.5}]}]}`),
			"https://server.codeium.com/":                               fixed(200, `{"userStatus":{"planStatus":{"dailyQuotaRemainingPercent":"80","dailyQuotaResetAtUnix":"1791900000","weeklyQuotaRemainingPercent":30}}}`),
			"https://api.kimi.ai/coding/v1/usages":                      fixed(200, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":"100","remaining":"40","resetTime":"2026-10-13T16:00:00Z"}}],"usage":{"limit":1000,"used":100}}`),
			"https://api.meta.ai/muse-code/key":                         fixed(200, `{"subs_usage":{"window":{"used_percent":12,"window_duration_mins":300,"resets_at":1791900000},"weekly":{"used_percent":33}}}`),
			"https://cli-chat-proxy.grok.com/v1/billing?format=credits": fixed(200, `{"config":{"creditUsagePercent":20,"currentPeriod":{"type":"BILLING_PERIOD_WEEKLY","start":"2026-10-10T00:00:00Z","end":"2026-10-17T00:00:00Z"}}}`),
			"https://cli-chat-proxy.grok.com/v1/billing":                fixed(200, `{"config":{"monthlyLimit":{"val":"5000"},"used":1000,"billingPeriodStart":"2026-10-01T00:00:00Z","billingPeriodEnd":"2026-11-01T00:00:00Z"}}`),
		},
	}
	p := newProvider(t, proxy)

	result, err := p.Fetch(context.Background(), now)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	items := itemsByID(result.Items)
	for _, item := range result.Items {
		if item.Provider != ProviderID {
			t.Fatalf("item %s has provider %q", item.ID, item.Provider)
		}
		if item.Error != nil {
			t.Fatalf("unexpected item error %s: %s", item.ID, item.Error.Message)
		}
	}

	expect := map[string]struct {
		label     string
		window    string
		remaining float64
	}{
		"cliproxy-claude-c1-oauth-session":    {"Claude a***@example.com 5h", "session", 75},
		"cliproxy-claude-c1-oauth-weekly-all": {"Claude a***@example.com weekly", "weekly", 60},
		"cliproxy-codex-x1-primary":           {"Codex b***@example.com 5h", "session", 90},
		"cliproxy-codex-x1-secondary":         {"Codex b***@example.com weekly", "weekly", 50},
		"cliproxy-antigravity-g1-g-5h":        {"Antigravity g***@example.com Gemini 5h", "session", 75},
		"cliproxy-antigravity-g1-g-w":         {"Antigravity g***@example.com Gemini weekly", "weekly", 50},
		"cliproxy-devin-d1-daily":             {"Devin Work Devin daily", "daily", 80},
		"cliproxy-devin-d1-weekly":            {"Devin Work Devin weekly", "weekly", 30},
		"cliproxy-kimi-k1-limit-0":            {"Kimi k***@example.com 5h", "session", 40},
		"cliproxy-kimi-k1-summary":            {"Kimi k***@example.com weekly", "weekly", 90},
		"cliproxy-meta-m1-window":             {"Meta m***@example.com 5h", "session", 88},
		"cliproxy-meta-m1-weekly":             {"Meta m***@example.com weekly", "weekly", 67},
		"cliproxy-xai-r1-credits":             {"Grok r***@example.com credits", "weekly", 80},
		"cliproxy-xai-r1-billing":             {"Grok r***@example.com monthly", "monthly", 80},
	}
	for id, want := range expect {
		item, ok := items[id]
		if !ok {
			t.Errorf("missing item %s; got %v", id, keys(items))
			continue
		}
		if item.Label != want.label || item.Window.ID != want.window || item.Remaining != want.remaining {
			t.Errorf("%s = label %q window %q remaining %v; want %q %q %v", id, item.Label, item.Window.ID, item.Remaining, want.label, want.window, want.remaining)
		}
	}
	if len(result.Items) != len(expect) {
		t.Errorf("got %d items, want %d: %v", len(result.Items), len(expect), keys(items))
	}
	if reset := items["cliproxy-claude-c1-oauth-session"].Reset; reset == nil || reset.ResetAt != time.Date(2026, 10, 13, 14, 0, 0, 0, time.UTC).UnixMilli() {
		t.Errorf("claude session reset = %+v", reset)
	}

	for _, call := range proxy.calls {
		if call.AuthIndex == "off" || call.AuthIndex == "key" || call.AuthIndex == "q1" {
			t.Errorf("skipped credential %s was queried", call.AuthIndex)
		}
		switch {
		case strings.HasPrefix(call.URL, "https://api.anthropic.com/"):
			if call.AuthIndex != "c1" || call.Header["Authorization"] != "Bearer $TOKEN$" || !strings.Contains(call.URL, "cedar_ember=1") {
				t.Errorf("claude call = %+v", call)
			}
		case strings.HasPrefix(call.URL, "https://chatgpt.com/"):
			if call.Header["chatgpt-account-id"] != "acct-1" {
				t.Errorf("codex call missing account id: %+v", call)
			}
		case strings.HasPrefix(call.URL, "https://server.codeium.com/"):
			if !strings.Contains(call.Data, `"apiKey":"$TOKEN$"`) {
				t.Errorf("devin call body = %s", call.Data)
			}
		case strings.HasPrefix(call.URL, "https://api.meta.ai/"):
			if call.Header["Authorization"] != "Bearer dca:meta-token" {
				t.Errorf("meta call header = %v", call.Header)
			}
		}
	}
}

func TestFetchKeepsHealthyAccountsWhenOneFails(t *testing.T) {
	proxy := &fakeProxy{t: t,
		files: []map[string]any{
			{"auth_index": "a", "provider": "claude", "email": "a@example.com"},
			{"auth_index": "b", "provider": "claude", "email": "b@example.com"},
		},
		upstream: map[string]func(apiCall) (int, string){
			"https://api.anthropic.com/": func(call apiCall) (int, string) {
				if call.AuthIndex == "b" {
					return 401, `{"error":{"message":"token sk-should-not-leak expired"}}`
				}
				return 200, `{"limits":[{"kind":"session","percent":10}]}`
			},
		},
	}
	result, err := newProvider(t, proxy).Fetch(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	items := itemsByID(result.Items)
	if items["cliproxy-claude-a-oauth-session"].Remaining != 90 {
		t.Fatalf("healthy account missing: %v", keys(items))
	}
	failed, ok := items["cliproxy-claude-b-status"]
	if !ok || failed.Error == nil || failed.State != "error" || failed.Label != "Claude b***@example.com" {
		t.Fatalf("failed account item = %+v", failed)
	}
	if failed.Error.Message != "claude oauth usage returned HTTP 401" {
		t.Fatalf("error message = %q", failed.Error.Message)
	}
}

func TestFetchReportsWhenBankedResetsExpire(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	soon := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC).UnixMilli()
	proxy := &fakeProxy{t: t,
		files: []map[string]any{
			{"auth_index": "c1", "provider": "claude", "email": "a@example.com"},
			{"auth_index": "x1", "provider": "codex", "email": "b@example.com"},
			{"auth_index": "x2", "provider": "codex", "email": "c@example.com"},
			{"auth_index": "x3", "provider": "codex", "email": "d@example.com"},
		},
		upstream: map[string]func(apiCall) (int, string){
			"https://api.anthropic.com/": fixed(200, `{"limits":[{"kind":"session","percent":10}],"cedar_ember":{"eligible":true,"grants":[`+
				`{"id":"later","resets_left":1,"ends_at":"2026-10-30T12:00:00Z"},`+
				`{"id":"soon","resets_left":1,"ends_at":"2026-10-15T12:00:00Z"},`+
				`{"id":"spent","resets_left":0,"ends_at":"2026-10-14T12:00:00Z"}]}}`),
			"https://chatgpt.com/backend-api/wham/usage": func(call apiCall) (int, string) {
				count := map[string]int{"x1": 2, "x2": 0, "x3": 1}[call.AuthIndex]
				return 200, fmt.Sprintf(`{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000}},"rate_limit_reset_credits":{"available_count":%d}}`, count)
			},
			"https://chatgpt.com/backend-api/wham/rate-limit-reset-credits": func(call apiCall) (int, string) {
				if call.AuthIndex == "x3" {
					return 500, ""
				}
				return 200, `{"available_count":2,"credits":[` +
					`{"id":"r1","status":"available","expires_at":"2026-10-30T12:00:00Z"},` +
					`{"id":"r2","status":"available","expires_at":"2026-10-15T12:00:00Z"},` +
					`{"id":"r3","status":"redeemed","expires_at":"2026-10-14T12:00:00Z"}]}`
			},
		},
	}
	result, err := newProvider(t, proxy).Fetch(context.Background(), now)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	items := itemsByID(result.Items)
	for _, id := range []string{"cliproxy-claude-c1-rate-limit-reset-credits", "cliproxy-codex-x1-rate-limit-reset-credits"} {
		if expires := items[id].ExpiresAt; expires == nil || *expires != soon {
			t.Errorf("%s expiresAt = %v; want %d", id, expires, soon)
		}
	}
	// No banked resets means no listing; a failed listing keeps the count.
	for _, id := range []string{"cliproxy-codex-x2-rate-limit-reset-credits", "cliproxy-codex-x3-rate-limit-reset-credits"} {
		if item, ok := items[id]; !ok || item.ExpiresAt != nil {
			t.Errorf("%s = %+v", id, item)
		}
	}
	if items["cliproxy-codex-x3-rate-limit-reset-credits"].Remaining != 1 {
		t.Errorf("failed listing dropped the reset count")
	}
	for _, call := range proxy.calls {
		if call.AuthIndex == "x2" && strings.Contains(call.URL, "rate-limit-reset-credits") {
			t.Errorf("listed credits for an account without banked resets")
		}
	}
}

func TestFetchFailsWhenEveryAccountFails(t *testing.T) {
	proxy := &fakeProxy{t: t,
		files:    []map[string]any{{"auth_index": "a", "provider": "codex"}},
		upstream: map[string]func(apiCall) (int, string){"https://chatgpt.com/": fixed(503, "")},
	}
	_, err := newProvider(t, proxy).Fetch(context.Background(), time.Now())
	if err == nil || !strings.Contains(err.Error(), "codex usage returned HTTP 503") {
		t.Fatalf("err = %v", err)
	}
}

func TestFetchReportsEffectiveFastModePerRoute(t *testing.T) {
	const configured = `[{"name":"GPT-6.3-Astra","fast-mode":true},{"name":"gpt-6.1-sol","fast-mode":true},{"name":"plain","credentials":["x1"]}]`
	for _, tc := range []struct {
		name    string
		routing map[string]string
		want    []model.ModelRoute
	}{
		{"configured", map[string]string{routesPath: configured, fastModePath: `{"overrides":{}}`},
			[]model.ModelRoute{{Model: "GPT-6.3-Astra", FastMode: true}, {Model: "gpt-6.1-sol", FastMode: true}, {Model: "plain"}}},
		{"runtime override wins", map[string]string{routesPath: configured, fastModePath: `{"overrides":{"gpt-6.3-astra":false,"plain":true,"unrouted":true}}`},
			[]model.ModelRoute{{Model: "GPT-6.3-Astra"}, {Model: "gpt-6.1-sol", FastMode: true}, {Model: "plain", FastMode: true}}},
		{"overrides unreadable", map[string]string{routesPath: configured}, nil},
		{"no routes", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := &fakeProxy{t: t, routing: tc.routing,
				files:    []map[string]any{{"auth_index": "x1", "name": "codex.json", "provider": "codex"}},
				upstream: map[string]func(apiCall) (int, string){"https://chatgpt.com/": fixed(200, `{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":604800}}}`)},
			}
			result, err := newProvider(t, proxy).Fetch(context.Background(), time.Now())
			if err != nil || len(result.Items) == 0 {
				t.Fatalf("quota must survive: items=%d err=%v", len(result.Items), err)
			}
			if !slices.Equal(result.ModelRoutes, tc.want) {
				t.Fatalf("routes = %+v, want %+v", result.ModelRoutes, tc.want)
			}
		})
	}
}

func TestFetchRejectedManagementKeyBacksOff(t *testing.T) {
	p := newProvider(t, &fakeProxy{t: t})
	t.Setenv("CLIPROXY_MANAGEMENT_KEY", "wrong")
	result, err := p.Fetch(context.Background(), time.Now())
	if err == nil || !strings.Contains(err.Error(), "management key rejected") || result.RetryAfter < time.Hour {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestFetchRequiresManagementKey(t *testing.T) {
	p := NewWithClient(config.CLIProxyConfig{BaseURL: "http://127.0.0.1:1", ManagementKeyEnv: "USAGENT_TEST_UNSET_KEY"}, nil)
	if _, err := p.Fetch(context.Background(), time.Now()); err == nil || !strings.Contains(err.Error(), "USAGENT_TEST_UNSET_KEY") {
		t.Fatalf("err = %v", err)
	}
}

func TestSelectAccountsDisambiguatesMaskedNames(t *testing.T) {
	accounts := selectAccounts([]credential{
		{AuthIndex: "aaaa1111", Provider: "claude", Email: "jo@example.com"},
		{AuthIndex: "bbbb2222", Provider: "claude", Email: "jules@example.com"},
	})
	if len(accounts) != 2 || accounts[0].name == accounts[1].name || !strings.HasPrefix(accounts[0].name, "j***@example.com #") {
		t.Fatalf("names = %q, %q", accounts[0].name, accounts[1].name)
	}
}

func TestFetchAntigravitySupplementsGeminiFromRetrieveUserQuota(t *testing.T) {
	now := time.Date(2026, 12, 15, 20, 0, 0, 0, time.UTC)
	proxy := &fakeProxy{t: t,
		files: []map[string]any{
			{"auth_index": "ag1", "name": "ag.json", "provider": "antigravity", "email": "ohare@example.com", "project_id": "aicode-consumers"},
		},
		upstream: map[string]func(apiCall) (int, string){
			"https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary": fixed(200, `{
				"groups": [{
					"displayName": "Claude and GPT models",
					"buckets": [
						{"bucketId": "3p-weekly", "displayName": "Weekly Limit Remaining", "window": "weekly", "remainingFraction": 0.99, "resetTime": "2026-12-22T19:24:42Z"},
						{"bucketId": "3p-5h", "displayName": "Five Hour Limit Remaining", "window": "5h", "remainingFraction": 0.95, "resetTime": "2026-12-16T00:24:42Z"}
					]
				}]
			}`),
			"https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuota": fixed(200, `{
				"buckets": [
					{"modelId": "claude-opus-5-5-high", "remainingFraction": 1, "resetTime": "2026-12-16T01:49:04Z"},
					{"modelId": "gemini-3-flash", "remainingFraction": 0.865, "resetTime": "2026-12-16T00:11:54Z"},
					{"modelId": "gemini-4-hydrogen-sonar", "remainingFraction": 0.90, "resetTime": "2026-12-16T00:11:54Z"},
					{"modelId": "tab_flash_lite_preview", "remainingFraction": 1}
				]
			}`),
		},
	}
	result, err := newProvider(t, proxy).Fetch(context.Background(), now)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	items := itemsByID(result.Items)
	want := map[string]struct {
		label     string
		window    string
		remaining float64
		resetAt   int64
	}{
		"cliproxy-antigravity-ag1-gemini-5h": {"Antigravity o***@example.com Gemini 5h", "session", 86.5, time.Date(2026, 12, 16, 0, 11, 54, 0, time.UTC).UnixMilli()},
		"cliproxy-antigravity-ag1-3p-weekly": {"Antigravity o***@example.com Claude & GPT weekly", "weekly", 99, time.Date(2026, 12, 22, 19, 24, 42, 0, time.UTC).UnixMilli()},
		"cliproxy-antigravity-ag1-3p-5h":     {"Antigravity o***@example.com Claude & GPT 5h", "session", 95, time.Date(2026, 12, 16, 0, 24, 42, 0, time.UTC).UnixMilli()},
	}
	if len(result.Items) != len(want) {
		t.Fatalf("got %d items (%v), want %d", len(result.Items), keys(items), len(want))
	}
	for id, exp := range want {
		item, ok := items[id]
		if !ok {
			t.Fatalf("missing item %s; got %v", id, keys(items))
		}
		if item.Label != exp.label || item.Window.ID != exp.window || item.Remaining != exp.remaining {
			t.Errorf("%s = label %q window %q remaining %v; want %q %q %v", id, item.Label, item.Window.ID, item.Remaining, exp.label, exp.window, exp.remaining)
		}
		if item.Reset == nil || item.Reset.ResetAt != exp.resetAt {
			t.Errorf("%s reset = %+v; want %d", id, item.Reset, exp.resetAt)
		}
	}
}

func TestFetchAntigravityGeminiModelsGroupFromSummary(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	var sawUA string
	proxy := &fakeProxy{t: t,
		files: []map[string]any{
			{"auth_index": "ag1", "name": "ag.json", "provider": "antigravity", "display_name": "AG", "project_id": "aicode-consumers"},
		},
		upstream: map[string]func(apiCall) (int, string){
			"https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary": func(call apiCall) (int, string) {
				sawUA = call.Header["User-Agent"]
				return 200, `{
					"groups": [
						{
							"displayName": "Gemini Models",
							"buckets": [
								{"bucketId": "gemini-weekly", "displayName": "Weekly Limit Remaining", "window": "weekly", "remainingFraction": 0.8125, "resetTime": "2026-12-22T22:36:43Z"},
								{"bucketId": "gemini-5h", "displayName": "Five Hour Limit Remaining", "window": "5h", "remainingFraction": 0.6625, "resetTime": "2026-12-16T10:11:54Z"}
							]
						},
						{
							"displayName": "Claude and GPT models",
							"buckets": [
								{"bucketId": "3p-weekly", "displayName": "Weekly Limit Remaining", "window": "weekly", "remainingFraction": 1, "resetTime": "2026-12-22T19:24:42Z"},
								{"bucketId": "3p-5h", "displayName": "Five Hour Limit Remaining", "window": "5h", "remainingFraction": 1}
							]
						}
					]
				}`
			},
		},
	}
	result, err := newProvider(t, proxy).Fetch(context.Background(), now)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !strings.Contains(sawUA, "antigravity/cli/1.5.") {
		t.Errorf("User-Agent = %q; want antigravity/cli/1.5.x", sawUA)
	}
	items := itemsByID(result.Items)
	want := map[string]struct {
		label     string
		window    string
		remaining float64
	}{
		"cliproxy-antigravity-ag1-gemini-weekly": {"Antigravity AG Gemini weekly", "weekly", 81.25},
		"cliproxy-antigravity-ag1-gemini-5h":     {"Antigravity AG Gemini 5h", "session", 66.25},
		"cliproxy-antigravity-ag1-3p-weekly":     {"Antigravity AG Claude & GPT weekly", "weekly", 100},
		"cliproxy-antigravity-ag1-3p-5h":         {"Antigravity AG Claude & GPT 5h", "session", 100},
	}
	if len(result.Items) != len(want) {
		t.Fatalf("got %d items (%v), want %d", len(result.Items), keys(items), len(want))
	}
	for id, exp := range want {
		item, ok := items[id]
		if !ok {
			t.Fatalf("missing item %s; got %v", id, keys(items))
		}
		if item.Label != exp.label || item.Window.ID != exp.window || item.Remaining != exp.remaining {
			t.Errorf("%s = label %q window %q remaining %v; want %q %q %v", id, item.Label, item.Window.ID, item.Remaining, exp.label, exp.window, exp.remaining)
		}
	}
}

func TestFetchXAIUnusedUnifiedSubscriptionPeriodReportsFullRemaining(t *testing.T) {
	now := time.Date(2026, 12, 15, 20, 46, 0, 0, time.UTC)
	proxy := &fakeProxy{t: t,
		files: []map[string]any{
			{"auth_index": "sub", "name": "grok-sub.json", "provider": "xai", "email": "sub@example.com"},
			{"auth_index": "free", "name": "grok-free.json", "provider": "xai", "email": "free@example.com"},
		},
		upstream: map[string]func(apiCall) (int, string){
			"https://cli-chat-proxy.grok.com/v1/billing?format=credits": fixed(200, `{"config":{"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","start":"2026-12-15T20:44:42Z","end":"2026-12-22T20:44:42Z"},"isUnifiedBillingUser":true}}`),
			"https://cli-chat-proxy.grok.com/v1/billing":                fixed(200, `{"config":{"monthlyLimit":{"val":0},"used":{"val":0}}}`),
			"https://cli-chat-proxy.grok.com/v1/user?include=subscription": func(call apiCall) (int, string) {
				if call.AuthIndex == "sub" {
					return 200, `{"cursorMerged":true,"subscriptionTier":"GrokPro"}`
				}
				return 200, `{"cursorMerged":false,"subscriptionTier":null}`
			},
		},
	}
	result, err := newProvider(t, proxy).Fetch(context.Background(), now)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	items := itemsByID(result.Items)
	subItem, ok := items["cliproxy-xai-sub-credits"]
	if !ok {
		t.Fatalf("missing subscribed grok item; got %v", keys(items))
	}
	wantReset := time.Date(2026, 12, 22, 20, 44, 42, 0, time.UTC).UnixMilli()
	if subItem.Remaining != 100 || subItem.Window.ID != "weekly" || subItem.Reset == nil || subItem.Reset.ResetAt != wantReset {
		t.Errorf("subItem = %+v; want 100%% weekly resetting at %d", subItem, wantReset)
	}
	freeItem, ok := items["cliproxy-xai-free-status"]
	if !ok || freeItem.Error == nil || freeItem.Error.Message != "grok billing reported no subscription quota" {
		t.Errorf("freeItem = %+v; want no subscription quota error", freeItem)
	}
}

func TestSelectAccountsPrefersDisplayNameOverNoteAndMaskedEmail(t *testing.T) {
	accounts := selectAccounts([]credential{
		{AuthIndex: "a1", Provider: "claude", Email: "c@example.com", DisplayName: "CJ", Note: "fallback"},
		{AuthIndex: "a2", Provider: "codex", Email: "o@example.com", Note: "OJ"},
	})
	if len(accounts) != 2 || accounts[0].name != "CJ" || accounts[1].name != "OJ" {
		t.Fatalf("accounts = %+v", accounts)
	}
}

func TestFetchPropagatesSubscriptionDeadlines(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	subEnd := time.Date(2026, 12, 19, 18, 30, 0, 0, time.UTC)
	cancelsAt := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	renewsAt := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	effective := time.Date(2026, 12, 19, 18, 30, 0, 0, time.UTC)
	claudeDateOnly := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)

	proxy := &fakeProxy{t: t,
		files: []map[string]any{
			{
				"auth_index":             "x1",
				"provider":               "codex",
				"display_name":           "Cancelling",
				"subscription_ends_at":   subEnd.Format(time.RFC3339),
				"cancels_at":             cancelsAt.Format(time.RFC3339),
				"will_renew":             false,
				"subscription_renews_at": renewsAt.Format(time.RFC3339),
				"effective_deadline":     effective.Format(time.RFC3339),
			},
			{
				"auth_index":           "c1",
				"provider":             "claude",
				"display_name":         "DateOnly",
				"subscription_ends_at": "2026-12-25",
				"will_renew":           true,
			},
			{
				"auth_index":   "x2",
				"provider":     "codex",
				"display_name": "Plain",
			},
			{
				"auth_index":           "c2",
				"provider":             "claude",
				"display_name":         "Failing",
				"subscription_ends_at": subEnd.Format(time.RFC3339),
				"will_renew":           false,
			},
		},
		upstream: map[string]func(apiCall) (int, string){
			"https://chatgpt.com/backend-api/wham/usage": fixed(200, `{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000,"reset_after_seconds":60},"secondary_window":{"used_percent":30,"limit_window_seconds":604800,"reset_after_seconds":360000}}}`),
			"https://api.anthropic.com/api/oauth/usage": func(call apiCall) (int, string) {
				if call.AuthIndex == "c2" {
					return 500, `{"error":"boom"}`
				}
				return 200, `{"limits":[{"kind":"session","percent":20},{"kind":"weekly_all","percent":40}]}`
			},
		},
	}

	result, err := newProvider(t, proxy).Fetch(context.Background(), now)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	items := itemsByID(result.Items)

	// Codex cancelling account: all windows inherit every field, including willRenew=false.
	for _, id := range []string{"cliproxy-codex-x1-primary", "cliproxy-codex-x1-secondary"} {
		item, ok := items[id]
		if !ok {
			t.Fatalf("missing %s; got %v", id, keys(items))
		}
		if item.SubscriptionEndsAt == nil || *item.SubscriptionEndsAt != subEnd.UnixMilli() {
			t.Errorf("%s subscriptionEndsAt = %v; want %d", id, item.SubscriptionEndsAt, subEnd.UnixMilli())
		}
		if item.CancelsAt == nil || *item.CancelsAt != cancelsAt.UnixMilli() {
			t.Errorf("%s cancelsAt = %v; want %d", id, item.CancelsAt, cancelsAt.UnixMilli())
		}
		if item.WillRenew == nil || *item.WillRenew != false {
			t.Errorf("%s willRenew = %v; want false", id, item.WillRenew)
		}
		if item.SubscriptionRenewsAt == nil || *item.SubscriptionRenewsAt != renewsAt.UnixMilli() {
			t.Errorf("%s subscriptionRenewsAt = %v; want %d", id, item.SubscriptionRenewsAt, renewsAt.UnixMilli())
		}
		if item.EffectiveDeadline == nil || *item.EffectiveDeadline != effective.UnixMilli() {
			t.Errorf("%s effectiveDeadline = %v; want %d", id, item.EffectiveDeadline, effective.UnixMilli())
		}
		raw, err := json.Marshal(item)
		if err != nil {
			t.Fatalf("marshal %s: %v", id, err)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("unmarshal %s: %v", id, err)
		}
		if v, ok := obj["willRenew"]; !ok || v != false {
			t.Errorf("%s JSON willRenew = %#v (present=%v); want false", id, v, ok)
		}
		for _, field := range []string{"subscriptionEndsAt", "cancelsAt", "subscriptionRenewsAt", "effectiveDeadline"} {
			if _, ok := obj[field]; !ok {
				t.Errorf("%s JSON missing %s: %s", id, field, string(raw))
			}
		}
	}

	// Claude account with date-only subscription_ends_at and will_renew=true omits absent fields.
	cItem, ok := items["cliproxy-claude-c1-oauth-weekly-all"]
	if !ok {
		t.Fatalf("missing claude item; got %v", keys(items))
	}
	if cItem.SubscriptionEndsAt == nil || *cItem.SubscriptionEndsAt != claudeDateOnly.UnixMilli() {
		t.Errorf("claude subscriptionEndsAt = %v; want %d", cItem.SubscriptionEndsAt, claudeDateOnly.UnixMilli())
	}
	if cItem.WillRenew == nil || *cItem.WillRenew != true {
		t.Errorf("claude willRenew = %v; want true", cItem.WillRenew)
	}
	if cItem.CancelsAt != nil || cItem.SubscriptionRenewsAt != nil || cItem.EffectiveDeadline != nil {
		t.Errorf("claude unexpected optional fields: %+v", cItem)
	}

	// Plain account without subscription fields omits all five JSON keys.
	plain, ok := items["cliproxy-codex-x2-secondary"]
	if !ok {
		t.Fatalf("missing plain codex item; got %v", keys(items))
	}
	rawPlain, err := json.Marshal(plain)
	if err != nil {
		t.Fatalf("marshal plain: %v", err)
	}
	var plainObj map[string]any
	if err := json.Unmarshal(rawPlain, &plainObj); err != nil {
		t.Fatalf("unmarshal plain: %v", err)
	}
	for _, field := range []string{"subscriptionEndsAt", "cancelsAt", "willRenew", "subscriptionRenewsAt", "effectiveDeadline"} {
		if _, exists := plainObj[field]; exists {
			t.Errorf("plain item JSON should omit %s: %s", field, string(rawPlain))
		}
	}

	// Failing account error row still carries subscription metadata.
	failed, ok := items["cliproxy-claude-c2-status"]
	if !ok || failed.Error == nil {
		t.Fatalf("missing failed status item: %+v", failed)
	}
	if failed.SubscriptionEndsAt == nil || *failed.SubscriptionEndsAt != subEnd.UnixMilli() || failed.WillRenew == nil || *failed.WillRenew != false {
		t.Errorf("failed item lost subscription metadata: %+v", failed)
	}
}

func keys(m map[string]model.QuotaItem) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestResetCheckUsesCreditExpiryOnlyAsPollHint(t *testing.T) {
	now := time.Date(2031, 4, 5, 6, 0, 0, 0, time.UTC)
	due := now.Add(10 * time.Minute)
	expires := due.Add(20 * time.Minute).UnixMilli()
	soon := now.Add(time.Minute).UnixMilli()
	target := ResetTarget{Kind: "claude", AuthIndex: "idx-3"}
	timing := model.ResetTiming{ExpiryLeadMs: 1200000, ExpiryTriggerAt: due.UnixMilli(), CreditExpiresAt: expires}
	items := []model.QuotaItem{
		{ID: "cliproxy-claude-idx-3-oauth-weekly-all", State: "fresh", Window: model.Window{ID: "weekly", ResetAt: &soon}, SubscriptionEndsAt: &soon, EffectiveDeadline: &soon, Remaining: 51},
		{ID: "cliproxy-claude-idx-3-rate-limit-reset-credits", State: "fresh", Window: model.Window{ID: "resetCredits"}, ExpiresAt: &expires},
		{ID: "cliproxy-claude-idx-3-fable-reset-credits", State: "fresh", ExpiresAt: &soon},
	}
	if target.NeedsCheck(items, timing, now) || !target.NeedsCheck(items, timing, due) || target.NeedsCheck(items, model.ResetTiming{}, due) {
		t.Fatal("wrong deadline or broadened an existing arm")
	}
	items[1].ExpiresAt = &soon
	if !target.NeedsCheck(items, timing, now) {
		t.Fatal("missed earlier inventory")
	}
	noCredit := model.ResetTiming{ExpiryLeadMs: 1200000, NoCredit: true}
	items[1].ExpiresAt = nil
	if !target.NeedsCheck(items, timing, now) {
		t.Fatal("missed a credit that disappeared")
	}
	for _, left := range []float64{0, 51} {
		items[0].Remaining = left
		if target.NeedsCheck(items, noCredit, due) {
			t.Fatalf("kept checking with nothing to use at %g%%", left)
		}
	}
	items[1].Remaining = 1
	if !target.NeedsCheck(items, noCredit, now) {
		t.Fatal("missed a new credit")
	}
	fable := target
	fable.Limit = model.LimitFable
	items = append(items, model.QuotaItem{ID: "cliproxy-claude-idx-3-oauth-fable-weekly", State: "fresh", Window: model.Window{ID: "fableWeekly"}})
	if !fable.NeedsCheck(items, model.ResetTiming{}, now) || target.NeedsCheck(items, model.ResetTiming{}, now) {
		t.Fatal("Fable at zero must wake the Fable arm only")
	}
	items[0].State = "stale"
	if target.NeedsCheck(items, timing, due) {
		t.Fatal("used stale account data")
	}
}
