package model

import "time"

type ProviderState string

const (
	ProviderStateFresh ProviderState = "fresh"
	ProviderStateStale ProviderState = "stale"
	ProviderStateError ProviderState = "error"
)

type Provider struct {
	ID            string        `json:"id"`
	Label         string        `json:"label"`
	State         ProviderState `json:"state"`
	Source        string        `json:"source"`
	Tier          string        `json:"tier,omitempty"`
	Tags          []string      `json:"tags,omitempty"`
	LastUpdatedAt *int64        `json:"lastUpdatedAt,omitempty"`
	ModelRoutes   []ModelRoute  `json:"modelRoutes,omitempty"`
	Error         *ItemError    `json:"error,omitempty"`
}

// ModelRoute is a proxy's default for requests that name Model. FastMode is the
// setting in effect; a client that picks its own speed is not affected by it.
type ModelRoute struct {
	Model    string `json:"model"`
	FastMode bool   `json:"fastMode"`
}

type Window struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Kind    string `json:"kind"`
	ResetAt *int64 `json:"resetAt,omitempty"`
}

type Refresh struct {
	LastUpdatedAt int64  `json:"lastUpdatedAt"`
	Source        string `json:"source"`
	NextRefreshAt int64  `json:"nextRefreshAt"`
	StaleAt       int64  `json:"staleAt"`
}

type Reset struct {
	ResetAt       int64  `json:"resetAt"`
	ResetWindowID string `json:"resetWindowId"`
	Source        string `json:"source"`
}

type ItemError struct {
	Provider       string `json:"provider"`
	Code           string `json:"code"`
	Message        string `json:"message"`
	LastOccurredAt int64  `json:"lastOccurredAt"`
	Recoverable    bool   `json:"recoverable"`
}

type QuotaItem struct {
	ID                   string     `json:"id"`
	Provider             string     `json:"provider"`
	Label                string     `json:"label"`
	Window               Window     `json:"window"`
	Unit                 string     `json:"unit"`
	Limit                float64    `json:"limit"`
	Used                 float64    `json:"used"`
	Remaining            float64    `json:"remaining"`
	PercentUsed          float64    `json:"percentUsed"`
	State                string     `json:"state"`
	Severity             string     `json:"severity"`
	Visible              bool       `json:"visible"`
	Estimated            bool       `json:"estimated,omitempty"`
	ProviderTier         string     `json:"providerTier,omitempty"`
	ProviderTags         []string   `json:"providerTags,omitempty"`
	ModelTier            string     `json:"modelTier,omitempty"`
	ModelTags            []string   `json:"modelTags,omitempty"`
	Refresh              *Refresh   `json:"refresh,omitempty"`
	Reset                *Reset     `json:"reset,omitempty"`
	ExpiresAt            *int64     `json:"expiresAt,omitempty"`            // when the soonest-expiring banked credit lapses
	SubscriptionEndsAt   *int64     `json:"subscriptionEndsAt,omitempty"`   // effective subscription expiration/cancellation deadline (Unix ms)
	CancelsAt            *int64     `json:"cancelsAt,omitempty"`            // provider-detected cancellation/non-renewing expiration (Unix ms)
	WillRenew            *bool      `json:"willRenew,omitempty"`            // provider-reported auto-renewal flag when known
	SubscriptionRenewsAt *int64     `json:"subscriptionRenewsAt,omitempty"` // provider-reported next renewal timestamp (Unix ms)
	EffectiveDeadline    *int64     `json:"effectiveDeadline,omitempty"`    // effective routing deadline min(reset, subscriptionEndsAt) (Unix ms)
	Error                *ItemError `json:"error,omitempty"`
}

const (
	DefaultExpiryLeadMs = int64(20 * time.Minute / time.Millisecond)
	MaxExpiryLeadMs     = int64(24 * time.Hour / time.Millisecond)

	// LimitFable marks resets that refill only Fable's share of the week.
	LimitFable = "fable"
)

type ResetOnceRequest struct {
	Confirm            string `json:"confirm"`
	AcknowledgeUnknown bool   `json:"acknowledgeUnknown,omitempty"`
	ExpiryLeadMs       *int64 `json:"expiryLeadMs,omitempty"`
}

// ResetTiming contains no account or credit identifiers, so it can also
// be shown in the public CLIProxy summary.
type ResetTiming struct {
	// Limit is LimitFable for Fable resets, empty for account-wide weekly ones.
	Limit string `json:"limit,omitempty"`
	// An absent lead preserves the original zero-remaining-only authorization.
	ExpiryLeadMs    int64  `json:"expiryLeadMs,omitempty"`
	CreditExpiresAt int64  `json:"creditExpiresAt,omitempty"`
	ExpiryTriggerAt int64  `json:"expiryTriggerAt,omitempty"`
	NoCredit        bool   `json:"noCredit,omitempty"` // the last live check found nothing usable
	TriggeredBy     string `json:"triggeredBy,omitempty"`
}

// ResetOnceState is durable one-shot authorization, not provider config.
// "unknown" is written BEFORE sending a redemption and is never auto-retried.
type ResetOnceState struct {
	ResetTiming
	Version         int    `json:"version"`
	Status          string `json:"status"`
	AccountID       string `json:"accountId,omitempty"`
	ArmedAt         int64  `json:"armedAt,omitempty"`
	UpdatedAt       int64  `json:"updatedAt,omitempty"`
	CreditID        string `json:"creditId,omitempty"`
	RedeemRequestID string `json:"redeemRequestId,omitempty"`
	Message         string `json:"message,omitempty"`
}

// ChatGPTResetOnce is durable one-shot authorization for ChatGPT/Codex.
type ChatGPTResetOnce = ResetOnceState

// ClaudeResetOnce is durable one-shot authorization for Claude Code banked resets.
type ClaudeResetOnce = ResetOnceState

// ResetChoice is local-only. Quota values are cached hints for the picker.
type ResetChoice struct {
	Provider        string   `json:"provider"`
	Label           string   `json:"label"`
	Account         string   `json:"account,omitempty"`
	Binding         string   `json:"binding,omitempty"`
	Status          string   `json:"status"`
	Message         string   `json:"message,omitempty"`
	Limit           string   `json:"limit,omitempty"`
	WeeklyRemaining *float64 `json:"weeklyRemaining,omitempty"`
	Resets          *int     `json:"resets,omitempty"`
	ResetExpiresAt  *int64   `json:"resetExpiresAt,omitempty"`
	ArmLeadMs       int64    `json:"armLeadMs,omitempty"` // expiry lead of a plain arm, absent for zero remaining only
	ZeroOnly        bool     `json:"zeroOnly,omitempty"`  // armed without an expiry lead
	SavedOnly       bool     `json:"savedOnly,omitempty"`
}

// CLIProxyResetSummary is safe for the unauthenticated usage view.
type CLIProxyResetSummary struct {
	ResetTiming
	Label   string `json:"label"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type Usage struct {
	SchemaVersion     int                    `json:"schemaVersion"`
	Service           string                 `json:"service"`
	GeneratedAt       int64                  `json:"generatedAt"`
	StartedAt         int64                  `json:"startedAt"`
	Stale             bool                   `json:"stale"`
	Providers         []Provider             `json:"providers"`
	QuotaItems        []QuotaItem            `json:"quotaItems"`
	ChatGPTResetOnce  *ChatGPTResetOnce      `json:"chatgptResetOnce,omitempty"`
	ClaudeResetOnce   *ClaudeResetOnce       `json:"claudeResetOnce,omitempty"`
	CLIProxyResetOnce []CLIProxyResetSummary `json:"cliproxyResetOnce,omitempty"`
}

type ProvidersResponse struct {
	Providers []Provider `json:"providers"`
}

type ChatGPTResetCredit struct {
	UseRequiresLimit bool   `json:"useRequiresLimit,omitempty"`
	UsableNow        *bool  `json:"usableNow,omitempty"`
	ID               string `json:"id"`
	Status           string `json:"status"`
	Title            string `json:"title,omitempty"`
	GrantedAt        string `json:"grantedAt,omitempty"`
	ExpiresAt        string `json:"expiresAt,omitempty"`
}

type ChatGPTResetCreditsResponse struct {
	Provider       string                 `json:"provider"`
	AvailableCount int                    `json:"availableCount"`
	Credits        []ChatGPTResetCredit   `json:"credits"`
	FetchedAt      int64                  `json:"fetchedAt"`
	Raw            map[string]interface{} `json:"raw,omitempty"`
}

type ChatGPTResetConsumeResponse struct {
	Provider        string                 `json:"provider"`
	CreditID        string                 `json:"creditId"`
	RedeemRequestID string                 `json:"redeemRequestId"`
	ConsumedAt      int64                  `json:"consumedAt"`
	WindowsReset    int                    `json:"windowsReset,omitempty"`
	Code            string                 `json:"code,omitempty"`
	RedeemedAt      string                 `json:"redeemedAt,omitempty"`
	Raw             map[string]interface{} `json:"raw,omitempty"`
}

type ClaudeResetCredit struct {
	UseRequiresLimit bool     `json:"useRequiresLimit,omitempty"`
	ID               string   `json:"id"`
	Kind             string   `json:"kind"` // "weekly" or "fable"
	Status           string   `json:"status"`
	Title            string   `json:"title,omitempty"`
	GrantedAt        string   `json:"grantedAt,omitempty"`
	ExpiresAt        string   `json:"expiresAt,omitempty"`
	ResetsLeft       int      `json:"resetsLeft,omitempty"`
	ResetsTotal      int      `json:"resetsTotal,omitempty"`
	Clears           []string `json:"clears,omitempty"`
	UsableNow        bool     `json:"usableNow,omitempty"`
	Paused           bool     `json:"paused,omitempty"`
}

type ClaudeResetCreditsResponse struct {
	Provider       string              `json:"provider"`
	AvailableCount int                 `json:"availableCount"`
	Eligible       bool                `json:"eligible"`
	NextGrantID    string              `json:"nextGrantId,omitempty"`
	Credits        []ClaudeResetCredit `json:"credits"`
	FetchedAt      int64               `json:"fetchedAt"`
}

type ClaudeResetConsumeResponse struct {
	Provider        string   `json:"provider"`
	CreditID        string   `json:"creditId"`
	RedeemRequestID string   `json:"redeemRequestId"`
	ConsumedAt      int64    `json:"consumedAt"`
	WindowsReset    int      `json:"windowsReset,omitempty"`
	Code            string   `json:"code,omitempty"`
	Cleared         []string `json:"cleared,omitempty"`
	WeeklyResetsAt  string   `json:"weeklyResetsAt,omitempty"`
	Reason          string   `json:"reason,omitempty"`
}
