package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/slipway/internal/builds"
)

// fakeBuilder is a build the test ends: each Build reports its spec on
// started, then waits for an answer on release or for its context.
type fakeBuilder struct {
	started chan Spec
	release chan answer
}

type answer struct {
	raw json.RawMessage
	err error
}

func newFake() *fakeBuilder {
	return &fakeBuilder{started: make(chan Spec, 16), release: make(chan answer)}
}

func (f *fakeBuilder) Build(ctx context.Context, s Spec, log io.Writer) (json.RawMessage, error) {
	fmt.Fprintf(log, "building %s\n", s.Dir)
	f.started <- s
	select {
	case a := <-f.release:
		fmt.Fprintln(log, "built")
		return a.raw, a.err
	case <-ctx.Done():
		fmt.Fprintln(log, "stopped")
		return nil, ctx.Err()
	}
}

func (f *fakeBuilder) nextStart(t *testing.T) Spec {
	t.Helper()
	select {
	case s := <-f.started:
		return s
	case <-time.After(10 * time.Second):
		t.Fatal("no build started")
		return Spec{}
	}
}

func (f *fakeBuilder) noStart(t *testing.T) {
	t.Helper()
	select {
	case s := <-f.started:
		t.Fatalf("a build started: %+v", s)
	case <-time.After(100 * time.Millisecond):
	}
}

// project is a directory holding a .slipway.json.
func project(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, builds.ConfigFile), []byte(`{"version": 1, "name": "example", "android": {"steps": [["true"]], "apk": "app.apk"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newRunner(t *testing.T, b Builder, keep int, projects ...string) *Runner {
	t.Helper()
	dir := t.TempDir()
	r, err := New(Config{
		Projects: projects, LogDir: filepath.Join(dir, "logs"), WorktreeDir: filepath.Join(dir, "wt"),
		Builder: b, Keep: keep,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Shutdown)
	return r
}

func waitFinal(t *testing.T, r *Runner, id string) Info {
	t.Helper()
	r.Wait(context.Background(), id, 10*time.Second)
	info, _ := r.Get(id)
	if !Final(info.State) {
		t.Fatalf("job %s is still %s", id, info.State)
	}
	return info
}

func TestNewRefusesAProjectWithoutConfig(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{dir, "relative", filepath.Join(dir, "missing")} {
		_, err := New(Config{Projects: []string{p}, LogDir: filepath.Join(dir, "l"), WorktreeDir: filepath.Join(dir, "w"), Builder: newFake()})
		if err == nil {
			t.Errorf("project %q was accepted", p)
		}
	}
}

func TestOneBuildAtATimePerProject(t *testing.T) {
	f := newFake()
	a, b := project(t), project(t)
	r := newRunner(t, f, 0, a, b)

	first, err := r.Submit(Request{Project: a})
	if err != nil || first.State != Running || first.Started == nil {
		t.Fatalf("first: %+v %v", first, err)
	}
	if s := f.nextStart(t); s.Dir != a || !s.Verify {
		t.Errorf("first spec %+v", s)
	}
	second, err := r.Submit(Request{Project: a, Platform: builds.Android})
	if err != nil || second.State != Queued || second.Started != nil {
		t.Fatalf("second: %+v %v", second, err)
	}
	f.noStart(t)
	// Another project builds at once.
	other, err := r.Submit(Request{Project: b, Verify: new(false)})
	if err != nil || other.State != Running {
		t.Fatalf("other project: %+v %v", other, err)
	}
	if s := f.nextStart(t); s.Dir != b || s.Verify {
		t.Errorf("other spec %+v", s)
	}

	// The first build answers; the queued one starts.
	f.release <- answer{raw: json.RawMessage(`{"id": "b1"}`)}
	f.release <- answer{raw: json.RawMessage(`{"id": "b2"}`)}
	if s := f.nextStart(t); s.Platform != builds.Android {
		t.Errorf("queued spec %+v", s)
	}
	done := waitFinal(t, r, first.ID)
	if done.State != Succeeded || string(done.Result) != `{"id": "b1"}` || done.Ended == nil {
		t.Errorf("first ended %+v", done)
	}
	if done.Created.Location() != time.UTC || done.Started.Location() != time.UTC || done.Ended.Location() != time.UTC {
		t.Errorf("times %v %v %v, want UTC like a build's", done.Created, done.Started, done.Ended)
	}
	if !strings.Contains(done.LogTail, "building "+a) || !strings.Contains(done.LogTail, "built") {
		t.Errorf("log tail %q", done.LogTail)
	}
	f.release <- answer{err: errors.New("exit status 1")}
	failed := waitFinal(t, r, second.ID)
	if failed.State != Failed || !strings.HasPrefix(failed.Error, "exit status 1\n") || !strings.Contains(failed.Error, "built") {
		t.Errorf("second ended %+v", failed)
	}

	list := r.List()
	var ids []string
	for _, j := range list {
		ids = append(ids, j.ID)
	}
	if !slices.Equal(ids, []string{other.ID, second.ID, first.ID}) {
		t.Errorf("list %v, want newest first", ids)
	}
}

func TestCancel(t *testing.T) {
	f := newFake()
	p := project(t)
	r := newRunner(t, f, 0, p)
	running, _ := r.Submit(Request{Project: p})
	f.nextStart(t)
	queued, _ := r.Submit(Request{Project: p})

	// A queued job ends at once and never starts.
	info, ok := r.Cancel(queued.ID)
	if !ok || info.State != Canceled {
		t.Errorf("cancel queued: %+v", info)
	}
	// A running one is told to stop.
	info, _ = r.Cancel(running.ID)
	if info.State != Running || !info.Canceling {
		t.Errorf("cancel running answered %+v", info)
	}
	if info = waitFinal(t, r, running.ID); info.State != Canceled || info.Canceling || info.Error != "" {
		t.Errorf("canceled job %+v", info)
	}
	f.noStart(t)
	if again, _ := r.Cancel(running.ID); again.State != Canceled {
		t.Errorf("second cancel %+v", again)
	}
	if _, ok := r.Cancel("jnope"); ok {
		t.Error("cancel of an unknown job")
	}
}

// A build that answers something other than a JSON object failed.
func TestNoResultIsAFailure(t *testing.T) {
	f := newFake()
	p := project(t)
	r := newRunner(t, f, 0, p)
	j, _ := r.Submit(Request{Project: p})
	f.nextStart(t)
	f.release <- answer{raw: json.RawMessage(`[]`)}
	if info := waitFinal(t, r, j.ID); info.State != Failed || !strings.Contains(info.Error, "no result") {
		t.Errorf("%+v", info)
	}
}

func TestRefusals(t *testing.T) {
	p := project(t)
	r := newRunner(t, newFake(), 0, p)
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(p, link)
	sub := filepath.Join(p, "sub")
	os.Mkdir(sub, 0o755)
	for _, c := range []struct {
		req    Request
		status int
		want   string
	}{
		{Request{}, http.StatusBadRequest, "project: required"},
		{Request{Project: project(t)}, http.StatusForbidden, "not one this server builds"},
		{Request{Project: "relative"}, http.StatusForbidden, "not one this server builds"},
		{Request{Project: sub}, http.StatusForbidden, "not one this server builds"},
		{Request{Project: filepath.Dir(p)}, http.StatusForbidden, "not one this server builds"},
		{Request{Project: p, Platform: "windows"}, http.StatusBadRequest, "platform"},
		{Request{Project: p, Configuration: "-quiet"}, http.StatusBadRequest, "configuration"},
		{Request{Project: p, Configuration: "Release; rm -rf /"}, http.StatusBadRequest, "configuration"},
		{Request{Project: p, Platform: builds.Android, Configuration: "Release"}, http.StatusBadRequest, "iOS only"},
		{Request{Project: p, Ref: "-c core.pager=evil"}, http.StatusBadRequest, "ref"},
		{Request{Project: p, Ref: "--output=x"}, http.StatusBadRequest, "ref"},
		{Request{Project: p, Ref: "a..b"}, http.StatusBadRequest, "ref"},
		{Request{Project: p, Ref: "main"}, http.StatusBadRequest, "no such commit"}, // not a git repo
	} {
		_, err := r.Submit(c.req)
		var je *Error
		if !errors.As(err, &je) || je.Status != c.status || !strings.Contains(je.Msg, c.want) {
			t.Errorf("%+v: %v, want %d %q", c.req, err, c.status, c.want)
		}
	}
	// The same directory by another name is the same project.
	if _, err := r.Submit(Request{Project: link}); err != nil {
		t.Errorf("project through a symlink: %v", err)
	}
	// No projects: nothing builds.
	empty := newRunner(t, newFake(), 0)
	if _, err := empty.Submit(Request{Project: p}); err == nil {
		t.Error("a runner with no projects took a job")
	}
}

func TestKeepsTheLastFinished(t *testing.T) {
	f := newFake()
	p := project(t)
	r := newRunner(t, f, 3, p)
	var ids []string
	for range 5 {
		j, err := r.Submit(Request{Project: p})
		if err != nil {
			t.Fatal(err)
		}
		f.nextStart(t)
		f.release <- answer{raw: json.RawMessage(`{}`)}
		waitFinal(t, r, j.ID)
		ids = append(ids, j.ID)
	}
	if got := len(r.List()); got != 3 {
		t.Errorf("%d jobs kept, want 3", got)
	}
	logs, _ := os.ReadDir(r.logDir)
	if len(logs) != 3 {
		t.Errorf("%d logs kept, want 3", len(logs))
	}
	if _, ok := r.Get(ids[0]); ok {
		t.Errorf("oldest job %s is still kept", ids[0])
	}
}

func TestShutdownStopsEverything(t *testing.T) {
	f := newFake()
	p := project(t)
	r := newRunner(t, f, 0, p)
	running, _ := r.Submit(Request{Project: p})
	f.nextStart(t)
	queued, _ := r.Submit(Request{Project: p})
	r.Shutdown()
	for _, id := range []string{running.ID, queued.ID} {
		if info, _ := r.Get(id); info.State != Canceled {
			t.Errorf("after shutdown %s is %s", id, info.State)
		}
	}
	f.noStart(t)
	if _, err := r.Submit(Request{Project: p}); err == nil {
		t.Error("a job was taken after shutdown")
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// A job with a ref builds that commit in a worktree of its own, with the
// project's place in the repository kept, and leaves the caller's
// working tree as it was.
func TestRefBuildsInAWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	app := filepath.Join(repo, "apps", "phone")
	os.MkdirAll(app, 0o755)
	os.WriteFile(filepath.Join(app, builds.ConfigFile), []byte(`{"version": 1, "name": "example", "android": {"steps": [["true"]], "apk": "app.apk"}}`), 0o644)
	os.WriteFile(filepath.Join(app, "version.txt"), []byte("one\n"), 0o644)
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "one")
	one := git(t, repo, "rev-parse", "HEAD")
	git(t, repo, "tag", "v1")
	os.WriteFile(filepath.Join(app, "version.txt"), []byte("two\n"), 0o644)
	git(t, repo, "commit", "-q", "-am", "two")
	// Uncommitted work in the caller's tree.
	os.WriteFile(filepath.Join(app, "version.txt"), []byte("dirty\n"), 0o644)

	appCanon, _ := filepath.EvalSymlinks(app)
	f := newFake()
	r := newRunner(t, f, 0, appCanon)
	j, err := r.Submit(Request{Project: app, Ref: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	if j.Commit != one || j.Ref != "v1" {
		t.Errorf("job %+v, want commit %s", j, one)
	}
	s := f.nextStart(t)
	if !strings.HasPrefix(s.Dir, r.wtDir) || !strings.HasSuffix(s.Dir, filepath.Join("apps", "phone")) {
		t.Errorf("spec dir %s, want apps/phone in a worktree under %s", s.Dir, r.wtDir)
	}
	if b, _ := os.ReadFile(filepath.Join(s.Dir, "version.txt")); string(b) != "one\n" {
		t.Errorf("worktree has version %q", b)
	}
	if got := git(t, repo, "status", "--porcelain"); got != "M apps/phone/version.txt" {
		t.Errorf("caller's tree status %q", got)
	}
	f.release <- answer{raw: json.RawMessage(`{}`)}
	waitFinal(t, r, j.ID)
	// The worktree is gone, from disk and from git's list, once the job
	// ends.
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, statErr := os.Stat(s.Dir)
		list := git(t, repo, "worktree", "list", "--porcelain")
		if os.IsNotExist(statErr) && strings.Count(list, "worktree ") == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worktree still there: %v\n%s", statErr, list)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if b, _ := os.ReadFile(filepath.Join(app, "version.txt")); string(b) != "dirty\n" {
		t.Errorf("caller's file is now %q", b)
	}
	if head := git(t, repo, "rev-parse", "--abbrev-ref", "HEAD"); head != "main" {
		t.Errorf("caller's HEAD is %s", head)
	}
}

func TestExecBuilderAlwaysNamesItsServer(t *testing.T) {
	b := &ExecBuilder{Exe: "slipway", Server: "http://127.0.0.1:18470"}
	got := b.Args(Spec{Dir: "/r", Platform: "ios", Configuration: "Release", Verify: false})
	want := []string{"build", "-json", "-v", "-C", "/r", "ios", "-configuration", "Release", "-no-verify", "-server", "http://127.0.0.1:18470"}
	if !slices.Equal(got, want) {
		t.Errorf("args %q", got)
	}
	if got := b.Args(Spec{Dir: "/r", Verify: true}); !slices.Equal(got, []string{"build", "-json", "-v", "-C", "/r", "-server", "http://127.0.0.1:18470"}) {
		t.Errorf("args %q", got)
	}
}

func TestReadTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	var b strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	os.WriteFile(path, []byte(b.String()), 0o600)
	tail := readTail(path)
	if len(tail) > logTailBytes || !strings.HasPrefix(tail, "line ") || !strings.HasSuffix(tail, "line 1999\n") {
		t.Errorf("tail %d bytes, starts %q", len(tail), tail[:20])
	}
	got := lastLines(tail, logTailLines)
	lines := strings.Split(got, "\n")
	if len(lines) != logTailLines || lines[0] != "line 1960" || lines[len(lines)-1] != "line 1999" {
		t.Errorf("last lines: %q", got)
	}
	if readTail(filepath.Join(t.TempDir(), "none")) != "" {
		t.Error("tail of a missing log")
	}
}

func TestCappedBufferNeverFails(t *testing.T) {
	c := &cappedBuffer{max: 8}
	for _, s := range []string{"12345", "67890", "abc"} {
		if n, err := c.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", s, n, err)
		}
	}
	if string(c.Bytes()) != "12345678" {
		t.Errorf("kept %q", c.Bytes())
	}
}

// A new runner removes worktrees an earlier one left, and nothing else in
// the directory.
func TestNewClearsOnlyJobWorktrees(t *testing.T) {
	dir := t.TempDir()
	wt := filepath.Join(dir, "wt")
	stale := filepath.Join(wt, newID())
	keep := filepath.Join(wt, "notes")
	os.MkdirAll(filepath.Join(stale, "src"), 0o755)
	os.MkdirAll(keep, 0o755)
	if _, err := New(Config{LogDir: filepath.Join(dir, "logs"), WorktreeDir: wt, Builder: newFake()}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale worktree kept: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("a directory the runner did not make was removed: %v", err)
	}
	for range 100 {
		if id := newID(); !idRE.MatchString(id) {
			t.Fatalf("id %q does not match idRE", id)
		}
	}
}

// worktree.copy brings the files it lists from the caller's project into
// a ref's worktree: the list comes from the caller's .slipway.json, so an
// older commit that lacks it still gets the files; what the commit has
// is kept; a missing file is only logged.
func TestWorktreeCopy(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	app := filepath.Join(repo, "apps", "phone")
	os.MkdirAll(app, 0o755)
	const plain = `{"version": 1, "name": "example", "android": {"steps": [["true"]], "apk": "app.apk"}}`
	os.WriteFile(filepath.Join(app, builds.ConfigFile), []byte(plain), 0o644)
	os.WriteFile(filepath.Join(app, ".gitignore"), []byte("secrets.xcconfig\nconf/\n"), 0o644)
	os.WriteFile(filepath.Join(app, "tracked.txt"), []byte("committed\n"), 0o644)
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "one")
	git(t, repo, "tag", "v1")
	// The caller's tree lists the copies; v1 does not.
	os.WriteFile(filepath.Join(app, builds.ConfigFile), []byte(`{"version": 1, "name": "example", "android": {"steps": [["true"]], "apk": "app.apk"},
		"worktree": {"copy": ["secrets.xcconfig", "conf", "tracked.txt", "missing.txt"]}}`), 0o644)
	os.WriteFile(filepath.Join(app, "secrets.xcconfig"), []byte("API_KEY = 1\n"), 0o600)
	os.MkdirAll(filepath.Join(app, "conf", "nested"), 0o755)
	os.WriteFile(filepath.Join(app, "conf", "nested", "a.txt"), []byte("a\n"), 0o644)
	os.Symlink("/etc/hosts", filepath.Join(app, "conf", "link"))
	os.WriteFile(filepath.Join(app, "tracked.txt"), []byte("dirty\n"), 0o644)

	appCanon, _ := filepath.EvalSymlinks(app)
	f := newFake()
	r := newRunner(t, f, 0, appCanon)
	j, err := r.Submit(Request{Project: app, Ref: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	s := f.nextStart(t)
	if b, _ := os.ReadFile(filepath.Join(s.Dir, "secrets.xcconfig")); string(b) != "API_KEY = 1\n" {
		t.Errorf("secrets.xcconfig is %q", b)
	}
	if fi, err := os.Stat(filepath.Join(s.Dir, "secrets.xcconfig")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("secrets.xcconfig mode %v, %v; want 0600", fi.Mode(), err)
	}
	if b, _ := os.ReadFile(filepath.Join(s.Dir, "conf", "nested", "a.txt")); string(b) != "a\n" {
		t.Errorf("conf/nested/a.txt is %q", b)
	}
	if _, err := os.Lstat(filepath.Join(s.Dir, "conf", "link")); !os.IsNotExist(err) {
		t.Errorf("a symlink was copied: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(s.Dir, "tracked.txt")); string(b) != "committed\n" {
		t.Errorf("tracked.txt is %q, want the committed one", b)
	}
	f.release <- answer{raw: json.RawMessage(`{}`)}
	if info := waitFinal(t, r, j.ID); info.State != Succeeded {
		t.Fatalf("job %s: %s", info.State, info.Error)
	}
	lp, _ := r.LogPath(j.ID)
	log, _ := os.ReadFile(lp)
	for _, want := range []string{"copy secrets.xcconfig", "missing.txt is not in", "tracked.txt: the commit has it"} {
		if !strings.Contains(string(log), want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
}

// A commit whose tree has a symlink out of the repository where a copy
// would land fails the job rather than write through it.
func TestWorktreeCopyStaysInTheWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	outside := t.TempDir()
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(repo, builds.ConfigFile), []byte(`{"version": 1, "name": "example", "android": {"steps": [["true"]], "apk": "app.apk"},
		"worktree": {"copy": ["out/secret"]}}`), 0o644)
	os.Symlink(outside, filepath.Join(repo, "out"))
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "link")
	git(t, repo, "tag", "v1")
	// The caller's tree has out as a directory holding the file.
	git(t, repo, "rm", "-q", "out")
	os.MkdirAll(filepath.Join(repo, "out"), 0o755)
	os.WriteFile(filepath.Join(repo, "out", "secret"), []byte("s\n"), 0o644)
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "dir")

	canon, _ := filepath.EvalSymlinks(repo)
	f := newFake()
	r := newRunner(t, f, 0, canon)
	j, err := r.Submit(Request{Project: repo, Ref: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	info := waitFinal(t, r, j.ID)
	if info.State != Failed || !strings.Contains(info.Error, "worktree.copy out/secret") {
		t.Errorf("job %s: %q", info.State, info.Error)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("wrote outside the worktree: %v", entries)
	}
	f.noStart(t)
}

// OnFinish hears of every job that ran, once, with how it ended, even when
// keep drops the job at once; a queued job canceled before it ran is not
// news. The hook may call back into the runner.
func TestOnFinish(t *testing.T) {
	f := newFake()
	p := project(t)
	heard := make(chan Info, 8)
	dir := t.TempDir()
	var r *Runner
	r, err := New(Config{
		Projects: []string{p}, LogDir: filepath.Join(dir, "logs"), WorktreeDir: filepath.Join(dir, "wt"),
		Builder: f, Keep: 1,
		OnFinish: func(i Info) {
			r.List() // would deadlock if called under the runner's lock
			heard <- i
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Shutdown)
	next := func() Info {
		t.Helper()
		select {
		case i := <-heard:
			return i
		case <-time.After(10 * time.Second):
			t.Fatal("OnFinish not called")
			return Info{}
		}
	}

	ok, _ := r.Submit(Request{Project: p})
	f.nextStart(t)
	queued, _ := r.Submit(Request{Project: p})
	r.Cancel(queued.ID)
	f.release <- answer{raw: json.RawMessage(`{"id": "b1"}`)}
	if i := next(); i.ID != ok.ID || i.State != Succeeded || string(i.Result) != `{"id": "b1"}` || i.Ended == nil {
		t.Errorf("succeeded: %+v", i)
	}

	bad, _ := r.Submit(Request{Project: p})
	f.nextStart(t)
	f.release <- answer{err: errors.New("exit status 65")}
	if i := next(); i.ID != bad.ID || i.State != Failed || !strings.HasPrefix(i.Error, "exit status 65") {
		t.Errorf("failed: %+v", i)
	}

	stopped, _ := r.Submit(Request{Project: p})
	f.nextStart(t)
	r.Cancel(stopped.ID)
	if i := next(); i.ID != stopped.ID || i.State != Canceled {
		t.Errorf("canceled: %+v", i)
	}
	select {
	case i := <-heard:
		t.Errorf("heard of %+v too", i)
	case <-time.After(100 * time.Millisecond):
	}
}
