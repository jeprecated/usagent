package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jeprecated/usagent/internal/model"
)

func (f *resetProxy) pick(keys string, args ...string) (string, error) {
	var out bytes.Buffer
	err := runResetOnce(context.Background(), append(args, "--config", f.configPath, "--daemon-url", f.server.URL), strings.NewReader(keys), true, &out, io.Discard)
	return out.String(), err
}

func TestResetAccountPicker(t *testing.T) {
	f := newResetProxy(t)
	refreshProxy(f.daemon)
	for _, tc := range []struct {
		action, keys, want string
	}{
		{"arm", "\x1b[A\r", "CLIProxy Codex OSD reset-once: armed"},
		{"status", "jj\n", "CLIProxy Codex OSD reset-once: armed"},
		{"cancel", "k\r", "CLIProxy Codex OSD reset-once: cancelled"},
		{"arm", "\x1b[B\r", "CLIProxy Codex OJ reset-once: consumed"},
	} {
		out, err := f.pick(tc.keys, tc.action)
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{"Codex OJ", "Codex OSD", "31%", "Claude Claude & Co", "WEEK LEFT", "RESETS", tc.want} {
			if !strings.Contains(out, text) {
				t.Fatalf("missing %q in %q", text, out)
			}
		}
		for _, text := range []string{"private-", "idx-", "Disabled", "No ID", "[y/N]"} {
			if strings.Contains(out, text) {
				t.Fatalf("unexpected %q in %q", text, out)
			}
		}
	}
	if f.ojPosts.Load() != 1 || f.osdPosts.Load() != 0 || f.claudePosts.Load() != 0 {
		t.Fatal("selector sent unexpected redemption")
	}
}

func TestResetPickerAbortAndExplicitAccount(t *testing.T) {
	f := newResetProxy(t)
	for _, keys := range []string{"q", "\x1b", "\x03", "j\x1b"} {
		out, err := f.pick(keys, "arm", "--provider", "cliproxy")
		if err != nil || !strings.Contains(out, "Enter select") || !strings.HasSuffix(out, "\x1b[?1049l") {
			t.Fatalf("abort: %q, %v", out, err)
		}
	}
	if len(f.daemon.Usage(time.Now()).CLIProxyResetOnce) != 0 || f.ojChecks.Load() != 0 {
		t.Fatal("picker mutated state on abort")
	}
	out, err := f.pick("q", "arm", "--account", "OSD")
	if err != nil || strings.Contains(out, "Enter select") || !strings.Contains(out, "reset-once: armed") {
		t.Fatalf("explicit: %q %v", out, err)
	}
}

func TestResetPickerBlocksReplacement(t *testing.T) {
	f := newResetProxy(t)
	rows, err := f.daemon.ResetChoices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Label != "Codex OJ" {
			continue
		}
		f.changed.Store(true)
		_, err = f.daemon.CLIProxyResetOnce(context.Background(), "arm", row.Account, row.Binding, false, 0)
		if err == nil || f.ojChecks.Load() != 0 {
			t.Fatal("stale selection was used")
		}
		f.want("status", "OJ", "off")
		return
	}
	t.Fatal("no OJ account")
}

func TestResetPickerOnlyOneAccount(t *testing.T) {
	var out bytes.Buffer
	row := model.ResetChoice{Provider: "cliproxy", Account: "idx", Label: "Only"}
	got, ok, err := pickResetAccount(context.Background(), strings.NewReader("q"), &out, "arm", []model.ResetChoice{row})
	if err != nil || !ok || got != row || out.Len() != 0 {
		t.Fatalf("single selection: %+v %v %q", got, err, out.String())
	}
}

func TestResetPickerNoninteractive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request %s", r.URL) }))
	defer srv.Close()
	for _, tty := range []bool{false, true} {
		args := []string{"arm", "--provider", "cliproxy", "--config", resetCLIConfig(t), "--daemon-url", srv.URL}
		if tty {
			args = append(args, "--json")
		}
		if err := runResetOnce(context.Background(), args, strings.NewReader("\r"), tty, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "--account") {
			t.Fatalf("missing account accepted: %v", err)
		}
	}
}

func TestResetPickerScrolling(t *testing.T) {
	rows := make([]model.ResetChoice, 20)
	rows[19] = model.ResetChoice{Label: "Last account", Status: "armed"}
	screen := renderResetPicker(rows, "cancel", 19, 34, 10, false)
	if !strings.Contains(screen, "› Last account") || !strings.Contains(screen, "armed") || strings.Count(screen, "\n") > 9 {
		t.Fatal(screen)
	}
}
