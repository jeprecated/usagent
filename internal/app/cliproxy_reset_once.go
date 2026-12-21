package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jeprecated/usagent/internal/atomicfile"
	"github.com/jeprecated/usagent/internal/model"
	"github.com/jeprecated/usagent/internal/providers/cliproxy"
)

type proxyReset struct {
	Target cliproxy.ResetTarget `json:"target"`
	State  model.ResetOnceState `json:"state"`
}

// Keyed by the exact auth_index, never a normalized quota ID or display name.
// The file is separate from cached quota so a local refresh cannot revive a claim.
type proxyResets map[string]*proxyReset

func (a *App) proxyResetPath() string {
	if a.Cfg.Server.StatePath == "" {
		return ""
	}
	return a.Cfg.Server.StatePath + ".cliproxy-reset-once.json"
}

func (a *App) readProxyResets() (proxyResets, error) {
	states := proxyResets{}
	if a.proxyResetPath() == "" {
		return states, nil
	}
	data, err := os.ReadFile(a.proxyResetPath())
	if errors.Is(err, os.ErrNotExist) {
		return states, nil
	}
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(data, &states) != nil || states == nil {
		return nil, errors.New("invalid CLIProxy reset-once file")
	}
	for index, r := range states {
		if r == nil || index == "" || r.Target.AuthIndex != index ||
			(r.Target.Kind != "codex" && r.Target.Kind != "claude") ||
			r.Target.AccountID == "" || r.Target.AccountID != r.State.AccountID ||
			validateResetOnce(r.State) != nil {
			return nil, errors.New("invalid CLIProxy reset-once state")
		}
	}
	return states, nil
}

func (a *App) saveProxyResets(states proxyResets) error {
	if a.proxyResetPath() == "" {
		return errors.New("reset-once requires a durable server.statePath")
	}
	return atomicfile.WriteJSON(a.proxyResetPath(), states)
}

func (states proxyResets) find(selector string) (*proxyReset, error) {
	var found *proxyReset
	for _, r := range states {
		if r.Target.Matches(selector) {
			if found != nil {
				return nil, errors.New("ambiguous CLIProxy account, specify its auth_index")
			}
			found = r
		}
	}
	return found, nil
}

func (a *App) cliProxyResetSummaries() []model.CLIProxyResetSummary {
	states, err := a.readProxyResets()
	if err != nil {
		return []model.CLIProxyResetSummary{{Status: "blocked", Message: "Cannot read CLIProxy reset-once state."}}
	}
	var out []model.CLIProxyResetSummary
	for _, r := range states {
		out = append(out, model.CLIProxyResetSummary{Label: r.Target.Label(), Status: r.State.Status, Message: r.State.Message})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

// CLIProxyResetOnce keeps status and cancellation available even if the proxy
// is offline or the chosen credential has been removed.
func (a *App) CLIProxyResetOnce(ctx context.Context, action, selector, binding string, acknowledge bool) (model.ResetOnceState, error) {
	var empty model.ResetOnceState
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return empty, errors.New("CLIProxy reset-once requires --account")
	}
	if action != "status" {
		if !a.resetOnceDaemon.Load() {
			return empty, errors.New("reset-once requires the running daemon")
		}
		unlock, err := lockResetFile(&a.cliProxyResetMu, a.proxyResetPath())
		if err != nil {
			return empty, err
		}
		defer unlock()
	}
	states, err := a.readProxyResets()
	if err != nil {
		return empty, err
	}
	r, err := states.find(selector)
	if err != nil {
		return empty, err
	}
	switch action {
	case "status", "cancel":
		if r == nil {
			return model.ResetOnceState{Version: 1, Status: "off"}, nil
		}
		if action == "status" {
			return r.State, nil
		}
		if r.State.Status == "unknown" && !acknowledge {
			return r.State, errors.New("redemption outcome unknown, verify the account before cancel --acknowledge-unknown")
		}
		r.State.Status = "cancelled"
		r.State.UpdatedAt = time.Now().UnixMilli()
		r.State.Message = "Reset-once cancelled."
		return r.State, a.saveProxyResets(states)
	case "arm":
		for _, provider := range a.Providers {
			if p, ok := provider.(*cliproxy.Provider); ok {
				return a.armProxyReset(ctx, p, states, selector, binding, r)
			}
		}
		return empty, errors.New("CLIProxy provider is not enabled")
	default:
		return empty, errors.New("invalid CLIProxy reset-once action")
	}
}

func (a *App) armProxyReset(ctx context.Context, p *cliproxy.Provider, states proxyResets, selector, binding string, prior *proxyReset) (model.ResetOnceState, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	b, err := p.BindResetAccount(ctx, selector, nil)
	if err != nil {
		return model.ResetOnceState{}, err
	}
	if binding != "" && (b.Target.AuthIndex != selector || b.Binding() != binding) {
		return model.ResetOnceState{}, errors.New("CLIProxy account changed while selecting, reopen the picker")
	}
	t := b.Target
	r := states[t.AuthIndex]
	if prior != nil && prior != r {
		return prior.State, errors.New("CLIProxy account name changed, use the credential auth_index")
	}
	for _, other := range states {
		if other.State.Status != "armed" && other.State.Status != "unknown" {
			continue
		}
		sameAccount := other.Target.AccountID == t.AccountID && other.Target.Kind == t.Kind
		if other != r && !sameAccount {
			continue
		}
		if other.State.Status == "unknown" {
			return other.State, errors.New("redemption outcome unknown, reconcile before arming again")
		}
		if other != r || !sameAccount {
			return other.State, errors.New("CLIProxy binding changed or already armed under another credential, cancel the original authorization first")
		}
	}
	if r == nil || r.State.Status != "armed" {
		now := time.Now().UnixMilli()
		r = &proxyReset{Target: t, State: model.ResetOnceState{
			Version: 1, AccountID: t.AccountID, Status: "armed", ArmedAt: now, UpdatedAt: now,
			Message: "Use one reset at weekly exhaustion.",
		}}
		states[t.AuthIndex] = r
	} else {
		r.Target.Name = t.Name
	}
	if err := a.saveProxyResets(states); err != nil {
		return model.ResetOnceState{}, err
	}
	err = a.checkProxyReset(ctx, p, b, states, r)
	return r.State, err
}

func (a *App) refreshCLIProxyResets(ctx context.Context, p *cliproxy.Provider, items []model.QuotaItem) {
	states, err := a.readProxyResets()
	if err != nil {
		a.Logger.Error("CLIProxy reset-once blocked", "error", err)
		return
	}
	for _, r := range states {
		if r.State.Status != "armed" || !r.Target.NeedsCheck(items) {
			continue
		}
		if err := a.refreshProxyReset(ctx, p, r.Target.AuthIndex); err != nil {
			a.Logger.Warn("CLIProxy reset-once check stopped", "error", err)
		}
	}
}

func (a *App) refreshProxyReset(ctx context.Context, p *cliproxy.Provider, index string) error {
	unlock, err := lockResetFile(&a.cliProxyResetMu, a.proxyResetPath())
	if err != nil {
		return err
	}
	defer unlock()
	states, err := a.readProxyResets()
	if err != nil {
		return err
	}
	r := states[index]
	if r == nil || r.State.Status != "armed" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	b, err := p.BindResetAccount(ctx, "", &r.Target)
	if err != nil {
		return a.proxyCheckError(states, r, err)
	}
	return a.checkProxyReset(ctx, p, b, states, r)
}

func (a *App) proxyCheckError(states proxyResets, r *proxyReset, err error) error {
	if !errors.Is(err, cliproxy.ErrResetAccountChanged) {
		return err
	}
	r.State.Status = "failed"
	r.State.UpdatedAt = time.Now().UnixMilli()
	r.State.Message = "CLIProxy account changed. Reset-once disarmed."
	return errors.Join(err, a.saveProxyResets(states))
}

// The cross-process lock covers both live checks, durable claim and single POST.
func (a *App) checkProxyReset(ctx context.Context, p *cliproxy.Provider, b *cliproxy.ResetAccount, states proxyResets, r *proxyReset) error {
	exhausted, grants, err := b.Check(ctx)
	if err != nil || !exhausted {
		return err
	}
	var id, expires string
	if b.Target.Kind == "claude" {
		credit, ok := earliestClaudeResetCredit(grants, time.Now())
		if ok {
			id, expires = credit.ID, credit.ExpiresAt
		}
	} else {
		credits, err := b.CodexCredits(ctx)
		if err != nil {
			return err
		}
		credit, ok := earliestResetCredit(credits, time.Now())
		if ok {
			id, expires = credit.ID, credit.ExpiresAt
		}
	}
	s := &r.State
	if id != "" {
		exhausted, grants, err = b.Check(ctx)
		if err != nil || !exhausted {
			return err
		}
		if b.Target.Kind == "claude" {
			// Usage includes the latest grant eligibility as well as the limit.
			credit, ok := earliestClaudeResetCredit(grants, time.Now())
			if !ok || credit.ID != id {
				return errors.New("Claude grant eligibility changed during the check, account remains armed")
			}
		}
		b, err = p.BindResetAccount(ctx, "", &r.Target)
		if err != nil {
			return a.proxyCheckError(states, r, err)
		}
	}
	expiry, _ := time.Parse(time.RFC3339Nano, expires)
	if id == "" || !expiry.After(time.Now()) {
		s.Status = "failed"
		s.Message = "No eligible unexpired weekly reset. Reset-once disarmed."
		s.UpdatedAt = time.Now().UnixMilli()
		return a.saveProxyResets(states)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	s.CreditID, s.RedeemRequestID = id, hex.EncodeToString(nonce[:])
	s.Status = "unknown"
	s.Message = "Redemption unconfirmed. Verify the account before acknowledging cancellation."
	s.UpdatedAt = time.Now().UnixMilli()
	if err := a.saveProxyResets(states); err != nil {
		return fmt.Errorf("claim not durable, no credit sent: %w", err)
	}
	if err := b.Consume(ctx, id, s.RedeemRequestID); err != nil {
		return fmt.Errorf("redemption outcome unknown, do not retry: %w", err)
	}
	a.Store.RequestRefresh(cliproxy.ProviderID)
	s.Status = "consumed"
	s.Message = "One reset consumed. Reset-once disarmed."
	s.UpdatedAt = time.Now().UnixMilli()
	return a.saveProxyResets(states)
}
