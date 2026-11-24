package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/slipway/internal/builds"
)

const (
	jobRunning   = "running"
	jobSucceeded = "succeeded"
	jobFailed    = "failed"
	jobCanceled  = "canceled"

	// keepFinished is how many finished jobs build_status still answers for.
	keepFinished = 20
	// maxBuildStdout is how much of a build's stdout is kept: its -json
	// answer is a few KiB.
	maxBuildStdout = 1 << 20
	// logTailLines and logTailBytes bound a job's log_tail.
	logTailLines = 40
	logTailBytes = 8 << 10
	// errorLines is how much of the log a failed job's error repeats.
	errorLines = 10
	// maxWaitSeconds keeps build_status under the 60 s some clients give a
	// tool call.
	maxWaitSeconds = 50
)

// configurationRE is an Xcode configuration name: it reaches the child as
// one argv word, and a leading '-' would read as a flag.
var configurationRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _.-]{0,63}$`)

// jobManager runs `slipway build` jobs as child processes for one MCP
// session, and ends every one of them when the session ends.
type jobManager struct {
	exe       string        // the slipway binary each job runs
	server    string        // slipway mcp's -server, passed on when set
	logs      string        // private directory for each job's log
	earlyWait time.Duration // how long build waits for an early failure
	killGrace time.Duration // SIGTERM to SIGKILL
	waitDelay time.Duration // how long a job's stdout may outlive its process

	wg sync.WaitGroup // each job's waiter and each kill's escalation

	mu       sync.Mutex
	seq      int
	jobs     map[string]*job
	finished []string          // ids of finished jobs, oldest first
	building map[string]string // a running job's directory -> its id
	closed   bool
}

type job struct {
	id, dir, key  string
	platform      string
	configuration string
	started       time.Time
	logPath       string
	pid           int
	stdout        *cappedBuffer
	done          chan struct{}

	// Guarded by jobManager.mu.
	state     string
	ended     time.Time
	result    *buildResult
	errText   string
	canceling bool
}

func newJobManager(server string) (*jobManager, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("can't find the slipway binary to run builds with: %w", err)
	}
	logs, err := os.MkdirTemp("", "slipway-mcp-")
	if err != nil {
		return nil, err
	}
	return &jobManager{
		exe: exe, server: server, logs: logs,
		earlyWait: 3 * time.Second, killGrace: 10 * time.Second, waitDelay: 5 * time.Second,
		jobs: map[string]*job{}, building: map[string]string{},
	}, nil
}

type buildIn struct {
	Dir           string `json:"dir" jsonschema:"the app repository, an absolute path: its .slipway.json is found from here, as slipway build -C does"`
	Platform      string `json:"platform,omitempty" jsonschema:"ios or android; may be left out when .slipway.json has one recipe"`
	Configuration string `json:"configuration,omitempty" jsonschema:"iOS only: build this Xcode configuration instead of the recipe's, such as Release"`
	Verify        *bool  `json:"verify,omitempty" jsonschema:"after the upload, fetch the install link with no credential, as a phone does"`
}

type jobIn struct {
	Job string `json:"job" jsonschema:"the job the build tool answered"`
}

type jobStatusIn struct {
	Job         string `json:"job" jsonschema:"the job the build tool answered"`
	WaitSeconds *int   `json:"wait_seconds,omitempty" jsonschema:"wait up to this many seconds (0 to 50) for the job to finish"`
}

// jobOut is a job as build, build_status and build_cancel answer it.
type jobOut struct {
	Job            string       `json:"job"`
	State          string       `json:"state" jsonschema:"running, succeeded, failed or canceled"`
	Dir            string       `json:"dir"`
	Platform       string       `json:"platform,omitempty" jsonschema:"the platform asked for; empty when .slipway.json picks it"`
	Started        string       `json:"started" jsonschema:"when the job started, RFC 3339"`
	ElapsedSeconds float64      `json:"elapsed_seconds"`
	LogTail        string       `json:"log_tail" jsonschema:"the end of the build's output"`
	Result         *buildResult `json:"result,omitempty" jsonschema:"on success: the uploaded build, its links and the project's link"`
	Error          string       `json:"error,omitempty" jsonschema:"on failure: the exit status and the log's last lines"`
}

func addBuildTools(s *mcp.Server, m *jobManager) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "build",
		Description: "Build an app repository's iOS or Android app from its .slipway.json, upload it to slipway serve and answer at once with a job; poll it with build_status. " +
			"It runs slipway build on this Mac, with this process's environment. An upload removes the project's oldest unpinned builds past the server's keep count. " +
			"An early failure (no .slipway.json, the server down, a missing recipe) comes back in this call.",
		InputSchema: withDefaults[buildIn](map[string]any{"verify": true}, func(p map[string]*jsonschema.Schema) {
			p["platform"].Enum = []any{builds.IOS, builds.Android}
		}),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in buildIn) (*mcp.CallToolResult, jobOut, error) {
		verify := in.Verify == nil || *in.Verify
		j, err := m.start(in.Dir, in.Platform, in.Configuration, verify)
		if err != nil {
			return nil, jobOut{}, err
		}
		m.wait(ctx, j, m.earlyWait)
		res, out, err := answer(m.snapshot(j))
		if err == nil && out.State == jobFailed {
			res.IsError = true
		}
		return res, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "build_status",
		Description: "A build job's state: running, succeeded (result holds the build and its links), failed (error says why) or canceled. " +
			"While the job runs, this waits up to wait_seconds for it to finish before answering.",
		InputSchema: withDefaults[jobStatusIn](map[string]any{"wait_seconds": 30}, func(p map[string]*jsonschema.Schema) {
			p["wait_seconds"].Minimum = new(0.0)
			p["wait_seconds"].Maximum = new(float64(maxWaitSeconds))
		}),
		Annotations: readOnlyTool(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in jobStatusIn) (*mcp.CallToolResult, jobOut, error) {
		j, err := m.get(in.Job)
		if err != nil {
			return nil, jobOut{}, err
		}
		wait := 30
		if in.WaitSeconds != nil {
			wait = min(max(*in.WaitSeconds, 0), maxWaitSeconds)
		}
		m.wait(ctx, j, time.Duration(wait)*time.Second)
		return answer(m.snapshot(j))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "build_cancel",
		Description: "Stop a running build job and everything it started, then answer the job. A job that already finished is left as it is.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in jobIn) (*mcp.CallToolResult, jobOut, error) {
		j, err := m.get(in.Job)
		if err != nil {
			return nil, jobOut{}, err
		}
		m.cancel(j)
		m.wait(ctx, j, m.killGrace+2*time.Second)
		return answer(m.snapshot(j))
	})
}

// start validates a build and starts its child: `slipway build` with its
// stdout captured and its stderr in the job's log.
func (m *jobManager) start(dir, platform, configuration string, verify bool) (*job, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("dir %q: want an absolute path to the app repository", dir)
	}
	dir = filepath.Clean(dir)
	if fi, err := os.Stat(dir); err != nil {
		return nil, fmt.Errorf("dir %s: %w", dir, err)
	} else if !fi.IsDir() {
		return nil, fmt.Errorf("dir %s: not a directory", dir)
	}
	// Two builds of one repository share its build output, so a job is
	// keyed by the directory of the .slipway.json it will read, wherever in
	// the repository dir points.
	root := dir
	if cfg, err := builds.FindRepoConfig(dir); err == nil {
		root = filepath.Dir(cfg)
	}
	key, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("dir %s: %w", dir, err)
	}
	if platform != "" && !builds.ValidPlatform(platform) {
		return nil, fmt.Errorf("platform %q: want ios or android", platform)
	}
	if configuration != "" && !configurationRE.MatchString(configuration) {
		return nil, fmt.Errorf("configuration %q: want an Xcode configuration name, such as Release", configuration)
	}

	argv := []string{"build", "-json", "-v", "-C", dir}
	if platform != "" {
		argv = append(argv, platform)
	}
	if configuration != "" {
		argv = append(argv, "-configuration", configuration)
	}
	if !verify {
		argv = append(argv, "-no-verify")
	}
	if m.server != "" {
		argv = append(argv, "-server", m.server)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("slipway mcp is shutting down")
	}
	if id, ok := m.building[key]; ok {
		return nil, fmt.Errorf("job %s is already building %s, and two builds of one repository would share its build output; wait for it with build_status or stop it with build_cancel", id, m.jobs[id].dir)
	}
	m.seq++
	j := &job{
		id: "job-" + strconv.Itoa(m.seq), dir: dir, key: key,
		platform: platform, configuration: configuration,
		started: time.Now(), stdout: &cappedBuffer{max: maxBuildStdout},
		done: make(chan struct{}), state: jobRunning,
	}
	j.logPath = filepath.Join(m.logs, j.id+".log")
	logf, err := os.OpenFile(j.logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(m.exe, argv...)
	// No stdin, and stdout is never this process's: it carries JSON-RPC.
	cmd.Stdin = nil
	cmd.Stdout = j.stdout
	cmd.Stderr = logf
	// Its own process group, so a cancel reaches every step it starts.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = m.waitDelay
	if err := cmd.Start(); err != nil {
		logf.Close()
		os.Remove(j.logPath)
		return nil, fmt.Errorf("start slipway build: %w", err)
	}
	j.pid = cmd.Process.Pid
	m.jobs[j.id] = j
	m.building[key] = j.id
	m.wg.Add(1)
	go m.reap(j, cmd, logf)
	return j, nil
}

// reap waits for a job's child and records how it ended. It is the one
// place a job's final state is set.
func (m *jobManager) reap(j *job, cmd *exec.Cmd, logf *os.File) {
	defer m.wg.Done()
	err := cmd.Wait()
	logf.Close()

	var res *buildResult
	var errText string
	if err == nil {
		var r buildResult
		if perr := json.Unmarshal(bytes.TrimSpace(j.stdout.Bytes()), &r); perr != nil {
			err = fmt.Errorf("slipway build exited 0, but its answer did not parse: %w", perr)
		} else {
			res = &r
		}
	}
	if err != nil {
		errText = failureText(err, j.logPath)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	j.ended = time.Now()
	switch {
	case j.canceling:
		j.state = jobCanceled
	case err != nil:
		j.state, j.errText = jobFailed, errText
	default:
		j.state, j.result = jobSucceeded, res
	}
	delete(m.building, j.key)
	m.finished = append(m.finished, j.id)
	for len(m.finished) > keepFinished {
		old := m.jobs[m.finished[0]]
		delete(m.jobs, old.id)
		os.Remove(old.logPath)
		m.finished = m.finished[1:]
	}
	close(j.done)
}

// failureText is a failed job's error: how the child ended and the end of
// its log, where slipway build writes why.
func failureText(err error, logPath string) string {
	status := err.Error()
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
		status = "slipway build " + ee.ProcessState.String()
	}
	tail := lastLines(readTail(logPath), errorLines)
	if strings.Contains(tail, unreachablePrefix) {
		tail += "\nStart it with `slipway serve`, or name another server with -server in slipway mcp's command, SLIPWAY_SERVER or .slipway.json's server."
	}
	if tail == "" {
		return status
	}
	return status + "\n" + tail
}

// cancel asks a running job to stop: SIGTERM to its process group, then
// SIGKILL once it ends or killGrace passes, so no step outlives it.
func (m *jobManager) cancel(j *job) {
	m.mu.Lock()
	if j.state != jobRunning || j.canceling {
		m.mu.Unlock()
		return
	}
	j.canceling = true
	m.wg.Add(1)
	m.mu.Unlock()

	_ = syscall.Kill(-j.pid, syscall.SIGTERM)
	go func() {
		defer m.wg.Done()
		select {
		case <-j.done:
		case <-time.After(m.killGrace):
		}
		// The group outlives its leader when a step ignored SIGTERM.
		_ = syscall.Kill(-j.pid, syscall.SIGKILL)
	}()
}

// shutdown ends every running job and waits for each to be reaped. The
// session is over: nothing it started may keep running.
func (m *jobManager) shutdown() {
	m.mu.Lock()
	m.closed = true
	var running []*job
	for _, j := range m.jobs {
		if j.state == jobRunning {
			running = append(running, j)
		}
	}
	m.mu.Unlock()
	for _, j := range running {
		m.cancel(j)
	}
	m.wg.Wait()
	os.RemoveAll(m.logs)
}

func (m *jobManager) get(id string) (*job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[id]; ok {
		return j, nil
	}
	return nil, fmt.Errorf("no job %q in this session; jobs end with the session, and only the last %d finished ones are kept", id, keepFinished)
}

// wait returns when the job finishes, d passes or ctx ends.
func (m *jobManager) wait(ctx context.Context, j *job, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-j.done:
	case <-t.C:
	case <-ctx.Done():
	}
}

func (m *jobManager) snapshot(j *job) jobOut {
	m.mu.Lock()
	out := jobOut{
		Job: j.id, State: j.state, Dir: j.dir, Platform: j.platform,
		Started: j.started.Format(time.RFC3339), Result: j.result, Error: j.errText,
	}
	end := j.ended
	m.mu.Unlock()
	if end.IsZero() {
		end = time.Now()
	}
	out.ElapsedSeconds = end.Sub(j.started).Round(100 * time.Millisecond).Seconds()
	out.LogTail = lastLines(readTail(j.logPath), logTailLines)
	return out
}

// readTail is the last logTailBytes of a log, from its first whole line.
func readTail(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	off := max(fi.Size()-logTailBytes, 0)
	buf := make([]byte, fi.Size()-off)
	n, _ := f.ReadAt(buf, off)
	buf = buf[:n]
	if off > 0 {
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			buf = buf[i+1:]
		}
	}
	return strings.ToValidUTF8(string(buf), "")
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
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
	return c.buf.Bytes()
}
