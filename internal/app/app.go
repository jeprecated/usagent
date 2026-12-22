package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jeprecated/usagent/internal/analysis"
	"github.com/jeprecated/usagent/internal/cache"
	"github.com/jeprecated/usagent/internal/config"
	"github.com/jeprecated/usagent/internal/history"
	"github.com/jeprecated/usagent/internal/model"
	"github.com/jeprecated/usagent/internal/providers"
	"github.com/jeprecated/usagent/internal/providers/anthropic"
	"github.com/jeprecated/usagent/internal/providers/chatgpt"
	"github.com/jeprecated/usagent/internal/providers/claude"
	"github.com/jeprecated/usagent/internal/providers/cliproxy"
	"github.com/jeprecated/usagent/internal/providers/cursor"
	"github.com/jeprecated/usagent/internal/providers/custom"
	"github.com/jeprecated/usagent/internal/providers/noop"
	"github.com/jeprecated/usagent/internal/providers/openai"
	"github.com/jeprecated/usagent/internal/providers/zai"
	"github.com/jeprecated/usagent/internal/resetevents"
)

type ProviderTiming struct{ RefreshMs, StaleMs int64 }

type App struct {
	Cfg               config.Config
	Store             *cache.Store
	History           *history.Store
	Providers         []providers.Provider
	Timings           map[string]ProviderTiming
	StartedAt         int64
	Logger            *slog.Logger
	mu                sync.Mutex
	inFlight          map[string]bool
	refreshes         sync.WaitGroup
	resetNow          func() time.Time
	resetMu           sync.Mutex
	claudeResetMu     sync.Mutex
	cliProxyResetMu   sync.Mutex
	resetOnceDaemon   atomic.Bool
	resetEventsDaemon atomic.Bool
	ResetEvents       *resetevents.Store
}

func New(cfg config.Config, logger *slog.Logger) *App {
	if logger == nil {
		logger = slog.Default()
	}
	ps := []providers.Provider{}
	timings := map[string]ProviderTiming{}
	labels := labelsFor(cfg)
	active := map[string]bool{}
	if cfg.Providers.ClaudeOAuth.Enabled {
		p := claude.New(cfg.Providers.ClaudeOAuth)
		ps = append(ps, p)
		timings[p.ID()] = ProviderTiming{RefreshMs: cfg.Providers.ClaudeOAuth.RefreshMs, StaleMs: cfg.Providers.ClaudeOAuth.StaleMs}
		active[p.ID()] = true
	}
	if cfg.Providers.ChatGPT.Enabled {
		p := chatgpt.New(cfg.Providers.ChatGPT)
		ps = append(ps, p)
		timings[p.ID()] = ProviderTiming{RefreshMs: cfg.Providers.ChatGPT.RefreshMs, StaleMs: cfg.Providers.ChatGPT.StaleMs}
		active[p.ID()] = true
	}
	if cfg.Providers.OpenAI.Enabled {
		p := openai.New(cfg.Providers.OpenAI)
		ps = append(ps, p)
		timings[p.ID()] = ProviderTiming{RefreshMs: cfg.Providers.OpenAI.RefreshMs, StaleMs: cfg.Providers.OpenAI.StaleMs}
		active[p.ID()] = true
	}
	if cfg.Providers.Anthropic.Enabled {
		p := anthropic.New(cfg.Providers.Anthropic)
		ps = append(ps, p)
		timings[p.ID()] = ProviderTiming{RefreshMs: cfg.Providers.Anthropic.RefreshMs, StaleMs: cfg.Providers.Anthropic.StaleMs}
		active[p.ID()] = true
		if !contains(cfg.UsageView.Providers, p.ID()) {
			cfg.UsageView.Providers = append(cfg.UsageView.Providers, p.ID())
		}
	}
	if cfg.Providers.ZAI.Enabled {
		p := zai.New(cfg.Providers.ZAI)
		ps = append(ps, p)
		timings[p.ID()] = ProviderTiming{RefreshMs: cfg.Providers.ZAI.RefreshMs, StaleMs: cfg.Providers.ZAI.StaleMs}
		active[p.ID()] = true
	}
	if cfg.Providers.Cursor.Enabled {
		p := cursor.New(cfg.Providers.Cursor)
		ps = append(ps, p)
		timings[p.ID()] = ProviderTiming{RefreshMs: cfg.Providers.Cursor.RefreshMs, StaleMs: cfg.Providers.Cursor.StaleMs}
		active[p.ID()] = true
	}
	if cfg.Providers.CLIProxy.Enabled {
		p := cliproxy.New(cfg.Providers.CLIProxy)
		ps = append(ps, p)
		timings[p.ID()] = ProviderTiming{RefreshMs: cfg.Providers.CLIProxy.RefreshMs, StaleMs: cfg.Providers.CLIProxy.StaleMs}
		active[p.ID()] = true
		if !contains(cfg.UsageView.Providers, p.ID()) {
			cfg.UsageView.Providers = append(cfg.UsageView.Providers, p.ID())
		}
	}
	for _, cp := range cfg.Providers.Custom {
		if !cp.Enabled {
			continue
		}
		p := custom.New(cp)
		ps = append(ps, p)
		timings[p.ID()] = ProviderTiming{RefreshMs: cp.RefreshMs, StaleMs: cp.StaleMs}
		active[p.ID()] = true
		labels[p.ID()] = p.Label()
		if !contains(cfg.UsageView.Providers, p.ID()) {
			cfg.UsageView.Providers = append(cfg.UsageView.Providers, p.ID())
		}
	}
	for _, id := range cfg.UsageView.Providers {
		if active[id] {
			continue
		}
		label := labels[id]
		if label == "" {
			label = LabelFor(id)
		}
		ps = append(ps, noop.New(id, label))
		timings[id] = ProviderTiming{RefreshMs: cfg.Quota.RefreshMs, StaleMs: max(cfg.Quota.RefreshMs*3, int64((15*time.Minute)/time.Millisecond))}
	}
	return &App{resetNow: time.Now, ResetEvents: resetevents.New(cfg.Server.StatePath), Cfg: cfg, Store: cache.NewStore(cfg.Server.StatePath), History: history.NewStore(history.DefaultPath(cfg.Server.StatePath)), Providers: ps, Timings: timings, StartedAt: time.Now().UnixMilli(), Logger: logger, inFlight: map[string]bool{}}
}

func LabelFor(id string) string {
	switch id {
	case "claude-code":
		return "Claude"
	case "chatgpt":
		return "ChatGPT Pro"
	case "openai":
		return "OpenAI API"
	case "anthropic":
		return "Anthropic API"
	case "z-ai":
		return "z.ai"
	case "cursor":
		return "Cursor"
	case "cliproxy":
		return "CLIProxy"
	default:
		return id
	}
}

func labelsFor(cfg config.Config) map[string]string {
	labels := map[string]string{"claude-code": "Claude", "chatgpt": "ChatGPT Pro", "openai": "OpenAI API", "anthropic": "Anthropic API", "z-ai": "z.ai", "cursor": "Cursor", "cliproxy": "CLIProxy"}
	for _, cp := range cfg.Providers.Custom {
		if cp.Label != "" {
			labels[cp.ID] = cp.Label
		}
	}
	return labels
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func (a *App) LoadState() error {
	if err := a.Store.Load(); err != nil {
		return err
	}
	if a.History != nil {
		if err := a.History.Load(); err != nil {
			a.Logger.Warn("usage history load failed", "error", err)
		}
	}
	return nil
}

func (a *App) ProviderModels() []model.Provider {
	labels := labelsFor(a.Cfg)
	out := make([]model.Provider, 0, len(a.Cfg.UsageView.Providers))
	for _, id := range a.Cfg.UsageView.Providers {
		label := labels[id]
		if label == "" {
			label = LabelFor(id)
		}
		metadata := providerMetadataFor(a.Cfg, id)
		out = append(out, model.Provider{ID: id, Label: label, Source: "pull", Tier: metadata.Tier, Tags: cloneStrings(metadata.Tags)})
	}
	return out
}

func (a *App) Usage(now time.Time) model.Usage {
	u := a.Store.Overview(now, a.ProviderModels())
	a.enrichQuotaMetadata(&u)
	u.StartedAt = a.StartedAt
	reset := a.ChatGPTResetOnceStatus()
	if reset.Status != "off" {
		u.ChatGPTResetOnce = &reset
	}
	claudeReset := a.ClaudeResetOnceStatus()
	if claudeReset.Status != "off" {
		u.ClaudeResetOnce = &claudeReset
	}
	u.CLIProxyResetOnce = a.cliProxyResetSummaries()
	return u
}

func (a *App) enrichQuotaMetadata(u *model.Usage) {
	for i := range u.QuotaItems {
		providerMetadata := providerMetadataFor(a.Cfg, u.QuotaItems[i].Provider)
		u.QuotaItems[i].ProviderTier = providerMetadata.Tier
		u.QuotaItems[i].ProviderTags = cloneStrings(providerMetadata.Tags)
		if providerMetadata.Models != nil {
			modelMetadata, ok := providerMetadata.Models[u.QuotaItems[i].ID]
			if ok {
				u.QuotaItems[i].ModelTier = modelMetadata.Tier
				u.QuotaItems[i].ModelTags = cloneStrings(modelMetadata.Tags)
			}
		}
	}
}

func providerMetadataFor(cfg config.Config, id string) config.ProviderMetadataConfig {
	switch id {
	case "claude-code":
		return cfg.Providers.ClaudeOAuth.Metadata
	case "chatgpt":
		return cfg.Providers.ChatGPT.Metadata
	case "openai":
		return cfg.Providers.OpenAI.Metadata
	case "anthropic":
		return cfg.Providers.Anthropic.Metadata
	case "z-ai":
		return cfg.Providers.ZAI.Metadata
	case "cursor":
		return cfg.Providers.Cursor.Metadata
	case "cliproxy":
		return cfg.Providers.CLIProxy.Metadata
	default:
		for _, cp := range cfg.Providers.Custom {
			if cp.ID == id {
				return cp.Metadata
			}
		}
		return config.ProviderMetadataConfig{}
	}
}

func cloneStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func (a *App) BurnRateEstimates(items []model.QuotaItem, now time.Time) map[string]analysis.BurnRateEstimate {
	out := map[string]analysis.BurnRateEstimate{}
	if a.History == nil {
		return out
	}
	for key, rate := range a.History.Rates(items, now) {
		out[key] = analysis.BurnRateEstimate{
			BurnPerMs:    rate.BurnPerMs,
			Source:       rate.Source,
			Confidence:   rate.Confidence,
			Since:        rate.Since,
			Until:        rate.Until,
			Samples:      rate.Samples,
			WindowToDate: rate.WindowToDate,
		}
	}
	return out
}

func (a *App) ChatGPTResetCredits(ctx context.Context, now time.Time) (model.ChatGPTResetCreditsResponse, error) {
	p := a.chatGPTProvider()
	if p == nil {
		return model.ChatGPTResetCreditsResponse{}, errors.New("chatgpt provider is not enabled")
	}
	return p.ListResetCredits(ctx, now)
}

func (a *App) ConsumeChatGPTResetCredit(ctx context.Context, creditID, redeemRequestID string, now time.Time) (model.ChatGPTResetConsumeResponse, error) {
	if !a.Cfg.Providers.ChatGPT.AllowResetConsume {
		return model.ChatGPTResetConsumeResponse{}, errors.New("chatgpt reset credit consumption is disabled")
	}
	p := a.chatGPTProvider()
	if p == nil {
		return model.ChatGPTResetConsumeResponse{}, errors.New("chatgpt provider is not enabled")
	}
	return a.consumeManualResetCredit(ctx, p, creditID, redeemRequestID, now)
}

func (a *App) ClaudeResetCredits(ctx context.Context, now time.Time) (model.ClaudeResetCreditsResponse, error) {
	p := a.claudeProvider()
	if p == nil {
		return model.ClaudeResetCreditsResponse{}, errors.New("claude-code provider is not enabled")
	}
	return p.ListResetCredits(ctx, now)
}

func (a *App) ConsumeClaudeResetCredit(ctx context.Context, creditID, redeemRequestID string, now time.Time) (model.ClaudeResetConsumeResponse, error) {
	if !a.Cfg.Providers.ClaudeOAuth.AllowResetConsume {
		return model.ClaudeResetConsumeResponse{}, errors.New("claude reset credit consumption is disabled")
	}
	p := a.claudeProvider()
	if p == nil {
		return model.ClaudeResetConsumeResponse{}, errors.New("claude-code provider is not enabled")
	}
	return a.consumeManualClaudeResetCredit(ctx, p, creditID, redeemRequestID, now)
}

func (a *App) chatGPTProvider() *chatgpt.Provider {
	for _, p := range a.Providers {
		if cp, ok := p.(*chatgpt.Provider); ok {
			return cp
		}
	}
	return nil
}

func (a *App) claudeProvider() *claude.Provider {
	for _, p := range a.Providers {
		if cp, ok := p.(*claude.Provider); ok {
			return cp
		}
	}
	return nil
}

func (a *App) RefreshDue(ctx context.Context, now time.Time) {
	for _, p := range a.Providers {
		if a.Store.NeedsRefresh(p.ID(), now) {
			a.refreshes.Add(1)
			go func() {
				defer a.refreshes.Done()
				a.RefreshOne(ctx, p, now)
			}()
		}
	}
}

func (a *App) RefreshOne(ctx context.Context, p providers.Provider, now time.Time) {
	if !a.enter(p.ID()) {
		return
	}
	defer a.leave(p.ID())
	if cp, ok := p.(*chatgpt.Provider); ok && a.resetOnceDaemon.Load() {
		a.refreshChatGPTResetOnce(ctx, cp, now)
		return
	}
	if cp, ok := p.(*claude.Provider); ok && a.resetOnceDaemon.Load() {
		a.refreshClaudeResetOnce(ctx, cp, now)
		return
	}
	result, err := p.Fetch(ctx, now)
	a.recordRefresh(p, result, err, now)
	if cp, ok := p.(*cliproxy.Provider); ok && err == nil && a.resetOnceDaemon.Load() {
		a.refreshCLIProxyResets(ctx, cp, result.Items)
	}
}

// EnableResetEvents is daemon-only: local CLI refreshes never write the event log.
func (a *App) EnableResetEvents() error {
	if err := a.ResetEvents.Load(); err != nil {
		return err
	}
	a.resetEventsDaemon.Store(true)
	return nil
}

func (a *App) recordRefresh(p providers.Provider, result providers.Result, err error, now time.Time) {
	if err == nil && a.resetEventsDaemon.Load() {
		if eventErr := a.ResetEvents.Record(p.ID(), result.Items, now); eventErr != nil {
			a.Logger.Error("reset event recording failed", "provider", p.ID(), "error", eventErr)
		}
	}
	timing := a.Timings[p.ID()]
	if timing.RefreshMs <= 0 {
		timing.RefreshMs = a.Cfg.Quota.RefreshMs
	}
	if timing.StaleMs <= 0 {
		timing.StaleMs = max(timing.RefreshMs*3, int64((15*time.Minute)/time.Millisecond))
	}
	_ = cache.ApplyFetch(a.Store, p, result, err, now, timing.RefreshMs, timing.StaleMs)
	if err != nil {
		a.Logger.Warn("provider refresh failed", "provider", p.ID(), "error", err)
	} else {
		if a.History != nil {
			a.History.Record(p.ID(), result.Items, now)
		}
		a.Logger.Debug("provider refreshed", "provider", p.ID(), "items", len(result.Items))
	}
	if err := a.Store.Save(); err != nil {
		a.Logger.Warn("state save failed", "error", err)
	}
	if a.History != nil {
		if err := a.History.Save(); err != nil {
			a.Logger.Warn("usage history save failed", "error", err)
		}
	}
}

// RunRefreshLoop refreshes due providers until ctx ends, then waits for the
// refreshes it started so none writes state after it returns.
func (a *App) RunRefreshLoop(ctx context.Context) {
	a.RefreshDue(ctx, time.Now())
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			a.refreshes.Wait()
			return
		case now := <-ticker.C:
			a.RefreshDue(ctx, now)
		}
	}
}

func (a *App) enter(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.inFlight[id] {
		return false
	}
	a.inFlight[id] = true
	return true
}
func (a *App) leave(id string) { a.mu.Lock(); defer a.mu.Unlock(); delete(a.inFlight, id) }
