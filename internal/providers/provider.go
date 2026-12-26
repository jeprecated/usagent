package providers

import (
	"context"
	"time"

	"github.com/jeprecated/usagent/internal/model"
)

type Result struct {
	Items []model.QuotaItem
	// ModelRoutes is set by proxy providers; nil means none or unknown.
	ModelRoutes []model.ModelRoute
	RetryAfter  time.Duration
}

type Provider interface {
	ID() string
	Label() string
	Fetch(ctx context.Context, now time.Time) (Result, error)
}

// WeeklyQuota distinguishes a verified positive balance from missing or stale
// weekly data. Only raw account-wide windows can authorize reset-once.
type WeeklyQuota int

const (
	WeeklyUnknown WeeklyQuota = iota
	WeeklyRemaining
	WeeklyExhausted
)
