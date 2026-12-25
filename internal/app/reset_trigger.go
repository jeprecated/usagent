package app

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jeprecated/usagent/internal/model"
	"github.com/jeprecated/usagent/internal/providers"
	"github.com/jeprecated/usagent/internal/providers/claude"
)

func armResetOnce(s model.ResetOnceState, account string, now time.Time, leadMs int64) (model.ResetOnceState, error) {
	if leadMs < 0 || leadMs > model.MaxExpiryLeadMs {
		return s, errors.New("invalid expiry lead")
	}
	if s.Status == "armed" {
		if s.ExpiryLeadMs != leadMs {
			return s, errors.New("already armed with a different trigger or lead, cancel before changing it")
		}
		return s, nil
	}
	s = model.ResetOnceState{Version: 1, Status: "armed", AccountID: account, ArmedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()}
	s.ExpiryLeadMs = leadMs
	s.Message = "Use one reset at zero remaining weekly quota."
	if leadMs > 0 {
		s.Message = expiryMessage(leadMs) + " Waiting for a live credit check."
	}
	return s, nil
}

// armClaudeReset always covers expiry. A Claude reset refills the week without
// moving its refill date, so using one is never worse than letting it expire.
// Arming without a lead keeps an earlier one and upgrades a zero-only arm.
func armClaudeReset(s model.ResetOnceState, account string, now time.Time, leadMs int64) (model.ResetOnceState, error) {
	if s.Status == "armed" && s.ExpiryLeadMs == 0 {
		s.Status = "off"
	}
	if leadMs == 0 {
		leadMs = model.DefaultExpiryLeadMs
		if s.Status == "armed" {
			leadMs = s.ExpiryLeadMs
		}
	}
	return armResetOnce(s, account, now, leadMs)
}

func expiryMessage(leadMs int64) string {
	lead := time.Duration(leadMs) * time.Millisecond
	label := lead.String()
	if lead%time.Minute == 0 {
		label = fmt.Sprintf("%d min", lead/time.Minute)
	}
	return fmt.Sprintf("Use one reset at zero remaining weekly quota or %s before credit expiry, whichever comes first.", label)
}

type resetCredit struct {
	id      string
	expires time.Time
}

func (c *resetCredit) consider(id, expiry string, now time.Time) {
	expires, err := time.Parse(time.RFC3339Nano, expiry)
	if err != nil || !expires.After(now) || strings.TrimSpace(id) == "" {
		return
	}
	if c.id == "" || expires.Before(c.expires) || (expires.Equal(c.expires) && id < c.id) {
		c.id, c.expires = id, expires
	}
}

// Filter for the current quota before sorting. An earlier limit-only grant
// must neither authorize early spending nor hide a later usable grant.
func earliestClaudeResetCredit(credits model.ClaudeResetCreditsResponse, weekly providers.WeeklyQuota, now time.Time) resetCredit {
	var selected resetCredit
	if credits.AvailableCount <= 0 {
		return selected
	}
	for _, c := range credits.Credits {
		if c.Status != "available" || c.Kind != claude.ResetKindWeekly || (len(c.Clears) > 0 && !slices.Contains(c.Clears, "seven_day")) {
			continue
		}
		if weekly != providers.WeeklyExhausted && c.UseRequiresLimit {
			continue
		}
		selected.consider(c.ID, c.ExpiresAt, now)
	}
	return selected
}

func earliestResetCredit(credits model.ChatGPTResetCreditsResponse, weekly providers.WeeklyQuota, now time.Time) resetCredit {
	var selected resetCredit
	if credits.AvailableCount <= 0 {
		return selected
	}
	for _, c := range credits.Credits {
		if c.Status != "available" || (c.UsableNow != nil && !*c.UsableNow) || (c.UseRequiresLimit && weekly != providers.WeeklyExhausted) {
			continue
		}
		selected.consider(c.ID, c.ExpiresAt, now)
	}
	return selected
}

type resetCheck struct {
	weekly providers.WeeklyQuota
	credit resetCredit
}

func (c resetCheck) trigger(leadMs int64, now time.Time) string {
	if c.credit.id == "" || !c.credit.expires.After(now) {
		return ""
	}
	if c.weekly == providers.WeeklyExhausted {
		return "weekly-zero"
	}
	if c.weekly == providers.WeeklyRemaining && leadMs > 0 && c.credit.expires.Sub(now) <= time.Duration(leadMs)*time.Millisecond {
		return "credit-expiry"
	}
	return ""
}

// Run under the provider's reset lock. Persisted times only describe the
// last observation. Both live checks must independently authorize the same
// credit, and the caller must still rebind the account before claiming it.
func (a *App) checkResetTrigger(s *model.ResetOnceState, probe func() (resetCheck, error), save func(model.ResetOnceState) error) (resetCredit, error) {
	first, err := probe()
	if err != nil || first.weekly == providers.WeeklyUnknown {
		return resetCredit{}, err
	}
	current := first
	trigger := first.trigger(s.ExpiryLeadMs, a.resetNow())
	if trigger != "" {
		current, err = probe()
		if err != nil || current.weekly == providers.WeeklyUnknown {
			return resetCredit{}, err
		}
		trigger = current.trigger(s.ExpiryLeadMs, a.resetNow())
		if first.credit.id != current.credit.id || !first.credit.expires.Equal(current.credit.expires) {
			trigger = ""
		}
	}

	prior := *s
	if s.ExpiryLeadMs > 0 {
		s.CreditExpiresAt, s.ExpiryTriggerAt = 0, 0
		s.Message = expiryMessage(s.ExpiryLeadMs)
		if current.credit.id != "" {
			s.CreditExpiresAt = current.credit.expires.UnixMilli()
			if current.weekly == providers.WeeklyRemaining {
				s.ExpiryTriggerAt = s.CreditExpiresAt - s.ExpiryLeadMs
			}
		} else {
			s.Message += " No eligible early reset with a known expiry."
		}
	}
	if trigger != "" {
		s.TriggeredBy = trigger
		s.CreditExpiresAt = current.credit.expires.UnixMilli()
		return current.credit, nil
	}
	if current.weekly == providers.WeeklyExhausted && current.credit.id == "" {
		s.Status = "failed"
		s.Message = "No eligible unexpired weekly reset. Reset-once disarmed."
	}
	if *s != prior {
		s.UpdatedAt = a.resetNow().UnixMilli()
		return resetCredit{}, save(*s)
	}
	return resetCredit{}, nil
}
