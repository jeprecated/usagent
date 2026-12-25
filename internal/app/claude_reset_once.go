package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jeprecated/usagent/internal/model"
	"github.com/jeprecated/usagent/internal/providers/claude"
)

func (a *App) claudeResetOncePath() string {
	if a.Cfg.Server.StatePath == "" {
		return ""
	}
	return a.Cfg.Server.StatePath + ".claude-reset-once.json"
}

func (a *App) lockClaudeResetOnce() (func(), error) {
	if !a.claudeResetMu.TryLock() {
		return nil, ErrResetOnceBusy
	}
	path := a.claudeResetOncePath()
	if path == "" {
		return a.claudeResetMu.Unlock, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		a.claudeResetMu.Unlock()
		return nil, err
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		a.claudeResetMu.Unlock()
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		a.claudeResetMu.Unlock()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrResetOnceBusy
		}
		return nil, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close(); a.claudeResetMu.Unlock() }, nil
}

func (a *App) readClaudeResetOnce() (model.ClaudeResetOnce, error) {
	off := model.ClaudeResetOnce{Version: 1, Status: "off"}
	path := a.claudeResetOncePath()
	if path == "" {
		return off, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return off, nil
	}
	if err != nil {
		return off, err
	}
	var s model.ClaudeResetOnce
	if err := json.Unmarshal(b, &s); err != nil {
		return off, err
	}
	if err := validateResetOnce(s); err != nil {
		return off, err
	}
	return s, nil
}

func (a *App) saveClaudeResetOnce(s model.ClaudeResetOnce) error {
	path := a.claudeResetOncePath()
	if path == "" {
		return errors.New("reset-once requires a durable server.statePath")
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".claude-reset-once-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, err = tmp.Write(b); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (a *App) ClaudeResetOnceStatus() model.ClaudeResetOnce {
	s, err := a.readClaudeResetOnce()
	if err != nil {
		return model.ClaudeResetOnce{Version: 1, Status: "blocked", Message: "Cannot read valid reset-once state; no automatic redemption: " + err.Error()}
	}
	return s
}

func (a *App) ArmClaudeResetOnce(now time.Time, leadMs int64) (model.ClaudeResetOnce, error) {
	if !a.resetOnceDaemon.Load() {
		return model.ClaudeResetOnce{}, errors.New("reset-once requires the running daemon")
	}
	unlock, err := a.lockClaudeResetOnce()
	if err != nil {
		return model.ClaudeResetOnce{}, err
	}
	defer unlock()
	s, err := a.readClaudeResetOnce()
	if err != nil {
		return s, err
	}
	if s.Status == "unknown" {
		return s, errors.New("redemption outcome unknown; reconcile credit usage before acknowledging cancellation")
	}
	p := a.claudeProvider()
	if p == nil {
		return s, errors.New("claude-code provider is not enabled")
	}
	expected := ""
	if s.Status == "armed" {
		expected = s.AccountID
	}
	_, account, err := p.BindAccount(expected)
	if err != nil {
		return s, err
	}
	armed, err := armClaudeReset(s, account, now, leadMs)
	if err != nil || armed == s {
		return s, err
	}
	return armed, a.saveClaudeResetOnce(armed)
}

func (a *App) CancelClaudeResetOnce(acknowledgeUnknown bool, now time.Time) (model.ClaudeResetOnce, error) {
	unlock, err := a.lockClaudeResetOnce()
	if err != nil {
		return model.ClaudeResetOnce{}, err
	}
	defer unlock()
	s, err := a.readClaudeResetOnce()
	if err != nil {
		return s, err
	}
	if s.Status == "unknown" && !acknowledgeUnknown {
		return s, errors.New("redemption outcome unknown; verify the account, then cancel with --acknowledge-unknown")
	}
	s.Status = "cancelled"
	s.UpdatedAt = now.UnixMilli()
	s.Message = "Reset-once cancelled; no automatic redemption."
	return s, a.saveClaudeResetOnce(s)
}

func (a *App) claudeResetOnceFailed(s model.ClaudeResetOnce, message string, now time.Time) {
	s.Status = "failed"
	s.Message = message
	s.UpdatedAt = now.UnixMilli()
	if err := a.saveClaudeResetOnce(s); err != nil {
		a.Logger.Error("claude reset-once disarm could not be persisted; no credit sent", "error", err)
	}
}

func (a *App) refreshClaudeResetOnce(ctx context.Context, p *claude.Provider, now time.Time) {
	unlock, err := a.lockClaudeResetOnce()
	if err != nil {
		a.Logger.Warn("claude reset-once refresh skipped", "error", err)
		return
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	s, err := a.readClaudeResetOnce()
	if err != nil {
		a.Logger.Error("claude reset-once blocked by invalid state", "error", err)
		result, fetchErr := p.Fetch(ctx, now)
		a.recordRefresh(p, result, fetchErr, now)
		return
	}
	// A missing credit after its deadline can simply mean it expired. Before
	// that, weekly recovery from zero confirms the spend.
	if s.Status == "unknown" && (s.ExpiryLeadMs == 0 || s.TriggeredBy == "weekly-zero" && now.UnixMilli() < s.CreditExpiresAt) {
		a.reconcileUnknownClaudeResetOnce(ctx, p, s, now)
		return
	}
	if s.Status != "armed" {
		result, fetchErr := p.Fetch(ctx, now)
		a.recordRefresh(p, result, fetchErr, now)
		return
	}
	bound, _, err := p.BindAccount(s.AccountID)
	if err != nil {
		a.claudeResetOnceFailed(s, err.Error(), now)
		return
	}
	credit, err := a.checkResetTrigger(&s, func() (resetCheck, error) {
		at := a.resetNow()
		result, weekly, credits, err := bound.FetchResetUsage(ctx, at)
		// A rejected reset surface can still return valid quota windows.
		if len(result.Items) > 0 {
			a.recordRefresh(p, result, nil, at)
		} else {
			a.recordRefresh(p, result, err, at)
		}
		return resetCheck{weekly, earliestClaudeResetCredit(credits, weekly, a.resetNow())}, err
	}, a.saveClaudeResetOnce)
	if err != nil {
		a.Logger.Warn("Claude reset-once check stopped", "error", err)
		return
	}
	if credit.id == "" {
		return
	}
	if _, _, err = p.BindAccount(s.AccountID); err != nil {
		a.claudeResetOnceFailed(s, err.Error(), now)
		return
	}
	if ctx.Err() != nil {
		return
	}
	if _, err := a.redeemClaudeResetCredit(ctx, bound, s, credit.id, "", a.resetNow()); err != nil {
		a.Logger.Error("claude reset-once redemption stopped; will not retry an unknown outcome", "error", err)
		return
	}
	result, err := bound.Fetch(ctx, a.resetNow())
	a.recordRefresh(p, result, err, a.resetNow())
}

func (a *App) reconcileUnknownClaudeResetOnce(ctx context.Context, p *claude.Provider, s model.ClaudeResetOnce, now time.Time) {
	bound, _, err := p.BindAccount(s.AccountID)
	if err != nil {
		result, fetchErr := p.Fetch(ctx, now)
		a.recordRefresh(p, result, fetchErr, now)
		return
	}
	result, exhausted, err := bound.FetchForReset(ctx, now)
	a.recordRefresh(p, result, err, now)
	if err != nil {
		return
	}
	credits, err := bound.ListResetCredits(ctx, a.resetNow())
	if err != nil {
		a.Logger.Warn("claude reset-once reconcile could not list credits; leaving unknown", "error", err)
		return
	}
	if claimedClaudeCreditStillAvailable(credits, s.CreditID) || exhausted {
		return
	}
	s.Status = "consumed"
	s.UpdatedAt = a.resetNow().UnixMilli()
	s.Message = "One reset consumed; confirmed by missing claimed credit and weekly recovery. Reset-once is disarmed."
	if err := a.saveClaudeResetOnce(s); err != nil {
		a.Logger.Error("claude reset-once reconcile not durable; leaving unknown", "error", err)
		return
	}
}

func claimedClaudeCreditStillAvailable(credits model.ClaudeResetCreditsResponse, creditID string) bool {
	for _, c := range credits.Credits {
		if c.ID == creditID && c.Status == "available" {
			return true
		}
	}
	return false
}

func (a *App) redeemClaudeResetCredit(ctx context.Context, p *claude.Provider, s model.ClaudeResetOnce, creditID, requestID string, now time.Time) (model.ClaudeResetConsumeResponse, error) {
	if err := a.claimReset(&s, creditID, requestID, now, a.saveClaudeResetOnce); err != nil {
		return model.ClaudeResetConsumeResponse{}, err
	}
	res, err := p.ConsumeResetCredit(ctx, creditID, s.RedeemRequestID, now)
	if err != nil {
		return res, fmt.Errorf("redemption outcome unknown; do not retry: %w", err)
	}
	s.Status, s.Message = "consumed", "One reset consumed; reset-once is disarmed."
	s.UpdatedAt = a.resetNow().UnixMilli()
	if err := a.saveClaudeResetOnce(s); err != nil {
		return res, fmt.Errorf("credit consumed but completion not durable; do not retry: %w", err)
	}
	return res, nil
}

func (a *App) consumeManualClaudeResetCredit(ctx context.Context, p *claude.Provider, creditID, requestID string, now time.Time) (model.ClaudeResetConsumeResponse, error) {
	if strings.TrimSpace(creditID) == "" {
		return model.ClaudeResetConsumeResponse{}, errors.New("creditId is required")
	}
	unlock, err := a.lockClaudeResetOnce()
	if err != nil {
		return model.ClaudeResetConsumeResponse{}, err
	}
	defer unlock()
	s, err := a.readClaudeResetOnce()
	if err != nil {
		return model.ClaudeResetConsumeResponse{}, err
	}
	if s.Status == "unknown" {
		return model.ClaudeResetConsumeResponse{}, errors.New("redemption outcome unknown; reconcile before another manual consume")
	}
	expected := ""
	if s.Status == "armed" {
		expected = s.AccountID
	}
	bound, account, err := p.BindAccount(expected)
	if err != nil {
		return model.ClaudeResetConsumeResponse{}, err
	}
	s.AccountID = account
	s.ResetTiming = model.ResetTiming{}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := a.redeemClaudeResetCredit(ctx, bound, s, strings.TrimSpace(creditID), requestID, now)
	if err != nil {
		return res, err
	}
	result, fetchErr := bound.Fetch(ctx, a.resetNow())
	a.recordRefresh(p, result, fetchErr, a.resetNow())
	return res, nil
}
