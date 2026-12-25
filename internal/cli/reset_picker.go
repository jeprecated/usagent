package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/jeprecated/usagent/internal/model"
)

func loadResetChoices(ctx context.Context, client *http.Client, origin *url.URL, action string, proxyOnly bool) ([]model.ResetChoice, error) {
	u := *origin
	u.Path = "/v1/reset-once/accounts"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list reset accounts: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errors.New("update the daemon to use the account picker or specify --provider explicitly")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cannot list reset accounts (HTTP %d), specify --account or --provider explicitly", resp.StatusCode)
	}
	var rows []model.ResetChoice
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&rows); err != nil {
		return nil, err
	}
	choices := rows[:0]
	for _, row := range rows {
		if proxyOnly && row.Provider != "cliproxy" || action == "arm" && row.SavedOnly {
			continue
		}
		if row.Provider == "cliproxy" {
			if row.Account == "" || (action == "arm" && row.Binding == "") {
				return nil, errors.New("invalid CLIProxy account in picker response")
			}
		} else if row.Provider != "chatgpt" && row.Provider != "claude-code" {
			return nil, errors.New("invalid provider in picker response")
		}
		row.Label = cleanPickerText(row.Label)
		row.Status = cleanPickerText(row.Status)
		row.Message = cleanPickerText(row.Message)
		choices = append(choices, row)
	}
	if len(choices) == 0 {
		return nil, errors.New("no eligible reset accounts found")
	}
	return choices, nil
}

func cleanPickerText(s string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, s)
}

func pickResetAccount(ctx context.Context, in io.Reader, out io.Writer, action string, choices []model.ResetChoice) (model.ResetChoice, bool, error) {
	var empty model.ResetChoice
	if len(choices) == 1 {
		return choices[0], true, nil
	}
	fd := -1
	if f, ok := in.(*os.File); ok {
		fd = int(f.Fd())
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGHUP, os.Interrupt)
		defer stop()
		old, err := term.MakeRaw(fd)
		if err != nil {
			return empty, false, err
		}
		defer term.Restore(fd, old)
	}
	// The alternate screen keeps the command's final output clean.
	defer fmt.Fprint(out, "\x1b[0m\x1b[?25h\x1b[?1049l")
	if _, err := fmt.Fprint(out, "\x1b[?1049h\x1b[?25l"); err != nil {
		return empty, false, err
	}
	selected := 0
	for {
		width, height, err := term.GetSize(fd)
		if err != nil || width == 0 || height == 0 {
			width, height = 80, 24
		}
		if _, err := io.WriteString(out, renderResetPicker(choices, action, selected, width, height, shouldColor(out))); err != nil {
			return empty, false, err
		}
		key, err := pickerKey(ctx, in, fd)
		if err != nil {
			return empty, false, err
		}
		switch key {
		case 'q', 3, 4, 27:
			return empty, false, nil
		case 'j':
			selected = (selected + 1) % len(choices)
		case 'k':
			selected = (selected + len(choices) - 1) % len(choices)
		case '\r', '\n':
			return choices[selected], true, nil
		}
	}
}

// Polling allows a lone Escape to cancel, without waiting for a second
// keystroke or leaving a reader goroutine attached to the terminal.
func pickerKey(ctx context.Context, in io.Reader, fd int) (byte, error) {
	read := func(escapeSequence bool) (byte, error) {
		var buf [1]byte
		if fd >= 0 {
			timeout := 250
			if escapeSequence {
				timeout = 75
			}
			for {
				if err := ctx.Err(); err != nil {
					return 0, err
				}
				n, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, timeout)
				if err == unix.EINTR {
					continue
				}
				if err != nil {
					return 0, err
				}
				if n > 0 {
					break
				}
				if escapeSequence {
					return 27, nil
				}
			}
		}
		_, err := io.ReadFull(in, buf[:])
		return buf[0], err
	}
	key, err := read(false)
	if err != nil || key != 27 {
		return key, err
	}
	prefix, err := read(true)
	if err != nil || prefix != '[' && prefix != 'O' {
		return 27, nil
	}
	switch direction, _ := read(true); direction {
	case 'A':
		return 'k', nil
	case 'B':
		return 'j', nil
	}
	return 0, nil
}

func renderResetPicker(rows []model.ResetChoice, action string, selected, width, height int, color bool) string {
	var screen strings.Builder
	screen.WriteString("\x1b[H\x1b[2J")
	line := func(text, style string) {
		r := []rune(text)
		if len(r) >= width {
			text = string(r[:max(0, width-2)]) + "…"
		}
		screen.WriteString(colorize(text, style, color) + "\r\n")
	}
	title := map[string]string{"arm": "Arm one reset", "cancel": "Cancel reset", "status": "Reset status"}[action]
	line(fmt.Sprintf("  %s   ·   %d/%d", title, selected+1, len(rows)), ansiBold+ansiCyan)
	compact := width < 66
	cols := min(42, width-54)
	if compact {
		cols = max(8, width-15)
	}
	longest := 16
	for _, row := range rows {
		longest = max(longest, utf8.RuneCountInString(row.Label))
	}
	cols = min(cols, longest)
	rowText := func(marker, name, weekly, credits, expires, status string) string {
		if r := []rune(name); len(r) > cols {
			// Keep the suffix that distinguishes colliding masked names.
			name = string(r[:cols-6]) + "…" + string(r[len(r)-5:])
		}
		if compact {
			return fmt.Sprintf(" %s %-*s  %s", marker, cols, name, status)
		}
		return fmt.Sprintf("  %s %-*s  %9s  %6s  %-12s  %s", marker, cols, name, weekly, credits, expires, status)
	}
	if height >= 10 {
		line("", "")
	}
	line(rowText(" ", "ACCOUNT", "WEEK LEFT", "RESETS", "EXPIRES", "STATUS"), ansiDim)
	hint := rows[selected].Message
	if action == "arm" {
		hint = armPreview(rows[selected], time.Now())
	}
	hints := wrapWords(hint, max(8, width-3))
	if room := max(1, height-7); len(hints) > room {
		hints = hints[:room]
		hints[room-1] += "…"
	}
	count := min(len(rows), max(1, height-6-len(hints)))
	start := min(max(0, selected-count/2), len(rows)-count)
	for i := start; i < start+count; i++ {
		r := rows[i]
		weekly, credits, expires := "—", "—", "—"
		if r.WeeklyRemaining != nil {
			weekly = fmt.Sprintf("%g%%", *r.WeeklyRemaining)
		}
		if r.Resets != nil {
			credits = fmt.Sprint(*r.Resets)
		}
		if r.ResetExpiresAt != nil {
			expires = time.UnixMilli(*r.ResetExpiresAt).Format("Jan _2 15:04")
		}
		status := r.Status
		if r.ZeroOnly {
			status += ", 0% only"
		}
		marker, style := " ", ""
		if i == selected {
			marker, style = "›", ansiBold+ansiCyan
		}
		line(rowText(marker, r.Label, weekly, credits, expires, status), style)
	}
	if height >= 10 {
		line("", "")
	}
	for _, h := range hints {
		line("  "+h, ansiYellow)
	}
	line("  ↑/↓ or j/k   Enter select   Esc/q quit", ansiDim)
	return screen.String()
}

// armPreview says what Enter does and when the reset would then be used. It
// goes by the row's cached hints. The daemon checks live before spending.
func armPreview(r model.ResetChoice, now time.Time) string {
	if r.Status == "unknown" {
		return r.Message
	}
	if r.Status == "armed" && (r.ArmLeadMs == 0 || !r.ZeroOnly) {
		return "Already armed. " + r.Message
	}
	s := model.ResetOnceState{Status: "armed"}
	s.Limit, s.ExpiryLeadMs = r.Limit, r.ArmLeadMs
	s.NoCredit = r.Resets != nil && *r.Resets == 0
	if r.ResetExpiresAt != nil {
		s.CreditExpiresAt = *r.ResetExpiresAt
		if r.ArmLeadMs > 0 {
			s.ExpiryTriggerAt = s.CreditExpiresAt - r.ArmLeadMs
		}
	}
	usable := !s.NoCredit && (s.CreditExpiresAt == 0 || s.CreditExpiresAt > now.UnixMilli())
	if usable && r.Provider == "cliproxy" {
		// CLIProxy accounts are checked as soon as they are armed.
		if r.WeeklyRemaining != nil && *r.WeeklyRemaining <= 0 {
			return "Enter uses one reset right away, because this quota is at 0%."
		}
		if s.ExpiryTriggerAt > 0 && now.UnixMilli() >= s.ExpiryTriggerAt {
			return "Enter uses one reset right away, because it is about to expire."
		}
	}
	text := "Enter arms it. "
	if r.Status == "armed" {
		text = "Armed for 0% only. Enter adds expiry. "
	}
	text += s.Explain(now)
	if r.ArmLeadMs == 0 {
		text += " Add --before-expiry to prevent that."
	}
	return text
}

func wrapWords(text string, width int) []string {
	var lines []string
	for _, word := range strings.Fields(text) {
		if n := len(lines); n > 0 && utf8.RuneCountInString(lines[n-1])+1+utf8.RuneCountInString(word) <= width {
			lines[n-1] += " " + word
		} else {
			lines = append(lines, word)
		}
	}
	return lines
}
