package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeprecated/usagent/internal/model"
)

func resetCLIConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("server: {host: '127.0.0.1', port: 1}\nclient: {mode: prefer-daemon}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestResetOnceArmOffersImmediateUseOnlyWithConfirmation(t *testing.T) {
	configPath := resetCLIConfig(t)
	for _, tc := range []struct {
		name, input                      string
		interactive, jsonOutput, nowFlag bool
		wantPosts                        int
	}{
		{"yes", "yes\n", true, false, false, 2},
		{"no", "n\n", true, false, false, 1},
		{"noninteractive", "yes\n", false, false, false, 1},
		{"json", "yes\n", true, true, false, 1},
		{"explicit-now", "", false, true, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/reset-once/accounts":
					fmt.Fprint(w, `[{"provider":"chatgpt","label":"ChatGPT (direct)","status":"off"}]`)
				case "/v1/usage":
					fmt.Fprintf(w, `{"quotaItems":[{"provider":"chatgpt","window":{"id":"weekly"},"state":"fresh","remaining":0,"refresh":{"staleAt":%d}}]}`, time.Now().Add(time.Hour).UnixMilli())
				case "/v1/chatgpt/reset-once/arm":
					posts.Add(1)
					fmt.Fprint(w, `{"version":1,"status":"armed"}`)
				case "/v1/chatgpt/reset-once/use-now":
					posts.Add(1)
					if r.Header.Get("X-Usagent-Action") != "use-now-chatgpt-reset-once" {
						t.Error("missing immediate-use action")
					}
					fmt.Fprint(w, `{"version":1,"status":"consumed"}`)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			args := []string{"arm", "--config", configPath, "--daemon-url", srv.URL}
			if tc.jsonOutput {
				args = append(args, "--json")
			}
			if tc.nowFlag {
				args = append(args, "--now")
			}
			var stdout, stderr bytes.Buffer
			if err := runResetOnce(context.Background(), args, strings.NewReader(tc.input), tc.interactive, &stdout, &stderr); err != nil {
				t.Fatal(err)
			}
			if int(posts.Load()) != tc.wantPosts {
				t.Fatalf("posts=%d output=%q", posts.Load(), stdout.String())
			}
			if tc.interactive && !tc.jsonOutput && !tc.nowFlag && !strings.Contains(stdout.String(), "Use one banked reset now?") {
				t.Fatalf("missing offer: %q", stdout.String())
			}
		})
	}
}

func TestResetOnceCLICommands(t *testing.T) {
	configPath := resetCLIConfig(t)
	for _, action := range []string{"arm", "status", "cancel"} {
		t.Run(action, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				path := "/v1/chatgpt/reset-once"
				method := "GET"
				if action != "status" {
					path += "/" + action
					method = "POST"
				}
				if r.URL.Path != path || r.Method != method {
					t.Errorf("got %s %s", r.Method, r.URL.Path)
				}
				if action != "status" {
					var body struct {
						Confirm            string `json:"confirm"`
						AcknowledgeUnknown bool   `json:"acknowledgeUnknown"`
					}
					if json.NewDecoder(r.Body).Decode(&body) != nil || body.Confirm != action+"-chatgpt-reset-once" || r.Header.Get("X-Usagent-Action") != body.Confirm || r.Header.Get("Content-Type") != "application/json" {
						t.Error("missing explicit confirmation")
					}
					if body.AcknowledgeUnknown != (action == "cancel") {
						t.Error("wrong acknowledgement")
					}
				}
				fmt.Fprint(w, `{"version":1,"status":"armed","message":"weekly zero; one credit"}`)
			}))
			defer srv.Close()
			args := []string{action, "--config", configPath, "--daemon-url", srv.URL, "--json"}
			if action == "cancel" {
				args = append(args, "--acknowledge-unknown")
			}
			var stdout, stderr bytes.Buffer
			if err := RunResetOnce(context.Background(), args, &stdout, &stderr); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(stdout.String(), `"status": "armed"`) || hits.Load() != 1 {
				t.Fatalf("output=%s hits=%d", stdout.String(), hits.Load())
			}
		})
	}
}

func TestResetOnceCLINeverFallsBackOrFollowsRedirects(t *testing.T) {
	configPath := resetCLIConfig(t)
	for _, code := range []int{307, 308, 500, 403} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Location", "/other")
				w.WriteHeader(code)
				fmt.Fprint(w, `{"error":{"message":"state uncertain; do not retry"}}`)
			}))
			defer srv.Close()
			var stdout, stderr bytes.Buffer
			err := RunResetOnce(context.Background(), []string{"arm", "--config", configPath, "--daemon-url", srv.URL}, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), "do not retry") || hits.Load() != 1 || stdout.Len() != 0 {
				t.Fatalf("err=%v hits=%d output=%q", err, hits.Load(), stdout.String())
			}
			if strings.Contains(stderr.String(), "refreshing locally") {
				t.Fatal("attempted fallback")
			}
		})
	}
}

func TestResetOnceCLIRejectsInvalidAndRemoteCommands(t *testing.T) {
	configPath := resetCLIConfig(t)
	for _, args := range [][]string{{}, {"toggle"}, {"arm", "--offline"}, {"arm", "--acknowledge-unknown"}, {"arm", "--daemon-url", "http://remote.example:8787"}, {"arm", "--daemon-url", "http://192.0.2.1:8787"}} {
		var stdout, stderr bytes.Buffer
		if err := RunResetOnce(context.Background(), append(args, "--config", configPath), &stdout, &stderr); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestResetOnceStatusAppearsInUsage(t *testing.T) {
	for _, status := range []string{"armed", "unknown", "consumed", "failed", "blocked", "cancelled"} {
		usage := model.Usage{Providers: []model.Provider{{ID: "chatgpt", Label: "ChatGPT"}}, ChatGPTResetOnce: &model.ChatGPTResetOnce{Version: 1, Status: status, Message: "test message"}}
		output := FormatUsage(usage)
		if !strings.Contains(output, "ChatGPT reset-once: "+status) || !strings.Contains(output, "test message") {
			t.Fatalf("missing status: %s", output)
		}
	}
}

func TestResetOnceCLIClaudeProvider(t *testing.T) {
	configPath := resetCLIConfig(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/v1/claude-code/reset-once/arm" || r.Header.Get("X-Usagent-Action") != "arm-claude-code-reset-once" {
			t.Errorf("got %s %s action=%s", r.Method, r.URL.Path, r.Header.Get("X-Usagent-Action"))
		}
		fmt.Fprint(w, `{"version":1,"status":"armed","message":"weekly zero; one grant"}`)
	}))
	defer srv.Close()
	var stdout, stderr bytes.Buffer
	if err := RunResetOnce(context.Background(), []string{"arm", "--provider", "claude-code", "--config", configPath, "--daemon-url", srv.URL}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "Claude reset-once: armed") || hits.Load() != 1 {
		t.Fatalf("output=%s hits=%d", stdout.String(), hits.Load())
	}
}

func TestResetOnceCLIRejectsUnknownProvider(t *testing.T) {
	configPath := resetCLIConfig(t)
	var stdout, stderr bytes.Buffer
	if err := RunResetOnce(context.Background(), []string{"arm", "--provider", "cursor", "--config", configPath, "--daemon-url", "http://127.0.0.1:1"}, &stdout, &stderr); err == nil {
		t.Fatal("accepted unknown provider")
	}
}

func TestResetExpiryFlags(t *testing.T) {
	for _, args := range [][]string{
		{"cancel", "--before-expiry"}, {"status", "--before-expiry"},
		{"arm", "--expiry-lead", "10m"}, {"arm", "--before-expiry", "--expiry-lead", "0"},
		{"arm", "--before-expiry", "--expiry-lead", "-1m"}, {"arm", "--before-expiry", "--expiry-lead", "25h"},
	} {
		var out bytes.Buffer
		if err := RunResetOnce(context.Background(), args, &out, &out); err == nil || !strings.Contains(err.Error(), "expiry") {
			t.Errorf("flags %q got %v", args, err)
		}
	}
}
