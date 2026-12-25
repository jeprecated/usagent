package cliproxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jeprecated/usagent/internal/model"
	"github.com/jeprecated/usagent/internal/providers"
	"github.com/jeprecated/usagent/internal/providers/chatgpt"
	"github.com/jeprecated/usagent/internal/providers/claude"
)

// ResetTarget pins both the proxy credential and the upstream subscription.
// Only the initial arm resolves a display name. Later checks use the exact index.
type ResetTarget struct {
	AuthIndex string `json:"authIndex"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	AccountID string `json:"accountId"`
	// Limit is model.LimitFable for a Claude account's Fable resets, which are
	// armed separately from its weekly ones.
	Limit string `json:"limit,omitempty"`
}

// resetTargets lists what can be armed on an account.
func (a account) resetTargets() []ResetTarget {
	weekly := ResetTarget{AuthIndex: a.AuthIndex, Kind: a.kind, Name: a.name}
	if a.kind != "claude" {
		return []ResetTarget{weekly}
	}
	fable := weekly
	fable.Limit = model.LimitFable
	return []ResetTarget{weekly, fable}
}

// Key identifies one authorization and is its exact account selector.
func (t ResetTarget) Key() string {
	if t.Limit == "" {
		return t.AuthIndex
	}
	return t.AuthIndex + ":" + t.Limit
}

func (t ResetTarget) title() string {
	if t.Limit == model.LimitFable {
		return strings.TrimSpace(t.Name + " Fable")
	}
	return t.Name
}

func (t ResetTarget) Matches(selector string) bool {
	return selector == t.Key() || strings.EqualFold(selector, t.title()) || strings.EqualFold(selector, t.Label())
}

func (t ResetTarget) Label() string {
	return strings.TrimSpace(kinds[t.Kind] + " " + t.title())
}

// rows names the quota window and the item suffix of the resets that refill it.
func (t ResetTarget) rows() (window, resets string) {
	if t.Limit == model.LimitFable {
		return "fableWeekly", "fable-reset-credits"
	}
	return "weekly", "rate-limit-reset-credits"
}

// A normalized row can trigger a live check, never authorize spending.
func (t ResetTarget) NeedsCheck(items []model.QuotaItem, timing model.ResetTiming, now time.Time) bool {
	prefix := "cliproxy-" + t.Kind + "-" + stableID(t.AuthIndex) + "-"
	window, resets := t.rows()
	var seen, empty, listed, credit, settled bool
	for _, item := range items {
		if item.State != "fresh" || !strings.HasPrefix(item.ID, prefix) {
			continue
		}
		if item.Window.ID == window {
			seen = true
			empty = empty || item.Remaining <= 0
		}
		listed = listed || item.Window.ID == "resetCredits"
		if item.ID == prefix+resets {
			credit = item.Remaining > 0
			settled = item.ExpiresAt != nil && *item.ExpiresAt == timing.CreditExpiresAt && now.UnixMilli() < timing.ExpiryTriggerAt
		}
	}
	// Avoid repeating account and credit requests when the ordinary poll already
	// agrees with the last live check: still nothing to use, or a distant
	// deadline. Recheck changes and missing hints.
	if !seen || timing.NoCredit && listed && !credit {
		return false
	}
	return empty || timing.NoCredit || timing.ExpiryLeadMs > 0 && !settled
}

// A user may leave the menu open while credentials change. Compare this
// fingerprint against the freshly resolved credential before arming.
func (a account) resetBinding() string {
	identity, _ := json.Marshal([]string{a.AuthIndex, a.kind, a.name, a.Email, a.IDToken.ChatGPTAccountID})
	return fmt.Sprintf("%x", sha256.Sum256(identity))
}

func (b *ResetAccount) Binding() string { return b.acct.resetBinding() }

// ResetChoices lists credentials only. No account usage or OAuth profile
// requests are needed to open the picker.
func (p *Provider) ResetChoices(ctx context.Context, items []model.QuotaItem) ([]model.ResetChoice, error) {
	key, err := p.managementKey()
	if err != nil {
		return nil, err
	}
	accounts, _, err := p.listAccounts(ctx, key, time.Now())
	if err != nil {
		return nil, err
	}
	fresh := make(map[string]model.QuotaItem)
	for _, item := range items {
		if item.State == "fresh" {
			fresh[item.ID] = item
		}
	}
	var choices []model.ResetChoice
	for _, a := range accounts {
		if a.kind != "claude" && (a.kind != "codex" || !accountIDPattern.MatchString(strings.TrimSpace(a.IDToken.ChatGPTAccountID))) {
			continue
		}
		for _, t := range a.resetTargets() {
			c := model.ResetChoice{Provider: ProviderID, Label: t.Label(), Account: t.Key(), Binding: a.resetBinding(), Limit: t.Limit}
			if a.kind == "claude" {
				c.ArmLeadMs = model.DefaultExpiryLeadMs
			}
			window, resets := t.rows()
			for _, suffix := range []string{"primary", "secondary", "oauth-weekly-all", "oauth-fable-weekly"} {
				if item := fresh[a.itemID(suffix)]; item.Window.ID == window {
					c.WeeklyRemaining = &item.Remaining
				}
			}
			item, ok := fresh[a.itemID(resets)]
			if !ok && t.Limit != "" {
				// Fable resets have no row at zero. The weekly row shows they were read.
				_, ok = fresh[a.itemID("rate-limit-reset-credits")]
			}
			if ok {
				n := int(item.Remaining)
				c.Resets, c.ResetExpiresAt = &n, item.ExpiresAt
			}
			choices = append(choices, c)
		}
	}
	return choices, nil
}

type ResetAccount struct {
	Target   ResetTarget
	provider *Provider
	key      string
	acct     account
}

var ErrResetAccountChanged = errors.New("CLIProxy reset account missing, disabled or changed")
var accountIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func (p *Provider) BindResetAccount(ctx context.Context, selector string, expected *ResetTarget) (*ResetAccount, error) {
	key, err := p.managementKey()
	if err != nil {
		return nil, err
	}
	accounts, _, err := p.listAccounts(ctx, key, time.Now())
	if err != nil {
		return nil, err
	}
	var bound *ResetAccount
	for _, a := range accounts {
		for _, target := range a.resetTargets() {
			if expected != nil {
				if target.Key() != expected.Key() {
					continue
				}
			} else if selector == "" || !target.Matches(selector) {
				continue
			}
			if bound != nil {
				return nil, errors.New("ambiguous CLIProxy account, specify its auth_index")
			}
			bound = &ResetAccount{Target: target, provider: p, key: key, acct: a}
		}
	}
	if bound == nil {
		if expected != nil {
			return nil, ErrResetAccountChanged
		}
		return nil, errors.New("no enabled CLIProxy account matches --account")
	}
	for _, a := range accounts {
		if a.AuthIndex == bound.Target.AuthIndex && (a.kind != bound.acct.kind || a.name != bound.acct.name) {
			return nil, errors.New("ambiguous CLIProxy credential index")
		}
	}
	if expected != nil && bound.Target.Kind != expected.Kind {
		return nil, ErrResetAccountChanged
	}
	switch bound.Target.Kind {
	case "codex":
		bound.Target.AccountID = strings.TrimSpace(bound.acct.IDToken.ChatGPTAccountID)
	case "claude":
		profile, err := p.upstreamJSON(ctx, key, bound.acct, upstreamRequest{label: "claude oauth profile", method: http.MethodGet, url: "https://api.anthropic.com/api/oauth/profile", header: claudeHeaders()})
		if err != nil {
			return nil, err
		}
		bound.Target.AccountID = firstNonEmpty(text(profile["organizationUuid"]), text(profile["organization_uuid"]), text(obj(profile["organization"])["uuid"]))
	default:
		return nil, errors.New("CLIProxy resets support only Codex and Claude accounts")
	}
	if expected != nil && bound.Target.AccountID != expected.AccountID {
		return nil, ErrResetAccountChanged
	}
	if !accountIDPattern.MatchString(bound.Target.AccountID) {
		return nil, errors.New("CLIProxy reset requires a valid ChatGPT account ID or Claude organization UUID")
	}
	return bound, nil
}

// Check fetches raw, account-wide weekly usage. Claude includes grants in usage.
func (b *ResetAccount) Check(ctx context.Context) (providers.WeeklyQuota, model.ClaudeResetCreditsResponse, error) {
	body, err := b.provider.upstream(ctx, b.key, b.acct, usageRequest(b.acct))
	if err != nil {
		return providers.WeeklyUnknown, model.ClaudeResetCreditsResponse{}, err
	}
	if b.Target.Kind == "claude" {
		return claude.ResetUsageJSON(body, b.Target.Limit, time.Now())
	}
	weekly, err := chatgpt.WeeklyQuotaJSON(body)
	return weekly, model.ClaudeResetCreditsResponse{}, err
}

func (b *ResetAccount) CodexCredits(ctx context.Context) (model.ChatGPTResetCreditsResponse, error) {
	body, err := b.provider.upstream(ctx, b.key, b.acct, codexCreditsRequest(b.acct))
	if err != nil {
		return model.ChatGPTResetCreditsResponse{}, err
	}
	return chatgpt.DecodeResetCredits(bytes.NewReader(body), time.Now())
}

func (b *ResetAccount) Consume(ctx context.Context, creditID, requestID string) error {
	var payload map[string]string
	req := upstreamRequest{method: http.MethodPost, label: "CLIProxy reset consumption"}
	switch b.Target.Kind {
	case "codex":
		req.url = codexCreditsURL + "/consume"
		req.header = codexHeaders(b.acct)
		payload = map[string]string{"credit_id": creditID, "redeem_request_id": requestID}
	case "claude":
		req.url = "https://api.anthropic.com/api/organizations/" + b.Target.AccountID + "/reset_rate_limits"
		req.header = claudeHeaders()
		req.header["x-organization-uuid"] = b.Target.AccountID
		payload = map[string]string{"program": "cedar_ember", "grant_id": creditID, "request_id": requestID}
	default:
		return errors.New("unsupported CLIProxy reset account")
	}
	req.header["Content-Type"] = "application/json"
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req.data = string(data)
	body, err := b.provider.upstream(ctx, b.key, b.acct, req)
	if err != nil {
		return err
	}
	if b.Target.Kind == "claude" {
		_, err = claude.DecodeResetConsumption(bytes.NewReader(body), creditID, requestID, time.Now())
	} else {
		_, err = chatgpt.DecodeResetConsumption(bytes.NewReader(body), creditID, requestID, time.Now())
	}
	return err
}
