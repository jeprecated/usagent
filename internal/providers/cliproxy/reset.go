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
}

func (t ResetTarget) Matches(selector string) bool {
	return selector == t.AuthIndex || strings.EqualFold(selector, t.Name) || strings.EqualFold(selector, t.Label())
}

func (t ResetTarget) Label() string {
	return strings.TrimSpace(kinds[t.Kind] + " " + t.Name)
}

// A normalized row can trigger a live check, never authorize spending.
func (t ResetTarget) NeedsCheck(items []model.QuotaItem, timing model.ResetTiming, now time.Time) bool {
	prefix := "cliproxy-" + t.Kind + "-" + stableID(t.AuthIndex) + "-"
	var weekly, settled bool
	for _, item := range items {
		if item.State != "fresh" || !strings.HasPrefix(item.ID, prefix) {
			continue
		}
		if item.Window.ID == "weekly" {
			if item.Remaining <= 0 {
				return true
			}
			weekly = true
		}
		if item.ID == prefix+"rate-limit-reset-credits" {
			if item.ExpiresAt != nil {
				settled = *item.ExpiresAt == timing.CreditExpiresAt && now.UnixMilli() < timing.ExpiryTriggerAt
			} else {
				settled = item.Remaining <= 0 && timing.CreditExpiresAt == 0
			}
		}
	}
	// Avoid repeating account and credit requests when the ordinary poll already
	// agrees with a distant deadline, or that no credit is left to expire.
	// Recheck changes and missing hints.
	return weekly && timing.ExpiryLeadMs > 0 && !settled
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
		c := model.ResetChoice{Provider: ProviderID, Label: a.itemLabel(""), Account: a.AuthIndex, Binding: a.resetBinding(), Status: "off"}
		for _, suffix := range []string{"primary", "secondary", "oauth-weekly-all"} {
			if item := fresh[a.itemID(suffix)]; item.Window.ID == "weekly" {
				c.WeeklyRemaining = &item.Remaining
			}
		}
		if item, ok := fresh[a.itemID("rate-limit-reset-credits")]; ok {
			n := int(item.Remaining)
			c.Resets, c.ResetExpiresAt = &n, item.ExpiresAt
		}
		if a.kind == "claude" {
			c.ExpiryLeadMs = model.DefaultExpiryLeadMs
		}
		choices = append(choices, c)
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
		target := ResetTarget{AuthIndex: a.AuthIndex, Kind: a.kind, Name: a.name}
		if expected != nil {
			if a.AuthIndex != expected.AuthIndex {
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
		return claude.ResetUsageJSON(body, time.Now())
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
