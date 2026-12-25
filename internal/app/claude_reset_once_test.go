package app

import (
	"testing"
	"time"

	"github.com/jeprecated/usagent/internal/model"
	"github.com/jeprecated/usagent/internal/providers"
	"github.com/jeprecated/usagent/internal/providers/claude"
)

func TestEarliestClaudeResetCreditMatchesTheLimit(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	credits := model.ClaudeResetCreditsResponse{AvailableCount: 2, Credits: []model.ClaudeResetCredit{
		{ID: "fable", Kind: claude.ResetKindFable, Status: "available", ExpiresAt: "2026-11-25T00:00:00Z"},
		{ID: "weekly", Kind: claude.ResetKindWeekly, Status: "available", ExpiresAt: "2026-12-10T22:00:00Z"},
	}}
	if got := earliestClaudeResetCredit(credits, "", providers.WeeklyExhausted, now); got.id != "weekly" {
		t.Fatalf("selected=%+v want the weekly reset", got)
	}
	if got := earliestClaudeResetCredit(credits, model.LimitFable, providers.WeeklyRemaining, now); got.id != "fable" {
		t.Fatalf("selected=%+v want the Fable reset", got)
	}
	credits.Credits = credits.Credits[:1]
	if got := earliestClaudeResetCredit(credits, "", providers.WeeklyExhausted, now); got.id != "" {
		t.Fatalf("selected Fable reset %+v for weekly exhaustion", got)
	}
}
