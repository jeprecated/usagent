package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jeprecated/usagent/internal/analysis"
	"github.com/jeprecated/usagent/internal/app"
	"github.com/jeprecated/usagent/internal/model"
)

type API struct {
	App        *app.App
	ConfigPath string
}

func New(a *app.App, configPath string) http.Handler {
	return API{App: a, ConfigPath: configPath}.routes()
}

func (api API) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", api.healthz)
	mux.HandleFunc("GET /readyz", api.readyz)
	mux.HandleFunc("GET /v1/usage", api.usage)
	mux.HandleFunc("GET /v1/usage/analysis", api.usageAnalysis)
	mux.HandleFunc("GET /v1/expiring-usage", api.expiringUsage)
	mux.HandleFunc("GET /v1/recommendations/provider", api.providerRecommendations)
	mux.HandleFunc("GET /v1/resets", api.resets)
	mux.HandleFunc("GET /v1/reset-events", api.resetEvents)
	mux.HandleFunc("GET /v1/availability", api.availability)
	mux.HandleFunc("GET /v1/providers", api.providers)
	mux.HandleFunc("GET /v1/reset-once/accounts", api.resetAccounts)
	mux.HandleFunc("GET /v1/cliproxy/reset-once", api.cliProxyResetOnce)
	mux.HandleFunc("POST /v1/cliproxy/reset-once/arm", api.cliProxyResetOnce)
	mux.HandleFunc("POST /v1/cliproxy/reset-once/cancel", api.cliProxyResetOnce)
	mux.HandleFunc("GET /v1/chatgpt/reset-once", api.chatGPTResetOnceStatus)
	mux.HandleFunc("POST /v1/chatgpt/reset-once/arm", api.setChatGPTResetOnce)
	mux.HandleFunc("POST /v1/chatgpt/reset-once/use-now", api.setChatGPTResetOnce)
	mux.HandleFunc("POST /v1/chatgpt/reset-once/cancel", api.setChatGPTResetOnce)
	mux.HandleFunc("GET /v1/chatgpt/reset-credits", api.chatGPTResetCredits)
	mux.HandleFunc("POST /v1/chatgpt/reset-credits/consume", api.consumeChatGPTResetCredit)
	mux.HandleFunc("GET /v1/claude-code/reset-once", api.claudeResetOnceStatus)
	mux.HandleFunc("POST /v1/claude-code/reset-once/arm", api.setClaudeResetOnce)
	mux.HandleFunc("POST /v1/claude-code/reset-once/cancel", api.setClaudeResetOnce)
	mux.HandleFunc("GET /v1/claude-code/reset-credits", api.claudeResetCredits)
	mux.HandleFunc("POST /v1/claude-code/reset-credits/consume", api.consumeClaudeResetCredit)
	return withJSON(mux)
}

func (api API) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": "usagent"})
}
func (api API) readyz(w http.ResponseWriter, r *http.Request) {
	_, err := os.Stat(api.ConfigPath)
	writeJSON(w, http.StatusOK, map[string]any{"ready": true, "configPath": api.ConfigPath, "configExists": err == nil})
}
func (api API) usage(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, api.App.Usage(time.Now()))
}
func (api API) usageAnalysis(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	usage := api.App.Usage(now)
	writeJSON(w, http.StatusOK, analysis.AnalyzeUsage(usage, analysis.UsageAnalysisOptions{Now: now}))
}
func (api API) providers(w http.ResponseWriter, r *http.Request) {
	u := api.App.Usage(time.Now())
	writeJSON(w, http.StatusOK, model.ProvidersResponse{Providers: u.Providers})
}

func (api API) chatGPTResetCredits(w http.ResponseWriter, r *http.Request) {
	res, err := api.App.ChatGPTResetCredits(r.Context(), time.Now())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (api API) consumeChatGPTResetCredit(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("content-type")), "application/json") {
		writeError(w, http.StatusUnsupportedMediaType, "content-type must be application/json")
		return
	}
	if r.Header.Get("x-usagent-action") != "consume-chatgpt-reset-credit" {
		writeError(w, http.StatusBadRequest, "missing x-usagent-action: consume-chatgpt-reset-credit")
		return
	}
	var req struct {
		CreditID        string `json:"creditId"`
		RedeemRequestID string `json:"redeemRequestId"`
		Confirm         string `json:"confirm"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Confirm != "consume-chatgpt-reset-credit" {
		writeError(w, http.StatusBadRequest, "confirm must be consume-chatgpt-reset-credit")
		return
	}
	res, err := api.App.ConsumeChatGPTResetCredit(r.Context(), req.CreditID, req.RedeemRequestID, time.Now())
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, app.ErrResetOnceBusy) || strings.Contains(err.Error(), "outcome unknown") {
			status = http.StatusConflict
		} else if strings.Contains(err.Error(), "disabled") {
			status = http.StatusForbidden
		} else if strings.Contains(err.Error(), "not enabled") || strings.Contains(err.Error(), "required") {
			status = http.StatusBadRequest
		}
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (api API) claudeResetCredits(w http.ResponseWriter, r *http.Request) {
	res, err := api.App.ClaudeResetCredits(r.Context(), time.Now())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (api API) consumeClaudeResetCredit(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("content-type")), "application/json") {
		writeError(w, http.StatusUnsupportedMediaType, "content-type must be application/json")
		return
	}
	if r.Header.Get("x-usagent-action") != "consume-claude-code-reset-credit" {
		writeError(w, http.StatusBadRequest, "missing x-usagent-action: consume-claude-code-reset-credit")
		return
	}
	var req struct {
		CreditID        string `json:"creditId"`
		RedeemRequestID string `json:"redeemRequestId"`
		Confirm         string `json:"confirm"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Confirm != "consume-claude-code-reset-credit" {
		writeError(w, http.StatusBadRequest, "confirm must be consume-claude-code-reset-credit")
		return
	}
	res, err := api.App.ConsumeClaudeResetCredit(r.Context(), req.CreditID, req.RedeemRequestID, time.Now())
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, app.ErrResetOnceBusy) || strings.Contains(err.Error(), "outcome unknown") {
			status = http.StatusConflict
		} else if strings.Contains(err.Error(), "disabled") {
			status = http.StatusForbidden
		} else if strings.Contains(err.Error(), "not enabled") || strings.Contains(err.Error(), "required") {
			status = http.StatusBadRequest
		}
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func withJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("content-type", "application/json; charset=utf-8")
	w.Header().Set("cache-control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": message}})
}
