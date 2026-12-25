package model

import (
	"fmt"
	"time"
)

// Explain says when an armed reset will be used, or what became of it. Every
// surface shows this text, so they cannot disagree.
func (s ResetOnceState) Explain(now time.Time) string {
	quota := "weekly quota"
	if s.Limit == LimitFable {
		quota = "Fable quota"
	}
	at := func(ms int64) string { return time.UnixMilli(ms).Format("Mon Jan 2 15:04 MST") }
	switch s.Status {
	case "armed":
	case "off":
		return "Not armed, so no reset will be used automatically."
	case "consumed":
		why := map[string]string{"weekly-zero": " because " + quota + " hit 0%", "credit-expiry": " because it was about to expire"}[s.TriggeredBy]
		return "One reset was used " + at(s.UpdatedAt) + why + ". Arm again to use the next one."
	default:
		return s.Message
	}

	atZero := "when " + quota + " hits 0%"
	known := s.CreditExpiresAt > now.UnixMilli()
	reset := "One reset will be used "
	if !known && (s.NoCredit || s.CreditExpiresAt > 0) {
		reset = "No usable reset yet. The next one will be used "
	}
	switch {
	case !known && s.ExpiryLeadMs > 0:
		return reset + atZero + " or " + leadText(s.ExpiryLeadMs) + " before it expires, whichever comes first."
	case !known:
		return reset + "only " + atZero + ". Otherwise it can expire unused."
	case s.ExpiryLeadMs == 0:
		return reset + "only " + atZero + ". Otherwise it expires unused " + at(s.CreditExpiresAt) + "."
	case s.ExpiryTriggerAt == 0:
		return "The provider allows this reset only " + atZero + ". Otherwise it expires unused " + at(s.CreditExpiresAt) + "."
	case now.UnixMilli() >= s.ExpiryTriggerAt:
		return reset + "at the next check, because it expires " + at(s.CreditExpiresAt) + "."
	default:
		return reset + atZero + " or soon after " + at(s.ExpiryTriggerAt) + ", whichever comes first. It expires " + at(s.CreditExpiresAt) + "."
	}
}

func leadText(ms int64) string {
	lead := time.Duration(ms) * time.Millisecond
	if lead%time.Minute == 0 {
		return fmt.Sprintf("%d min", lead/time.Minute)
	}
	return lead.String()
}
