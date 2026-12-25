package app

import (
	"cmp"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jeprecated/usagent/internal/model"
	"github.com/jeprecated/usagent/internal/providers"
	"github.com/jeprecated/usagent/internal/providers/claude"
)

// armResetOnce leaves an existing arm alone, except that an explicit lead adds
// expiry to one that only covers zero remaining.
func armResetOnce(s model.ResetOnceState, account string, now time.Time, leadMs int64) (model.ResetOnceState, error) {
	if leadMs < 0 || leadMs > model.MaxExpiryLeadMs {
		return s, errors.New("invalid expiry lead")
	}
	if s.Status == "armed" && (leadMs == 0 || s.ExpiryLeadMs > 0) {
		if leadMs > 0 && s.ExpiryLeadMs != leadMs {
			return s, errors.New("already armed with a different lead, cancel before changing it")
		}
		return s, nil
	}
	s = model.ResetOnceState{Version: 1, Status: "armed", AccountID: account, ArmedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli()}
	s.ExpiryLeadMs = leadMs
	return s, nil
}

// armClaudeReset covers expiry without being asked. A Claude reset refills the
// quota without moving its refill date, so using one is never worse than
// letting it expire.
func armClaudeReset(s model.ResetOnceState, account string, now time.Time, leadMs int64) (model.ResetOnceState, error) {
	if leadMs == 0 && (s.Status != "armed" || s.ExpiryLeadMs == 0) {
		leadMs = model.DefaultExpiryLeadMs
	}
	return armResetOnce(s, account, now, leadMs)
}

// A resetCredit without an id is not usable yet, because the provider allows it
// only at zero remaining. Its expiry is kept for status.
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
func earliestClaudeResetCredit(credits model.ClaudeResetCreditsResponse, limit string, weekly providers.WeeklyQuota, now time.Time) resetCredit {
	var selected, atZero resetCredit
	if credits.AvailableCount <= 0 {
		return selected
	}
	kind := cmp.Or(limit, claude.ResetKindWeekly)
	for _, c := range credits.Credits {
		if c.Status != "available" || c.Kind != kind || (limit == "" && len(c.Clears) > 0 && !slices.Contains(c.Clears, "seven_day")) {
			continue
		}
		if weekly != providers.WeeklyExhausted && c.UseRequiresLimit {
			atZero.consider(c.ID, c.ExpiresAt, now)
			continue
		}
		selected.consider(c.ID, c.ExpiresAt, now)
	}
	if selected.id == "" {
		selected.expires = atZero.expires
	}
	return selected
}

func earliestResetCredit(credits model.ChatGPTResetCreditsResponse, weekly providers.WeeklyQuota, now time.Time) resetCredit {
	var selected, atZero resetCredit
	if credits.AvailableCount <= 0 {
		return selected
	}
	for _, c := range credits.Credits {
		if c.Status != "available" || (c.UsableNow != nil && !*c.UsableNow) {
			continue
		}
		if weekly != providers.WeeklyExhausted && c.UseRequiresLimit {
			atZero.consider(c.ID, c.ExpiresAt, now)
			continue
		}
		selected.consider(c.ID, c.ExpiresAt, now)
	}
	if selected.id == "" {
		selected.expires = atZero.expires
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
	s.CreditExpiresAt, s.ExpiryTriggerAt, s.NoCredit = 0, 0, false
	if !current.credit.expires.IsZero() {
		s.CreditExpiresAt = current.credit.expires.UnixMilli()
		if current.credit.id != "" && s.ExpiryLeadMs > 0 {
			s.ExpiryTriggerAt = s.CreditExpiresAt - s.ExpiryLeadMs
		}
	} else if s.ExpiryLeadMs > 0 || current.weekly == providers.WeeklyExhausted {
		// Stay armed for the next credit. Other checks do not list credits.
		s.NoCredit = true
	}
	if trigger != "" {
		s.TriggeredBy = trigger
		return current.credit, nil
	}
	if *s != prior {
		s.UpdatedAt = a.resetNow().UnixMilli()
		return resetCredit{}, save(*s)
	}
	return resetCredit{}, nil
}
