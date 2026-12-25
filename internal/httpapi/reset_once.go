package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jeprecated/usagent/internal/app"
	"github.com/jeprecated/usagent/internal/model"
)

// Reset-once grants spending authority without a standing config permission.
// Require a direct loopback caller, even when the listener also serves remote
// usage readers. Reject proxy headers and browser origins.
func (api API) localResetControl(w http.ResponseWriter, r *http.Request) bool {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	peerIP := net.ParseIP(peer)
	if err != nil || peerIP == nil || !peerIP.IsLoopback() || !loopbackHost(host) || r.Header.Get("Origin") != "" {
		writeError(w, http.StatusForbidden, "reset-once requires a direct loopback request without a browser Origin")
		return false
	}
	for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Real-IP"} {
		if _, ok := r.Header[http.CanonicalHeaderKey(h)]; ok {
			writeError(w, http.StatusForbidden, "reset-once cannot be controlled through a proxy")
			return false
		}
	}
	return true
}

func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func (api API) chatGPTResetOnceStatus(w http.ResponseWriter, r *http.Request) {
	if !api.localResetControl(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, api.App.ChatGPTResetOnceStatus())
}

func (api API) setChatGPTResetOnce(w http.ResponseWriter, r *http.Request) {
	if !api.localResetControl(w, r) {
		return
	}
	action := strings.TrimPrefix(r.URL.Path, "/v1/chatgpt/reset-once/")
	confirm := action + "-chatgpt-reset-once"
	ack, leadMs, ok := resetConfirmation(w, r, action, confirm)
	if !ok {
		return
	}
	var err error
	var state model.ChatGPTResetOnce
	switch action {
	case "arm":
		state, err = api.App.ArmChatGPTResetOnce(time.Now(), leadMs)
	case "use-now":
		state, err = api.App.UseChatGPTResetOnceNow(r.Context(), time.Now())
	case "cancel":
		state, err = api.App.CancelChatGPTResetOnce(ack, time.Now())
	}
	writeResetResult(w, state, err)
}

func (api API) claudeResetOnceStatus(w http.ResponseWriter, r *http.Request) {
	if !api.localResetControl(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, api.App.ClaudeResetOnceStatus())
}

func (api API) setClaudeResetOnce(w http.ResponseWriter, r *http.Request) {
	if !api.localResetControl(w, r) {
		return
	}
	action := strings.TrimPrefix(r.URL.Path, "/v1/claude-code/reset-once/")
	confirm := action + "-claude-code-reset-once"
	ack, leadMs, ok := resetConfirmation(w, r, action, confirm)
	if !ok {
		return
	}
	var err error
	var state model.ClaudeResetOnce
	if action == "arm" {
		state, err = api.App.ArmClaudeResetOnce(time.Now(), leadMs)
	} else {
		state, err = api.App.CancelClaudeResetOnce(ack, time.Now())
	}
	writeResetResult(w, state, err)
}

func (api API) resetAccounts(w http.ResponseWriter, r *http.Request) {
	if !api.localResetControl(w, r) {
		return
	}
	choices, err := api.App.ResetChoices(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, choices)
}

func (api API) cliProxyResetOnce(w http.ResponseWriter, r *http.Request) {
	if !api.localResetControl(w, r) {
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q) != 1 || len(q["account"]) != 1 || strings.TrimSpace(q.Get("account")) == "" {
		writeError(w, http.StatusBadRequest, "exactly one CLIProxy account is required")
		return
	}
	action := "status"
	var ack bool
	var leadMs int64
	if r.Method == http.MethodPost {
		action = strings.TrimPrefix(r.URL.Path, "/v1/cliproxy/reset-once/")
		var ok bool
		ack, leadMs, ok = resetConfirmation(w, r, action, action+"-cliproxy-reset-once")
		if !ok {
			return
		}
	}
	state, err := api.App.CLIProxyResetOnce(r.Context(), action, q.Get("account"), r.Header.Get("X-Usagent-Account-Binding"), ack, leadMs)
	writeResetResult(w, state, err)
}

// resetConfirmation checks both independent confirmations and returns
// (acknowledgeUnknown, expiryLeadMs, valid).
func resetConfirmation(w http.ResponseWriter, r *http.Request, action, confirm string) (bool, int64, bool) {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "content-type must be application/json")
		return false, 0, false
	}
	if r.Header.Get("X-Usagent-Action") != confirm {
		writeError(w, http.StatusBadRequest, "missing explicit reset-once action header")
		return false, 0, false
	}
	var req model.ResetOnceRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid reset-once JSON body")
		return false, 0, false
	}
	if err := decoder.Decode(new(any)); err != io.EOF || req.Confirm != confirm || (action != "cancel" && req.AcknowledgeUnknown) {
		writeError(w, http.StatusBadRequest, "invalid reset-once confirmation")
		return false, 0, false
	}
	if req.ExpiryLeadMs != nil {
		if action != "arm" || *req.ExpiryLeadMs <= 0 || *req.ExpiryLeadMs > model.MaxExpiryLeadMs {
			writeError(w, http.StatusBadRequest, "expiryLeadMs requires arm and a positive lead of at most 24 hours")
			return false, 0, false
		}
		return false, *req.ExpiryLeadMs, true
	}
	return req.AcknowledgeUnknown, 0, true
}

func writeResetResult(w http.ResponseWriter, state model.ResetOnceState, err error) {
	if err != nil {
		status := http.StatusConflict
		if !errors.Is(err, app.ErrResetOnceBusy) && state.Status == "" {
			status = http.StatusBadRequest
		}
		writeError(w, status, err.Error())
		return
	}
	state.Message = state.Explain(time.Now())
	writeJSON(w, http.StatusOK, state)
}
