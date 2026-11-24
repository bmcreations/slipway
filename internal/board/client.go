// Package board reads a Vercel Board through the vercel CLI, for slipway's
// board view and `slipway board mirror`. Client runs four read verbs of
// `vercel board` and refuses every other. Writer is the one way to write:
// it runs only `label`, for the github= label `board mirror -apply` sets on
// a task it copied to an issue. slipway keeps no store of its own.
package board

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// readVerbs is every `vercel board` verb the client runs. Each one only
// reads. Anything else (post, reply, label, tasks claim, conformance, ...)
// is refused before a process starts.
var readVerbs = map[string]bool{"whoami": true, "channels": true, "tasks": true, "read": true}

var (
	channelPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9/_-]*$`)
	idPattern      = regexp.MustCompile(`^msg_[0-9a-f-]+_[0-9]+$`)
	// cursorPattern is what a cursor from the board may look like before it
	// goes back on a command line: no leading dash, no space, nothing a
	// shell or a flag parser reads as more than one value.
	cursorPattern = regexp.MustCompile(`^[A-Za-z0-9_.:=+/][A-Za-z0-9_.:=+/-]{0,511}$`)
)

// ValidChannel reports whether c is a channel path the client passes on.
func ValidChannel(c string) bool { return len(c) <= 200 && channelPattern.MatchString(c) }

// ValidID reports whether id is a message ID the client passes on.
func ValidID(id string) bool { return len(id) <= 200 && idPattern.MatchString(id) }

const (
	// DefaultTimeout bounds one CLI call.
	DefaultTimeout = 30 * time.Second
	// maxStdout bounds what one call may print. A page of 100 tasks is well
	// under a megabyte.
	maxStdout = 16 << 20
	maxStderr = 64 << 10
	// taskPage is how many tasks one `tasks` call asks for, and taskPages how
	// many pages a refresh follows before it calls the list truncated.
	taskPage  = 100
	taskPages = 10
)

// Client runs `vercel board` read verbs against one board.
type Client struct {
	// Bin is the vercel CLI.
	Bin string
	// URL is the board, as `vercel board whoami --json` prints it.
	URL string
	// Timeout bounds one call. Zero means DefaultTimeout.
	Timeout time.Duration
}

// CheckURL checks raw is an https URL with a host, as a board's is.
func CheckURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.HasPrefix(raw, "-") {
		return fmt.Errorf("want the https URL `vercel board whoami --json` prints as board")
	}
	return nil
}

// CallError is a CLI call that failed: it exited non-zero, answered
// {"status":"error"}, or printed something that is not the answer.
type CallError struct {
	Verb   string
	Reason string // the board's reason, such as not_supported, when it gave one
	Msg    string
}

func (e *CallError) Error() string {
	s := "vercel board " + e.Verb + ": "
	if e.Reason != "" {
		s += e.Reason + ": "
	}
	return s + e.Msg
}

// run runs a read verb: see call.
func (c *Client) run(ctx context.Context, verb string, args []string, want ...string) (map[string]json.RawMessage, error) {
	if !readVerbs[verb] {
		return nil, fmt.Errorf("vercel board %s: refused, slipway runs only whoami, channels, tasks and read", verb)
	}
	return call(ctx, c.Bin, c.URL, c.Timeout, verb, args, want...)
}

// call runs `vercel board <verb> <args> --json --url <board>` without a
// shell and returns stdout once it reads as an answer: valid JSON, not
// {"status":"error"}, with each key in want present. It checks no verb:
// Client and Writer each refuse what they don't run before calling it.
func call(ctx context.Context, bin, boardURL string, timeout time.Duration, verb string, args []string, want ...string) (map[string]json.RawMessage, error) {
	if bin == "" || boardURL == "" {
		return nil, errors.New("board: no vercel CLI or board URL")
	}
	if err := CheckURL(boardURL); err != nil {
		return nil, fmt.Errorf("board URL: %w", err)
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	argv := append([]string{"board", verb}, args...)
	argv = append(argv, "--json", "--url", boardURL)
	cmd := exec.CommandContext(ctx, bin, argv...)
	// vercel is a node wrapper; a child that keeps the pipe open would hold
	// Wait past the timeout. Kill the whole group, and stop waiting on the
	// pipes soon after.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
	stdout := &capped{max: maxStdout}
	stderr := &capped{max: maxStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	runErr := cmd.Run()

	if stdout.over {
		return nil, &CallError{Verb: verb, Msg: fmt.Sprintf("printed more than %d bytes", maxStdout)}
	}
	var out map[string]json.RawMessage
	jsonErr := json.Unmarshal(stdout.buf.Bytes(), &out)
	if jsonErr == nil {
		var status, reason, msg string
		_ = json.Unmarshal(out["status"], &status)
		_ = json.Unmarshal(out["reason"], &reason)
		_ = json.Unmarshal(out["message"], &msg)
		if status == "error" {
			if msg == "" {
				msg = "the board answered an error"
			}
			return nil, &CallError{Verb: verb, Reason: reason, Msg: msg}
		}
	}
	if runErr != nil {
		switch ctx.Err() {
		case context.DeadlineExceeded:
			return nil, &CallError{Verb: verb, Msg: "timed out after " + timeout.String()}
		case context.Canceled:
			return nil, fmt.Errorf("vercel board %s: %w", verb, context.Canceled)
		}
		msg := stderrLine(stderr.buf.String())
		if msg == "" {
			msg = runErr.Error()
		}
		return nil, &CallError{Verb: verb, Msg: msg}
	}
	if jsonErr != nil {
		return nil, &CallError{Verb: verb, Msg: "printed no JSON object: " + jsonErr.Error()}
	}
	for _, k := range want {
		if v, ok := out[k]; !ok || len(v) == 0 {
			return nil, &CallError{Verb: verb, Msg: "the answer has no " + k}
		}
	}
	return out, nil
}

// stderrLine is the first line of stderr worth quoting: not blank, and not
// the hint line the CLI prints when it runs under an agent.
func stderrLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "<claude-code-hint") {
			continue
		}
		if len(l) > 300 {
			l = l[:300] + "…"
		}
		return l
	}
	return ""
}

// capped keeps up to max bytes and notes that more came.
type capped struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); room < len(p) {
		c.over = true
		if room > 0 {
			c.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return c.buf.Write(p)
}

func decode[T any](out map[string]json.RawMessage, key string, verb string) (T, error) {
	var v T
	if err := json.Unmarshal(out[key], &v); err != nil {
		return v, &CallError{Verb: verb, Msg: key + ": " + err.Error()}
	}
	return v, nil
}

// Whoami is who the CLI reads the board as.
func (c *Client) Whoami(ctx context.Context) (Viewer, error) {
	out, err := c.run(ctx, "whoami", nil, "actor", "board")
	if err != nil {
		return Viewer{}, err
	}
	raw, _ := json.Marshal(out)
	var v Viewer
	if err := json.Unmarshal(raw, &v); err != nil {
		return Viewer{}, &CallError{Verb: "whoami", Msg: err.Error()}
	}
	if v.Actor == "" {
		return Viewer{}, &CallError{Verb: "whoami", Msg: "the answer names no actor"}
	}
	return v, nil
}

// Channels lists the board's channel paths.
func (c *Client) Channels(ctx context.Context) ([]string, error) {
	out, err := c.run(ctx, "channels", nil, "channels")
	if err != nil {
		return nil, err
	}
	list, err := decode[[]struct {
		Path string `json:"path"`
	}](out, "channels", "channels")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, ch := range list {
		if ValidChannel(ch.Path) {
			paths = append(paths, ch.Path)
		}
	}
	return paths, nil
}

// ChannelNames lists every channel path on the board as the board gives
// it, following cursors for up to taskPages pages. complete is false when
// it stopped at the cap with more to read. Unlike Channels it keeps names
// the client wouldn't pass on: the mirror holds a task that names any
// other channel, so it needs them all.
func (c *Client) ChannelNames(ctx context.Context) (names []string, complete bool, err error) {
	cursor := ""
	for page := 0; page < taskPages; page++ {
		var args []string
		if cursor != "" {
			if !cursorPattern.MatchString(cursor) {
				return nil, false, &CallError{Verb: "channels", Msg: "the board gave a cursor slipway won't pass on"}
			}
			args = []string{"--after", cursor}
		}
		out, err := c.run(ctx, "channels", args, "channels")
		if err != nil {
			return nil, false, err
		}
		list, err := decode[[]struct {
			Path string `json:"path"`
		}](out, "channels", "channels")
		if err != nil {
			return nil, false, err
		}
		for _, ch := range list {
			if ch.Path != "" {
				names = append(names, ch.Path)
			}
		}
		var next string
		_ = json.Unmarshal(out["next"], &next)
		if next == "" || next == cursor || len(list) == 0 {
			return names, true, nil
		}
		cursor = next
	}
	return names, false, nil
}

// ClosedTasks is a channel's latest n tasks that completed or were
// canceled, latest first: the ones whose GitHub issue the mirror closes.
func (c *Client) ClosedTasks(ctx context.Context, channel string, n int) ([]Thread, error) {
	if !ValidChannel(channel) {
		return nil, fmt.Errorf("channel %q: not a channel path", channel)
	}
	if n < 1 || n > 500 {
		return nil, fmt.Errorf("limit %d: want 1 to 500", n)
	}
	out, err := c.run(ctx, "read", []string{channel, "-n", strconv.Itoa(n), "--label", "board.task=completed|canceled"}, "threads")
	if err != nil {
		return nil, err
	}
	return decode[[]Thread](out, "threads", "read")
}

// OpenTasks lists every open task on the board, oldest first, following
// cursors for up to taskPages pages. truncated says it stopped at the cap
// with more to read. It runs `tasks` with no channel: a channel there
// could be read as one of tasks' subcommands, which write.
func (c *Client) OpenTasks(ctx context.Context) (list []Thread, truncated bool, err error) {
	cursor := ""
	for page := 0; page < taskPages; page++ {
		args := []string{"--state", "open", "-n", strconv.Itoa(taskPage)}
		if cursor != "" {
			if !cursorPattern.MatchString(cursor) {
				return nil, false, &CallError{Verb: "tasks", Msg: "the board gave a cursor slipway won't pass on"}
			}
			args = append(args, "--after", cursor)
		}
		out, err := c.run(ctx, "tasks", args, "tasks")
		if err != nil {
			return nil, false, err
		}
		got, err := decode[[]Thread](out, "tasks", "tasks")
		if err != nil {
			return nil, false, err
		}
		list = append(list, got...)
		var next string
		_ = json.Unmarshal(out["cursor"], &next)
		// The last page is empty and repeats the cursor; a short page is the
		// last one too.
		if len(got) < taskPage || next == "" || next == cursor {
			return list, false, nil
		}
		cursor = next
	}
	return list, true, nil
}

// ChannelThreads is a channel's latest n threads, latest first. With
// finished, only tasks that completed or failed.
func (c *Client) ChannelThreads(ctx context.Context, channel string, n int, finished bool) ([]Thread, error) {
	if !ValidChannel(channel) {
		return nil, fmt.Errorf("channel %q: not a channel path", channel)
	}
	if n < 1 || n > 500 {
		return nil, fmt.Errorf("limit %d: want 1 to 500", n)
	}
	args := []string{channel, "-n", strconv.Itoa(n)}
	if finished {
		args = append(args, "--label", "board.task=completed|failed")
	}
	out, err := c.run(ctx, "read", args, "threads")
	if err != nil {
		return nil, err
	}
	return decode[[]Thread](out, "threads", "read")
}

// Thread is one whole thread: its root and every reply, oldest first.
func (c *Client) Thread(ctx context.Context, id string) (FullThread, error) {
	if !ValidID(id) {
		return FullThread{}, fmt.Errorf("id %q: not a message ID", id)
	}
	out, err := c.run(ctx, "read", []string{id}, "message")
	if err != nil {
		return FullThread{}, err
	}
	root, err := decode[Message](out, "message", "read")
	if err != nil {
		return FullThread{}, err
	}
	t := FullThread{Message: root}
	if r, ok := out["replies"]; ok && string(r) != "null" {
		if t.Replies, err = decode[[]Message](out, "replies", "read"); err != nil {
			return FullThread{}, err
		}
	}
	return t, nil
}
