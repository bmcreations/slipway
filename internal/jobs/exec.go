package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// maxBuildStdout is how much of a build's stdout is kept: its -json answer
// is a few KiB.
const maxBuildStdout = 1 << 20

// ExecBuilder runs each build as `slipway build -json -v`, the command a
// person runs, with its stdout captured as the answer and its stderr in
// the job's log.
type ExecBuilder struct {
	// Exe is the slipway binary.
	Exe string
	// Server is the API the build uploads to. It is always passed as
	// -server, so neither the repository's .slipway.json nor
	// SLIPWAY_SERVER can send the build elsewhere.
	Server string
	// KillGrace is SIGTERM to SIGKILL. 0 means 10 s.
	KillGrace time.Duration
	// WaitDelay is how long the build's stdout may outlive its process.
	// 0 means 5 s.
	WaitDelay time.Duration
}

// Args is the argv after the binary for s.
func (b *ExecBuilder) Args(s Spec) []string {
	argv := []string{"build", "-json", "-v", "-C", s.Dir}
	if s.Platform != "" {
		argv = append(argv, s.Platform)
	}
	if s.Configuration != "" {
		argv = append(argv, "-configuration", s.Configuration)
	}
	if !s.Verify {
		argv = append(argv, "-no-verify")
	}
	return append(argv, "-server", b.Server)
}

// Build runs the build in its own process group, so a cancel reaches every
// step it starts: SIGTERM to the group, then SIGKILL once the build ends
// or KillGrace passes, since the group can outlive its leader.
func (b *ExecBuilder) Build(ctx context.Context, s Spec, log io.Writer) (json.RawMessage, error) {
	grace, delay := b.KillGrace, b.WaitDelay
	if grace <= 0 {
		grace = 10 * time.Second
	}
	if delay <= 0 {
		delay = 5 * time.Second
	}
	stdout := &cappedBuffer{max: maxBuildStdout}
	cmd := exec.Command(b.Exe, b.Args(s)...)
	cmd.Env = childEnv()
	cmd.Stdin = nil
	cmd.Stdout = stdout
	cmd.Stderr = log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = delay
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start slipway build: %w", err)
	}
	pid := cmd.Process.Pid
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()

	var err error
	select {
	case err = <-waited:
	case <-ctx.Done():
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		t := time.NewTimer(grace)
		select {
		case <-waited:
		case <-t.C:
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			<-waited
		}
		t.Stop()
		// The group outlives its leader when a step ignored SIGTERM.
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		return nil, ctx.Err()
	}
	if err != nil {
		if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
			return nil, fmt.Errorf("slipway build %s", ee.ProcessState)
		}
		return nil, err
	}
	raw := bytes.TrimSpace(stdout.Bytes())
	if !isObject(raw) {
		return nil, errors.New("slipway build exited 0, but its answer is not a JSON object")
	}
	return json.RawMessage(raw), nil
}

// cappedBuffer keeps the first max bytes written to it and drops the rest.
// It never fails a write: a writer that failed would stop the copy from
// the child's stdout, and the child would block on a full pipe.
type cappedBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if room := c.max - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func (c *cappedBuffer) Bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf.Bytes()...)
}

// childEnv is shared by build commands and Git, which can run repository hooks.
func childEnv() []string {
	env := os.Environ()
	out := env[:0]
	for _, v := range env {
		if !strings.HasPrefix(v, "LOUPE_") && !strings.HasPrefix(v, "SLIPWAY_NTFY_TOKEN=") {
			out = append(out, v)
		}
	}
	return out
}
