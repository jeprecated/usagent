package app

import (
	"context"
	"sort"
	"time"

	"github.com/jeprecated/usagent/internal/model"
	"github.com/jeprecated/usagent/internal/providers/cliproxy"
)

// ResetChoices uses the daemon's enabled providers, which may differ from
// the CLI's config or the providers visible in the usage table.
func (a *App) ResetChoices(ctx context.Context) ([]model.ResetChoice, error) {
	choices := []model.ResetChoice{}
	if a.chatGPTProvider() != nil {
		choices = append(choices, a.withResetState(model.ResetChoice{Provider: "chatgpt", Label: "ChatGPT (direct)"}, a.ChatGPTResetOnceStatus()))
	}
	if a.claudeProvider() != nil {
		choices = append(choices, a.withResetState(model.ResetChoice{Provider: "claude-code", Label: "Claude (direct)", ArmLeadMs: model.DefaultExpiryLeadMs}, a.ClaudeResetOnceStatus()))
	}
	snap := a.Store.Snapshot(time.Now(), []model.Provider{{ID: "chatgpt"}, {ID: "claude-code"}, {ID: cliproxy.ProviderID}})
	for i := range choices {
		c := &choices[i]
		for _, item := range snap.Providers[c.Provider].Items {
			if item.State != "fresh" {
				continue
			}
			switch item.ID {
			case "chatgpt-primary", "chatgpt-secondary", "claude-code-oauth-weekly-all":
				if item.Window.ID == "weekly" {
					c.WeeklyRemaining = &item.Remaining
				}
			case "chatgpt-rate-limit-reset-credits", "claude-code-rate-limit-reset-credits":
				n := int(item.Remaining)
				c.Resets, c.ResetExpiresAt = &n, item.ExpiresAt
			}
		}
	}
	states, err := a.readProxyResets()
	if err != nil {
		return nil, err
	}
	for _, provider := range a.Providers {
		p, ok := provider.(*cliproxy.Provider)
		if !ok {
			continue
		}
		rows, err := p.ResetChoices(ctx, snap.Providers[cliproxy.ProviderID].Items)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			r := states[row.Account]
			if r == nil {
				if row.Limit != "" && (row.Resets == nil || *row.Resets == 0) {
					continue // Fable resets only get a row when there is one to arm.
				}
				r = &proxyReset{State: model.ResetOnceState{Status: "off"}}
			}
			delete(states, row.Account)
			choices = append(choices, a.withResetState(row, r.State))
		}
	}
	// Removed credentials can still have an outstanding authorization.
	for _, r := range states {
		choices = append(choices, a.withResetState(model.ResetChoice{Provider: cliproxy.ProviderID, Account: r.Target.Key(), Label: r.Target.Label() + " (removed)", SavedOnly: true}, r.State))
	}
	sort.Slice(choices, func(i, j int) bool { return choices[i].Label < choices[j].Label })
	return choices, nil
}

func (a *App) withResetState(c model.ResetChoice, s model.ResetOnceState) model.ResetChoice {
	c.Status, c.Message = s.Status, s.Explain(a.resetNow())
	c.ZeroOnly = s.Status == "armed" && s.ExpiryLeadMs == 0
	return c
}
