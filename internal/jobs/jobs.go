// Package jobs runs `slipway build` inside `slipway serve`: one build at a
// time per project, the rest queued, each with a log a client can follow.
// A project is a directory holding .slipway.json that serve was started
// with; a job names one of those directories and nothing else, so a
// client picks what to build, never which commands run.
package jobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/slipway/internal/builds"
)

// A job's states. Queued and Running are live; the rest are final.
const (
	Queued    = "queued"
	Running   = "running"
	Succeeded = "succeeded"
	Failed    = "failed"
	Canceled  = "canceled"
)

const (
	// DefaultKeep is how many finished jobs are kept, logs included.
	DefaultKeep = 50
	// logTailLines and logTailBytes bound a job's logTail.
	logTailLines = 40
	logTailBytes = 8 << 10
	// errorLines is how much of the log a failed job's error repeats.
	errorLines = 10
	// maxQueued bounds the jobs waiting across every project.
	maxQueued = 64
)

// ConfigurationRE is an Xcode configuration name: it reaches the build as
// one argv word, and a leading '-' would read as a flag.
var ConfigurationRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _.-]{0,63}$`)

// refRE is a ref as a request may name it: a branch, a tag or a commit,
// with the suffixes git reads (^, ~, @{u}). No leading '-', no space.
var refRE = regexp.MustCompile(`^[A-Za-z0-9_./@{}^~+][A-Za-z0-9_./@{}^~+-]{0,199}$`)

// Request is POST /api/jobs.
type Request struct {
	// Project is the directory holding the app's .slipway.json, one of the
	// projects serve was started with.
	Project string `json:"project"`
	// Ref is a branch, tag or commit to build in a temporary worktree.
	// Empty builds the project's working tree as it is.
	Ref string `json:"ref,omitempty"`
	// Platform is ios or android; empty when .slipway.json has one recipe.
	Platform string `json:"platform,omitempty"`
	// Configuration is an Xcode configuration that replaces the recipe's.
	// iOS only.
	Configuration string `json:"configuration,omitempty"`
	// Verify fetches the install link after the upload, as a phone does.
	// Nil means true.
	Verify *bool `json:"verify,omitempty"`
}

// Spec is one build as a Builder runs it.
type Spec struct {
	// Dir is where the build looks for .slipway.json: the project, or its
	// place in a worktree checked out at the job's ref.
	Dir           string
	Platform      string
	Configuration string
	Verify        bool
}

// Builder runs one build. It writes progress to log and answers the
// build's result, a JSON object. It must return soon after ctx ends.
type Builder interface {
	Build(ctx context.Context, s Spec, log io.Writer) (json.RawMessage, error)
}

// Info is a job as the API answers it.
type Info struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Project string `json:"project"`
	Ref     string `json:"ref,omitempty"`
	// Commit is the full commit Ref named when the job was made.
	Commit        string     `json:"commit,omitempty"`
	Platform      string     `json:"platform,omitempty"`
	Configuration string     `json:"configuration,omitempty"`
	Verify        bool       `json:"verify"`
	Created       time.Time  `json:"created"`
	Started       *time.Time `json:"started,omitempty"`
	Ended         *time.Time `json:"ended,omitempty"`
	// ElapsedSeconds is how long the job has run, or ran: queued time is
	// not counted.
	ElapsedSeconds float64 `json:"elapsedSeconds"`
	// Canceling is set once a cancel was asked for and the build is still
	// stopping.
	Canceling bool `json:"canceling,omitempty"`
	// Result is what the build answered on success: the uploaded build,
	// its links and the project's link.
	Result json.RawMessage `json:"result,omitempty"`
	// Error is why a failed job failed: how the build ended and the log's
	// last lines.
	Error string `json:"error,omitempty"`
	// LogTail is the end of the log. Only a single job's answer has it.
	LogTail string `json:"logTail,omitempty"`
}

// Final reports whether state is one a job ends in.
func Final(state string) bool {
	return state == Succeeded || state == Failed || state == Canceled
}

// Error is a request the runner refused, with the HTTP status that says
// why.
type Error struct {
	Status int
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

func refuse(status int, format string, args ...any) error {
	return &Error{Status: status, Msg: fmt.Sprintf(format, args...)}
}

// Config is what a Runner runs with.
type Config struct {
	// Projects are the directories builds may run in, each holding a
	// .slipway.json. Empty: every job is refused.
	Projects []string
	// LogDir holds each job's log. It is made if missing.
	LogDir string
	// WorktreeDir holds the worktrees jobs with a ref build in, each
	// removed when its job ends.
	WorktreeDir string
	Builder     Builder
	// Keep is how many finished jobs are kept. 0 means DefaultKeep.
	Keep int
	// Git is the git binary. Empty means "git".
	Git  string
	Logf func(format string, args ...any)
	// OnFinish, if set, is called with each job that started, once it has
	// ended: succeeded, failed, or canceled while it ran. It runs in a
	// goroutine of its own, after the runner has let go of its lock, so
	// it may take its time and call back into the runner.
	OnFinish func(Info)
}

type job struct {
	id, project      string
	ref, commit      string
	platform, config string
	verify           bool
	created          time.Time
	logPath          string
	done             chan struct{}
	cancel           context.CancelFunc

	// Guarded by Runner.mu.
	state     string
	started   time.Time
	ended     time.Time
	canceling bool
	result    json.RawMessage
	errText   string
}

// Runner queues and runs jobs.
type Runner struct {
	projects map[string]bool
	logDir   string
	wtDir    string
	builder  Builder
	keep     int
	git      string
	logf     func(string, ...any)
	onFinish func(Info)

	wg sync.WaitGroup

	mu      sync.Mutex
	jobs    map[string]*job
	order   []string          // every kept job, oldest first
	queues  map[string][]*job // a project's queued jobs, oldest first
	running map[string]*job   // a project's running job
	closed  bool
	changed chan struct{} // closed and replaced on every change
}

// New checks cfg and returns its Runner. A project that holds no
// .slipway.json is an error: serve should not start with a typo in it.
func New(cfg Config) (*Runner, error) {
	if cfg.Builder == nil {
		return nil, errors.New("jobs: a builder is required")
	}
	if cfg.LogDir == "" || cfg.WorktreeDir == "" {
		return nil, errors.New("jobs: a log directory and a worktree directory are required")
	}
	r := &Runner{
		projects: map[string]bool{}, logDir: cfg.LogDir, wtDir: cfg.WorktreeDir,
		builder: cfg.Builder, keep: cfg.Keep, git: cfg.Git, logf: cfg.Logf, onFinish: cfg.OnFinish,
		jobs: map[string]*job{}, queues: map[string][]*job{}, running: map[string]*job{},
		changed: make(chan struct{}),
	}
	if r.keep <= 0 {
		r.keep = DefaultKeep
	}
	if r.git == "" {
		r.git = "git"
	}
	if r.logf == nil {
		r.logf = func(string, ...any) {}
	}
	for _, p := range cfg.Projects {
		c, err := canonical(p)
		if err != nil {
			return nil, fmt.Errorf("project %s: %w", p, err)
		}
		if fi, err := os.Stat(filepath.Join(c, builds.ConfigFile)); err != nil || !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("project %s: no %s in it; name the directory that holds it", p, builds.ConfigFile)
		}
		r.projects[c] = true
	}
	// Logs and worktrees from an earlier run belong to jobs that no longer
	// exist. The log directory is the runner's own; in the worktree
	// directory only what a job made is removed.
	if err := os.RemoveAll(r.logDir); err != nil {
		return nil, err
	}
	for _, d := range []string{r.logDir, r.wtDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	entries, err := os.ReadDir(r.wtDir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() && idRE.MatchString(e.Name()) {
			if err := os.RemoveAll(filepath.Join(r.wtDir, e.Name())); err != nil {
				return nil, err
			}
		}
	}
	// A serve that was killed leaves worktrees registered in each repo;
	// prune forgets the ones whose directories are now gone.
	for p := range r.projects {
		if top, err := r.gitTop(context.Background(), p); err == nil {
			_ = exec.Command(r.git, "-C", top, "worktree", "prune").Run()
		}
	}
	return r, nil
}

// canonical is p as an absolute path with every symlink resolved, so two
// spellings of one directory compare equal and a symlink cannot point an
// allowed name somewhere else.
func canonical(p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", errors.New("want an absolute path")
	}
	c, err := filepath.EvalSymlinks(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(c)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", errors.New("not a directory")
	}
	return c, nil
}

// Projects lists the projects builds may run in, sorted.
func (r *Runner) Projects() []string {
	return slices.Sorted(maps.Keys(r.projects))
}

// Changed is closed on the next change to any job: a cue to look again.
func (r *Runner) Changed() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.changed
}

// notifyLocked wakes everyone waiting on Changed. Caller holds mu.
func (r *Runner) notifyLocked() {
	close(r.changed)
	r.changed = make(chan struct{})
}

// Submit checks req and queues its job, starting it at once when nothing
// else builds the same project.
func (r *Runner) Submit(req Request) (Info, error) {
	if req.Project == "" {
		return Info{}, refuse(http.StatusBadRequest, "project: required, the directory holding the app's %s", builds.ConfigFile)
	}
	if req.Platform != "" && !builds.ValidPlatform(req.Platform) {
		return Info{}, refuse(http.StatusBadRequest, "platform %q: want ios or android", req.Platform)
	}
	if req.Configuration != "" && !ConfigurationRE.MatchString(req.Configuration) {
		return Info{}, refuse(http.StatusBadRequest, "configuration %q: want an Xcode configuration name, such as Release", req.Configuration)
	}
	if req.Configuration != "" && req.Platform == builds.Android {
		return Info{}, refuse(http.StatusBadRequest, "configuration: iOS only; an Android recipe names its variant in its steps")
	}
	if req.Ref != "" && (!refRE.MatchString(req.Ref) || strings.Contains(req.Ref, "..")) {
		return Info{}, refuse(http.StatusBadRequest, "ref %q: want a branch, tag or commit", req.Ref)
	}
	project, err := canonical(req.Project)
	if err != nil || !r.projects[project] {
		return Info{}, refuse(http.StatusForbidden, "project %q is not one this server builds; start slipway serve with -project for the directory holding its %s", req.Project, builds.ConfigFile)
	}
	var commit string
	if req.Ref != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if commit, err = r.resolve(ctx, project, req.Ref); err != nil {
			return Info{}, refuse(http.StatusBadRequest, "ref %q: %v", req.Ref, err)
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return Info{}, refuse(http.StatusServiceUnavailable, "slipway serve is shutting down")
	}
	queued := 0
	for _, q := range r.queues {
		queued += len(q)
	}
	if queued >= maxQueued {
		return Info{}, refuse(http.StatusTooManyRequests, "%d jobs are already queued; wait for some to finish", queued)
	}
	id := newID()
	j := &job{
		id: id, project: project, ref: req.Ref, commit: commit,
		platform: req.Platform, config: req.Configuration,
		verify: req.Verify == nil || *req.Verify, created: time.Now(),
		logPath: filepath.Join(r.logDir, id+".log"), done: make(chan struct{}),
		state: Queued,
	}
	f, err := os.OpenFile(j.logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return Info{}, err
	}
	f.Close()
	r.jobs[id] = j
	r.order = append(r.order, id)
	r.queues[project] = append(r.queues[project], j)
	r.startNextLocked(project)
	r.notifyLocked()
	return r.infoLocked(j), nil
}

// idRE is a job ID: newID's form, and the only names the runner removes
// from its worktree directory.
var idRE = regexp.MustCompile(`^j[a-z2-7]{16}$`)

func newID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return "j" + strings.ToLower(base32.StdEncoding.EncodeToString(b))
}

// startNextLocked starts project's oldest queued job when nothing builds
// it. Caller holds mu.
func (r *Runner) startNextLocked(project string) {
	if r.running[project] != nil || r.closed {
		return
	}
	q := r.queues[project]
	if len(q) == 0 {
		delete(r.queues, project)
		return
	}
	j := q[0]
	r.queues[project] = q[1:]
	if len(r.queues[project]) == 0 {
		delete(r.queues, project)
	}
	ctx, cancel := context.WithCancel(context.Background())
	j.cancel = cancel
	j.state, j.started = Running, time.Now()
	r.running[project] = j
	r.wg.Add(1)
	go r.run(ctx, j)
}

// run builds one job, in a worktree at its commit when it has one, and
// records how it ended.
func (r *Runner) run(ctx context.Context, j *job) {
	defer r.wg.Done()
	defer j.cancel()
	log, err := os.OpenFile(j.logPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		r.finish(j, nil, err)
		return
	}
	defer log.Close()

	dir := j.project
	if j.commit != "" {
		wt, rel, cleanup, err := r.checkout(ctx, j, log)
		if err != nil {
			fmt.Fprintf(log, "slipway: %v\n", err)
			r.finish(j, nil, err)
			return
		}
		defer cleanup()
		dir = filepath.Join(wt, rel)
	}
	res, err := r.builder.Build(ctx, Spec{Dir: dir, Platform: j.platform, Configuration: j.config, Verify: j.verify}, log)
	if err == nil && !isObject(res) {
		err = errors.New("the build answered no result")
	}
	r.finish(j, res, err)
}

func isObject(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return false
	}
	return json.Valid(raw)
}

// finish records how j ended, starts the next job in its project and drops
// the oldest finished jobs past keep. It is the one place a job ends.
func (r *Runner) finish(j *job, res json.RawMessage, err error) {
	errText := ""
	if err != nil {
		errText = err.Error()
		if tail := lastLines(readTail(j.logPath), errorLines); tail != "" {
			errText += "\n" + tail
		}
	}
	r.mu.Lock()
	j.ended = time.Now()
	switch {
	case j.canceling:
		j.state = Canceled
	case err != nil:
		j.state, j.errText = Failed, errText
	default:
		j.state, j.result = Succeeded, res
	}
	// Taken before trimLocked, which may drop j.
	info := r.infoLocked(j)
	delete(r.running, j.project)
	r.startNextLocked(j.project)
	close(j.done)
	r.trimLocked()
	r.notifyLocked()
	r.mu.Unlock()
	if r.onFinish != nil {
		go r.onFinish(info)
	}
}

// trimLocked drops the oldest finished jobs past keep. Caller holds mu.
func (r *Runner) trimLocked() {
	finished := 0
	for _, id := range r.order {
		if Final(r.jobs[id].state) {
			finished++
		}
	}
	kept := r.order[:0]
	for _, id := range r.order {
		j := r.jobs[id]
		if finished > r.keep && Final(j.state) {
			finished--
			delete(r.jobs, id)
			os.Remove(j.logPath)
			continue
		}
		kept = append(kept, id)
	}
	r.order = kept
}

// Cancel stops a job: a queued one never starts, a running one gets its
// build stopped. A finished job is left as it is. ok is false for an
// unknown job.
func (r *Runner) Cancel(id string) (Info, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.jobs[id]
	if !ok {
		return Info{}, false
	}
	r.cancelLocked(j)
	return r.infoLocked(j), true
}

// cancelLocked cancels j. Caller holds mu.
func (r *Runner) cancelLocked(j *job) {
	switch j.state {
	case Queued:
		q := r.queues[j.project]
		for i, qj := range q {
			if qj == j {
				r.queues[j.project] = append(q[:i:i], q[i+1:]...)
				break
			}
		}
		if len(r.queues[j.project]) == 0 {
			delete(r.queues, j.project)
		}
		j.state, j.ended = Canceled, time.Now()
		close(j.done)
		r.trimLocked()
		r.notifyLocked()
	case Running:
		if !j.canceling {
			j.canceling = true
			j.cancel()
			r.notifyLocked()
		}
	}
}

// Shutdown refuses new jobs, cancels every queued and running one and
// waits for each build to end.
func (r *Runner) Shutdown() {
	r.mu.Lock()
	r.closed = true
	var live []*job
	for _, id := range r.order {
		if j := r.jobs[id]; !Final(j.state) {
			live = append(live, j)
		}
	}
	for _, j := range live {
		r.cancelLocked(j)
	}
	r.mu.Unlock()
	r.wg.Wait()
}

// Get is one job, with the end of its log.
func (r *Runner) Get(id string) (Info, bool) {
	info, ok := r.Status(id)
	if ok {
		if path, ok := r.LogPath(id); ok {
			info.LogTail = lastLines(readTail(path), logTailLines)
		}
	}
	return info, ok
}

// Status is one job without its log.
func (r *Runner) Status(id string) (Info, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.jobs[id]
	if !ok {
		return Info{}, false
	}
	return r.infoLocked(j), true
}

// List is every kept job, newest first.
func (r *Runner) List() []Info {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Info, 0, len(r.order))
	for i := len(r.order) - 1; i >= 0; i-- {
		out = append(out, r.infoLocked(r.jobs[r.order[i]]))
	}
	return out
}

// Done is closed when the job ends. ok is false for an unknown job.
func (r *Runner) Done(id string) (<-chan struct{}, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.jobs[id]
	if !ok {
		return nil, false
	}
	return j.done, true
}

// LogPath is the job's log file, which grows while the job runs.
func (r *Runner) LogPath(id string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.jobs[id]
	if !ok {
		return "", false
	}
	return j.logPath, true
}

// Wait returns when the job ends, d passes or ctx ends.
func (r *Runner) Wait(ctx context.Context, id string, d time.Duration) {
	done, ok := r.Done(id)
	if !ok || d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	case <-ctx.Done():
	}
}

func (r *Runner) infoLocked(j *job) Info {
	info := Info{
		ID: j.id, State: j.state, Project: j.project, Ref: j.ref, Commit: j.commit,
		Platform: j.platform, Configuration: j.config, Verify: j.verify,
		// Times are UTC, as a build's are. Elapsed time is measured on the
		// originals, which keep the monotonic clock that UTC drops.
		Created: j.created.UTC(), Canceling: j.canceling && !Final(j.state),
		Result: j.result, Error: j.errText,
	}
	if !j.started.IsZero() {
		t := j.started.UTC()
		info.Started = &t
		end := j.ended
		if end.IsZero() {
			end = time.Now()
		}
		info.ElapsedSeconds = end.Sub(j.started).Round(100 * time.Millisecond).Seconds()
	}
	if !j.ended.IsZero() {
		t := j.ended.UTC()
		info.Ended = &t
	}
	return info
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
