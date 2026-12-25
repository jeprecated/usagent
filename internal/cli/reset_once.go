package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/jeprecated/usagent/internal/clientpolicy"
	"github.com/jeprecated/usagent/internal/config"
	"github.com/jeprecated/usagent/internal/model"
)

func RunResetOnce(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	out, ok := stdout.(*os.File)
	interactive := ok && term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(out.Fd()))
	return runResetOnce(ctx, args, os.Stdin, interactive, stdout, stderr)
}

func runResetOnce(ctx context.Context, args []string, stdin io.Reader, interactive bool, stdout, stderr io.Writer) error {
	if len(args) == 0 || (args[0] != "arm" && args[0] != "status" && args[0] != "cancel") {
		return errors.New("usage: usagent reset-once arm|status|cancel [options]")
	}
	action := args[0]
	fs := flag.NewFlagSet("usagent reset-once", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	opts := UsageOptions{ConfigPath: config.DefaultConfigPath(), Timeout: 10 * time.Second}
	var acknowledge, nowRequested, beforeExpiry, leadSet bool
	var lead time.Duration
	fs.BoolVar(&beforeExpiry, "before-expiry", false, "also spend just before an eligible reset expires")
	fs.DurationVar(&lead, "expiry-lead", time.Duration(model.DefaultExpiryLeadMs)*time.Millisecond, "time before credit expiry")
	fs.StringVar(&opts.ConfigPath, "config", opts.ConfigPath, "YAML config file")
	fs.StringVar(&opts.DaemonURL, "daemon-url", "", "local daemon origin")
	fs.StringVar(&opts.Host, "host", "", "local daemon host")
	fs.IntVar(&opts.Port, "port", 0, "daemon port")
	fs.DurationVar(&opts.Timeout, "timeout", opts.Timeout, "request timeout")
	fs.BoolVar(&opts.JSON, "json", false, "print JSON")
	fs.BoolVar(&acknowledge, "acknowledge-unknown", false, "acknowledge an outcome already manually reconciled")
	fs.BoolVar(&nowRequested, "now", false, "after arming, immediately check both authorized reset conditions")
	var provider, account string
	var providerSet, accountSet, timeoutSet bool
	fs.StringVar(&provider, "provider", "chatgpt", "chatgpt, claude-code or cliproxy")
	fs.Func("account", "CLIProxy account name or auth_index", func(value string) error {
		if accountSet {
			return errors.New("select exactly one CLIProxy account")
		}
		accountSet = true
		account = strings.TrimSpace(value)
		return nil
	})
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 || (acknowledge && action != "cancel") || (nowRequested && action != "arm") {
		return errors.New("unexpected reset-once arguments; --acknowledge-unknown is only valid for cancel")
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "expiry-lead":
			leadSet = true
		case "provider":
			providerSet = true
		case "timeout":
			timeoutSet = true
		case "daemon-url":
			opts.DaemonURLSet = true
		case "host":
			opts.HostSet = true
		case "port":
			opts.PortSet = true
		}
	})
	if beforeExpiry && action != "arm" || leadSet && !beforeExpiry {
		return errors.New("--before-expiry is only valid for arm and is required with --expiry-lead")
	}
	if lead <= 0 || lead%time.Millisecond != 0 || lead.Milliseconds() > model.MaxExpiryLeadMs {
		return errors.New("--expiry-lead must be a positive whole number of milliseconds up to 24h")
	}
	if accountSet && !providerSet {
		provider = "cliproxy"
	}
	isProxy := strings.EqualFold(strings.TrimSpace(provider), "cliproxy")
	pick := interactive && !opts.JSON && !accountSet && !nowRequested && (!providerSet || isProxy)
	if isProxy && account == "" && !pick {
		return errors.New("CLIProxy reset-once requires --account")
	}
	if accountSet && !isProxy {
		return errors.New("--account is only valid for CLIProxy")
	}
	cfg, err := config.Load(opts.ConfigPath)
	if err != nil {
		return err
	}
	resolution, err := clientpolicy.Resolve(cfg, opts.policyFlags())
	if err != nil {
		return err
	}
	if resolution.Local {
		return errors.New("reset-once requires the running daemon; local fallback is forbidden")
	}
	u, err := url.Parse(resolution.Origin)
	if err != nil {
		return err
	}
	ip := net.ParseIP(u.Hostname())
	if u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return errors.New("reset-once only controls a local loopback daemon; use --daemon-url http://127.0.0.1:PORT")
	}
	if opts.Timeout <= 0 {
		return errors.New("--timeout must be positive")
	}
	// Never route spending authority through an environment-configured proxy,
	// redirect, alternate daemon or local fallback after an ambiguous response.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	displayName, binding := account, ""
	if pick {
		lookupCtx, done := context.WithTimeout(ctx, opts.Timeout)
		choices, err := loadResetChoices(lookupCtx, client, u, action, isProxy)
		done()
		if err != nil {
			return err
		}
		if beforeExpiry {
			for i := range choices {
				choices[i].ExpiryLeadMs = lead.Milliseconds()
			}
		}
		choice, ok, err := pickResetAccount(ctx, stdin, stdout, action, choices)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		provider, account, displayName = choice.Provider, choice.Account, choice.Label
		isProxy = provider == "cliproxy"
		if action == "arm" {
			binding = choice.Binding
		}
	}
	if isProxy && action == "arm" && !timeoutSet {
		opts.Timeout = 40 * time.Second
	}
	route, confirm, label, err := resetOnceRoute(provider)
	if err != nil {
		return err
	}
	if nowRequested && route != "/v1/chatgpt/reset-once" {
		return errors.New("--now is currently supported only for chatgpt")
	}
	if isProxy {
		u.RawQuery = url.Values{"account": {account}}.Encode()
		label += " " + displayName
	}
	confirm = action + "-" + confirm
	parentCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	control := model.ResetOnceRequest{Confirm: confirm, AcknowledgeUnknown: acknowledge}
	if beforeExpiry {
		ms := lead.Milliseconds()
		control.ExpiryLeadMs = &ms
	}
	state, err := requestResetOnce(ctx, client, u, route, action, binding, control)
	if err != nil {
		return err
	}
	if action == "arm" && state.Status == "armed" {
		useNow := nowRequested
		if !useNow && interactive && !opts.JSON && route == "/v1/chatgpt/reset-once" && cachedChatGPTWeeklyEmpty(ctx, client, u) {
			if _, err := fmt.Fprint(stdout, "ChatGPT has zero weekly quota remaining. Use one banked reset now? [y/N] "); err != nil {
				return err
			}
			line, _ := bufio.NewReader(stdin).ReadString('\n')
			useNow = strings.EqualFold(strings.TrimSpace(line), "y") || strings.EqualFold(strings.TrimSpace(line), "yes")
		}
		if useNow {
			// Give the live double-check its own timeout; time spent reading the
			// human confirmation must not consume the redemption request budget.
			nowCtx, cancelNow := context.WithTimeout(parentCtx, max(opts.Timeout, 40*time.Second))
			defer cancelNow()
			state, err = requestResetOnce(nowCtx, client, u, route, "use-now", "", model.ResetOnceRequest{Confirm: "use-now-chatgpt-reset-once"})
			if err != nil {
				return err
			}
		}
	}
	if opts.JSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(state)
	}
	_, err = fmt.Fprintln(stdout, formatResetOnceLabel(label, state))
	return err
}

func requestResetOnce(ctx context.Context, client *http.Client, origin *url.URL, route, action, binding string, control model.ResetOnceRequest) (model.ResetOnceState, error) {
	u := *origin
	u.Path = route
	method := http.MethodGet
	var body io.Reader
	if action != "status" {
		u.Path += "/" + action
		method = http.MethodPost
		b, _ := json.Marshal(control)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return model.ResetOnceState{}, err
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Usagent-Action", control.Confirm)
		if binding != "" {
			req.Header.Set("X-Usagent-Account-Binding", binding)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return model.ResetOnceState{}, fmt.Errorf("reset-once request failed; check status before retrying: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var body struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&body)
		return model.ResetOnceState{}, fmt.Errorf("reset-once HTTP %d: %s; do not retry blindly; check status", resp.StatusCode, body.Error.Message)
	}
	var state model.ResetOnceState
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16384)).Decode(&state); err != nil {
		return state, fmt.Errorf("invalid reset-once response; check status before retrying: %w", err)
	}
	if state.Version != 1 || state.Status == "" {
		return state, errors.New("invalid reset-once response; check status before retrying")
	}
	return state, nil
}

// Cached usage is only a hint for the interactive offer. The daemon performs
// two fresh account-bound checks before any actual redemption.
func cachedChatGPTWeeklyEmpty(ctx context.Context, client *http.Client, origin *url.URL) bool {
	u := *origin
	u.Path = "/v1/usage"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var usage model.Usage
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&usage) != nil {
		return false
	}
	for _, item := range usage.QuotaItems {
		if item.Provider == "chatgpt" && item.Window.ID == "weekly" && item.State == "fresh" && item.Remaining <= 0 && item.Refresh != nil && item.Refresh.StaleAt > time.Now().UnixMilli() {
			return true
		}
	}
	return false
}

func resetOnceRoute(provider string) (path, confirm, label string, err error) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "chatgpt":
		return "/v1/chatgpt/reset-once", "chatgpt-reset-once", "ChatGPT", nil
	case "cliproxy":
		return "/v1/cliproxy/reset-once", "cliproxy-reset-once", "CLIProxy", nil
	case "claude-code", "claude", "claudeoauth":
		return "/v1/claude-code/reset-once", "claude-code-reset-once", "Claude", nil
	default:
		return "", "", "", errors.New("reset-once --provider must be chatgpt, claude-code or cliproxy")
	}
}

func formatResetOnce(s model.ChatGPTResetOnce) string {
	return formatResetOnceLabel("ChatGPT", s)
}

func formatResetOnceLabel(label string, s model.ResetOnceState) string {
	line := label + " reset-once: " + s.Status
	if s.Message != "" {
		line += " — " + strings.Join(strings.Fields(s.Message), " ")
	}
	if s.ExpiryTriggerAt > 0 && s.Status == "armed" {
		line += " Check from " + time.UnixMilli(s.ExpiryTriggerAt).Format(time.RFC3339) + ", credit expires " + time.UnixMilli(s.CreditExpiresAt).Format(time.RFC3339) + "."
	}
	switch s.TriggeredBy {
	case "weekly-zero":
		line += " Triggered by zero remaining weekly quota."
	case "credit-expiry":
		line += " Triggered by credit expiry."
	}
	return line
}
