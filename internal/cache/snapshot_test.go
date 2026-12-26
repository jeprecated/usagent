package cache

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jeprecated/usagent/internal/model"
	"github.com/jeprecated/usagent/internal/providers"
)

func TestStoreSaveLoadAtomicSnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state", "snapshot.json")
	store := NewStore(path)
	now := time.UnixMilli(1000)
	store.UpsertSuccess("claude-code", "Claude", []model.QuotaItem{{ID: "x", Provider: "claude-code", Label: "X", Window: model.Window{ID: "session", Label: "S", Kind: "rolling"}, Unit: "percent", Limit: 100, Used: 1, Remaining: 99, PercentUsed: 1, Visible: true}}, now, 1000, 2000)
	if err := store.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("state not saved: %v", err)
	}
	loaded := NewStore(path)
	if err := loaded.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	usage := loaded.Overview(now, []model.Provider{{ID: "claude-code", Label: "Claude", Source: "pull"}})
	if len(usage.QuotaItems) != 1 || usage.QuotaItems[0].ID != "x" {
		t.Fatalf("items=%+v", usage.QuotaItems)
	}
}

func TestFailureWithoutPriorSuccessMarksProviderError(t *testing.T) {
	store := NewStore("")
	store.MarkFailure("openai", "OpenAI", time.UnixMilli(1000), 0, errors.New("openai costs returned HTTP 500"), 600000)
	usage := store.Overview(time.UnixMilli(1000), []model.Provider{{ID: "openai", Label: "OpenAI", Source: "pull"}})
	if usage.Providers[0].State != model.ProviderStateError || usage.Providers[0].Error == nil {
		t.Fatalf("provider=%+v", usage.Providers[0])
	}
	if store.NeedsRefresh("openai", time.UnixMilli(1000+599999)) {
		t.Fatal("provider should not refresh again before refresh interval after failure")
	}
}

func TestFailureRetryAfterCannotShortenConfiguredRefresh(t *testing.T) {
	store := NewStore("")
	store.MarkFailure("claude-code", "Claude", time.UnixMilli(1000), time.Second, errors.New("claude oauth usage returned HTTP 429"), 300000)
	if store.NeedsRefresh("claude-code", time.UnixMilli(1000+299999)) {
		t.Fatal("short Retry-After should not cause retry before configured refresh interval")
	}
	if !store.NeedsRefresh("claude-code", time.UnixMilli(1000+300000)) {
		t.Fatal("provider should refresh at configured refresh interval")
	}
}

func TestConsecutiveFailuresBackOffAndSuccessResets(t *testing.T) {
	store := NewStore("")
	store.MarkFailure("claude-code", "Claude", time.UnixMilli(1000), 0, errors.New("rate limited"), 300000)
	if store.NeedsRefresh("claude-code", time.UnixMilli(1000+300000-1)) {
		t.Fatal("first failure should wait base refresh interval")
	}
	store.MarkFailure("claude-code", "Claude", time.UnixMilli(1000+300000), 0, errors.New("rate limited"), 300000)
	if store.NeedsRefresh("claude-code", time.UnixMilli(1000+300000+600000-1)) {
		t.Fatal("second consecutive failure should double refresh interval")
	}
	if !store.NeedsRefresh("claude-code", time.UnixMilli(1000+300000+600000)) {
		t.Fatal("provider should be due after doubled backoff")
	}
	store.UpsertSuccess("claude-code", "Claude", []model.QuotaItem{{ID: "x", Provider: "claude-code", Label: "X", Visible: true}}, time.UnixMilli(1000+900000), 300000, 900000)
	store.MarkFailure("claude-code", "Claude", time.UnixMilli(1000+1200000), 0, errors.New("rate limited"), 300000)
	if store.NeedsRefresh("claude-code", time.UnixMilli(1000+1200000+300000-1)) {
		t.Fatal("success should reset consecutive failure backoff")
	}
	if !store.NeedsRefresh("claude-code", time.UnixMilli(1000+1200000+300000)) {
		t.Fatal("provider should use base interval after success reset")
	}
}

func TestFailureAfterPriorSuccessServesStaleCachedItems(t *testing.T) {
	for _, tc := range []struct{ id, label string }{{"claude-code", "Claude"}, {"openai", "OpenAI"}, {"z-ai", "z.ai"}, {"custom-one", "Custom"}} {
		t.Run(tc.id, func(t *testing.T) {
			store := NewStore("")
			store.UpsertSuccess(tc.id, tc.label, []model.QuotaItem{{ID: "x", Provider: tc.id, Label: "X", Window: model.Window{ID: "session", Label: "S", Kind: "rolling"}, Unit: "percent", Limit: 100, Used: 10, Remaining: 90, PercentUsed: 10, Severity: "ok", Visible: true}}, time.UnixMilli(1000), 100, 200)
			store.MarkFailure(tc.id, tc.label, time.UnixMilli(1500), 3*time.Second, errors.New("rate limited"), 100)
			usage := store.Overview(time.UnixMilli(1500), []model.Provider{{ID: tc.id, Label: tc.label, Source: "pull"}})
			if len(usage.QuotaItems) != 1 {
				t.Fatalf("items=%+v", usage.QuotaItems)
			}
			item := usage.QuotaItems[0]
			if item.State != "stale" || item.Severity != "warning" || item.Error == nil {
				t.Fatalf("item=%+v", item)
			}
			if usage.Providers[0].State != model.ProviderStateError {
				t.Fatalf("provider state=%s", usage.Providers[0].State)
			}
		})
	}
}

func TestStorePreservesAndClonesSubscriptionMetadata(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot.json")
	store := NewStore(path)
	now := time.UnixMilli(1000)
	subEnd := int64(200000)
	cancels := int64(210000)
	renews := int64(300000)
	deadline := int64(190000)
	willRenew := false
	store.UpsertSuccess("cliproxy", "CLIProxy", []model.QuotaItem{{
		ID:                   "cliproxy-codex-x1-secondary",
		Provider:             "cliproxy",
		Label:                "Codex x1 weekly",
		Window:               model.Window{ID: "weekly", Label: "W", Kind: "weekly"},
		Unit:                 "percent",
		Limit:                100,
		Used:                 20,
		Remaining:            80,
		PercentUsed:          20,
		Visible:              true,
		SubscriptionEndsAt:   &subEnd,
		CancelsAt:            &cancels,
		WillRenew:            &willRenew,
		SubscriptionRenewsAt: &renews,
		EffectiveDeadline:    &deadline,
	}}, now, 1000, 2000)
	if err := store.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Mutating returned overview pointers must not mutate store state.
	first := store.Overview(now, []model.Provider{{ID: "cliproxy", Label: "CLIProxy", Source: "pull"}})
	*first.QuotaItems[0].SubscriptionEndsAt = 999999
	*first.QuotaItems[0].WillRenew = true

	second := store.Overview(now, []model.Provider{{ID: "cliproxy", Label: "CLIProxy", Source: "pull"}})
	item := second.QuotaItems[0]
	if item.SubscriptionEndsAt == nil || *item.SubscriptionEndsAt != subEnd || item.WillRenew == nil || *item.WillRenew != false {
		t.Fatalf("in-memory clone mutated: %+v", item)
	}

	loaded := NewStore(path)
	if err := loaded.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	diskItem := loaded.Overview(now, []model.Provider{{ID: "cliproxy", Label: "CLIProxy", Source: "pull"}}).QuotaItems[0]
	if diskItem.SubscriptionEndsAt == nil || *diskItem.SubscriptionEndsAt != subEnd ||
		diskItem.CancelsAt == nil || *diskItem.CancelsAt != cancels ||
		diskItem.WillRenew == nil || *diskItem.WillRenew != false ||
		diskItem.SubscriptionRenewsAt == nil || *diskItem.SubscriptionRenewsAt != renews ||
		diskItem.EffectiveDeadline == nil || *diskItem.EffectiveDeadline != deadline {
		t.Fatalf("disk reload lost subscription metadata: %+v", diskItem)
	}
}

type routedProvider struct{}

func (routedProvider) ID() string    { return "cliproxy" }
func (routedProvider) Label() string { return "CLIProxy" }
func (routedProvider) Fetch(context.Context, time.Time) (providers.Result, error) {
	return providers.Result{}, nil
}

func TestModelRoutesReachOverviewAndSurviveReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snapshot.json")
	store := NewStore(path)
	now := time.UnixMilli(1000)
	want := []model.ModelRoute{{Model: "gpt-6.3-astra", FastMode: true}}
	result := providers.Result{Items: []model.QuotaItem{{ID: "x", Provider: "cliproxy"}}, ModelRoutes: want}
	if err := ApplyFetch(store, routedProvider{}, result, nil, now, 1000, 2000); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(); err != nil {
		t.Fatal(err)
	}
	loaded := NewStore(path)
	if err := loaded.Load(); err != nil {
		t.Fatal(err)
	}
	usage := loaded.Overview(now, []model.Provider{{ID: "cliproxy"}})
	if got := usage.Providers[0].ModelRoutes; !slices.Equal(got, want) {
		t.Fatalf("routes = %+v", got)
	}
	// A refresh that no longer reports routes clears them.
	result.ModelRoutes = nil
	_ = ApplyFetch(loaded, routedProvider{}, result, nil, now, 1000, 2000)
	if got := loaded.Overview(now, []model.Provider{{ID: "cliproxy"}}).Providers[0].ModelRoutes; got != nil {
		t.Fatalf("stale routes = %+v", got)
	}
}
