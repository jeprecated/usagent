package model

import (
	"testing"
	"time"
)

func TestExplainSaysWhenAResetIsUsed(t *testing.T) {
	old := time.Local
	time.Local = time.FixedZone("CET", 3600)
	defer func() { time.Local = old }()
	expires := time.Date(2026, 12, 25, 8, 59, 0, 0, time.Local)
	const lead = DefaultExpiryLeadMs
	dated := ResetTiming{ExpiryLeadMs: lead, CreditExpiresAt: expires.UnixMilli(), ExpiryTriggerAt: expires.UnixMilli() - lead}
	fable := dated
	fable.Limit = LimitFable
	for _, tc := range []struct {
		status string
		timing ResetTiming
		before time.Duration // time left until expiry
		want   string
	}{
		{"armed", dated, time.Hour, "One reset will be used when weekly quota hits 0% or soon after Fri Dec 25 08:39 CET, whichever comes first. It expires Fri Dec 25 08:59 CET."},
		{"armed", fable, time.Hour, "One reset will be used when Fable quota hits 0% or soon after Fri Dec 25 08:39 CET, whichever comes first. It expires Fri Dec 25 08:59 CET."},
		{"armed", dated, 20 * time.Minute, "One reset will be used at the next check, because it expires Fri Dec 25 08:59 CET."},
		{"armed", dated, 0, "No usable reset yet. The next one will be used when weekly quota hits 0% or 20 min before it expires, whichever comes first."},
		{"armed", ResetTiming{ExpiryLeadMs: lead, NoCredit: true}, time.Hour, "No usable reset yet. The next one will be used when weekly quota hits 0% or 20 min before it expires, whichever comes first."},
		{"armed", ResetTiming{ExpiryLeadMs: lead}, time.Hour, "One reset will be used when weekly quota hits 0% or 20 min before it expires, whichever comes first."},
		{"armed", ResetTiming{ExpiryLeadMs: lead, CreditExpiresAt: expires.UnixMilli()}, time.Hour, "The provider allows this reset only when weekly quota hits 0%. Otherwise it expires unused Fri Dec 25 08:59 CET."},
		{"armed", ResetTiming{}, time.Hour, "One reset will be used only when weekly quota hits 0%. Otherwise it can expire unused."},
		{"armed", ResetTiming{CreditExpiresAt: expires.UnixMilli()}, time.Hour, "One reset will be used only when weekly quota hits 0%. Otherwise it expires unused Fri Dec 25 08:59 CET."},
		{"armed", ResetTiming{NoCredit: true}, time.Hour, "No usable reset yet. The next one will be used only when weekly quota hits 0%. Otherwise it can expire unused."},
		{"consumed", ResetTiming{TriggeredBy: "weekly-zero"}, 0, "One reset was used Thu Dec 24 23:06 CET because weekly quota hit 0%. Arm again to use the next one."},
		{"consumed", ResetTiming{TriggeredBy: "credit-expiry"}, 0, "One reset was used Thu Dec 24 23:06 CET because it was about to expire. Arm again to use the next one."},
		{"consumed", ResetTiming{}, 0, "One reset was used Thu Dec 24 23:06 CET. Arm again to use the next one."},
		{"off", ResetTiming{}, 0, "Not armed, so no reset will be used automatically."},
		{"failed", ResetTiming{}, 0, "saved text"},
	} {
		s := ResetOnceState{Status: tc.status, ResetTiming: tc.timing, Message: "saved text", UpdatedAt: time.Date(2026, 12, 24, 23, 6, 8, 0, time.Local).UnixMilli()}
		if got := s.Explain(expires.Add(-tc.before)); got != tc.want {
			t.Errorf("%s %+v\n got %s\nwant %s", tc.status, tc.timing, got, tc.want)
		}
	}
}
