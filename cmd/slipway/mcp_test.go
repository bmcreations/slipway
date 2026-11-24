package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/server"
)

// connectMCP is a client session on slipway mcp's server, over the SDK's
// in-memory transport.
func connectMCP(t *testing.T, apiBase string, jobs *jobManager) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	if jobs == nil {
		jobs = testJobs(t, "")
	}
	ct, st := mcp.NewInMemoryTransports()
	ss, err := newMCPServer(newAPIClient(mustParse(t, apiBase)), jobs).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cs.Close()
		ss.Wait()
		jobs.shutdown()
	})
	return cs
}

// testJobs is a job manager that runs the built slipway binary, when
// exe is given, with short waits.
func testJobs(t *testing.T, exe string) *jobManager {
	t.Helper()
	m, err := newJobManager("")
	if err != nil {
		t.Fatal(err)
	}
	if exe != "" {
		m.exe = exe
	}
	m.earlyWait = 3 * time.Second
	m.killGrace = 2 * time.Second
	return m
}

var (
	binOnce sync.Once
	binPath string
	binErr  error
)

// slipwayBinary is this package built into a binary, once per test run:
// the build tool runs it as its child.
func slipwayBinary(t *testing.T) string {
	t.Helper()
	binOnce.Do(func() {
		dir, err := os.MkdirTemp("", "slipway-mcp-test-")
		if err != nil {
			binErr = err
			return
		}
		binPath = filepath.Join(dir, "slipway")
		out, err := exec.Command("go", "build", "-o", binPath, ".").CombinedOutput()
		if err != nil {
			binErr = fmt.Errorf("go build: %v\n%s", err, out)
		}
	})
	if binErr != nil {
		t.Fatal(binErr)
	}
	return binPath
}

func TestMain(m *testing.M) {
	code := m.Run()
	if binPath != "" {
		os.RemoveAll(filepath.Dir(binPath))
	}
	os.Exit(code)
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return res, text.String()
}

// callOK calls a tool that must succeed and decodes its structured result.
func callOK(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) string {
	t.Helper()
	res, text := callTool(t, cs, name, args)
	if res.IsError {
		t.Fatalf("%s %v: %s", name, args, text)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if out != nil {
		// An omitempty false leaves the field as it was: start from zero.
		reflect.ValueOf(out).Elem().SetZero()
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s: structured result %s: %v", name, raw, err)
		}
	}
	return text
}

func callErr(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, text := callTool(t, cs, name, args)
	if !res.IsError {
		t.Fatalf("%s %v succeeded: %s", name, args, text)
	}
	return text
}

// The tool list is the contract the docs are written against.
func TestMCPToolList(t *testing.T) {
	cs := connectMCP(t, "http://127.0.0.1:1", nil)
	init := cs.InitializeResult()
	if init.ServerInfo.Name != "slipway" || init.ServerInfo.Version != version || !strings.Contains(init.Instructions, "build_status") || !strings.Contains(init.Instructions, "loupe") {
		t.Errorf("initialize: %+v", init)
	}
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	type hints struct{ readOnly, destructive, idempotent bool }
	want := map[string]hints{
		"builds": {readOnly: true}, "build_info": {readOnly: true}, "projects": {readOnly: true}, "status": {readOnly: true},
		"board_link": {readOnly: true}, "pin": {idempotent: true}, "rekey": {destructive: true}, "delete_build": {destructive: true},
		"build": {destructive: true}, "build_status": {readOnly: true}, "build_cancel": {destructive: true, idempotent: true},
	}
	got := map[string]*mcp.Tool{}
	for _, tool := range list.Tools {
		got[tool.Name] = tool
	}
	var names []string
	for n := range got {
		names = append(names, n)
	}
	sort.Strings(names)
	// No tool copies the board to GitHub: an agent on always-approve could
	// publish an issue, and a public issue can't be taken back.
	for n, tool := range got {
		if strings.Contains(strings.ToLower(n+" "+tool.Description), "mirror") {
			t.Errorf("tool %s offers the board mirror", n)
		}
	}
	if len(got) != len(want) {
		t.Errorf("tools %v, want %d", names, len(want))
	}
	for name, h := range want {
		tool := got[name]
		if tool == nil {
			t.Errorf("no %s tool", name)
			continue
		}
		a := tool.Annotations
		destructive := !a.ReadOnlyHint && (a.DestructiveHint == nil || *a.DestructiveHint)
		if a.ReadOnlyHint != h.readOnly || destructive != h.destructive || a.IdempotentHint != h.idempotent {
			t.Errorf("%s: annotations %+v, want %+v", name, a, h)
		}
		if a.OpenWorldHint == nil || *a.OpenWorldHint {
			t.Errorf("%s: open world", name)
		}
		if tool.OutputSchema == nil {
			t.Errorf("%s has no output schema", name)
		}
	}
	if d := got["rekey"].Description; !strings.Contains(d, "old link stops working") {
		t.Errorf("rekey description %q does not say the old link stops working", d)
	}
	for name := range got {
		if strings.Contains(name, "board") && name != "board_link" {
			t.Errorf("tool %s: the board's only tool is board_link; a board rekey would break the owner's bookmark unasked", name)
		}
	}

	// Defaults a client sees, where false or 0 differs from leaving it out.
	defaults := []struct {
		tool, prop string
		want       any
	}{
		{"pin", "pinned", true}, {"build", "verify", true}, {"build_status", "wait_seconds", 30.0},
	}
	for _, d := range defaults {
		var schema struct {
			Properties map[string]map[string]any `json:"properties"`
			Required   []string                  `json:"required"`
		}
		raw, _ := json.Marshal(got[d.tool].InputSchema)
		json.Unmarshal(raw, &schema)
		if v := schema.Properties[d.prop]["default"]; v != d.want {
			t.Errorf("%s.%s default %v, want %v: %s", d.tool, d.prop, v, d.want, raw)
		}
		for _, r := range schema.Required {
			if r == d.prop {
				t.Errorf("%s.%s is required", d.tool, d.prop)
			}
		}
	}
	raw, _ := json.Marshal(got["build_status"].InputSchema)
	if !strings.Contains(string(raw), `"maximum":50`) {
		t.Errorf("build_status schema has no maximum of 50: %s", raw)
	}
}

// uploadFixtures puts an Android build and an iOS build on the stack.
func uploadFixtures(t *testing.T, st *stack) (android, ios server.UploadResponse) {
	t.Helper()
	dir := t.TempDir()
	c := newAPIClient(mustParse(t, st.apiURL()))
	apk := filepath.Join(dir, "app.apk")
	writeTestAPK(t, apk)
	ipa := filepath.Join(dir, "app.ipa")
	writeTestIPA(t, ipa)
	ctx := context.Background()
	android, err := c.uploadBuild(ctx, "example", builds.Android, apk, "", builds.Meta{BundleID: "com.example.app", Name: "Example", Version: "1.0", BuildNumber: "7"})
	if err != nil {
		t.Fatal(err)
	}
	ios, err = c.uploadBuild(ctx, "example", builds.IOS, ipa, "", builds.Meta{
		BundleID: "com.example.app", Name: "Example", Version: "1.0", BuildNumber: "8",
		Signing: &builds.Signing{Kind: "development"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return android, ios
}

// Each API tool against slipway serve's real handlers.
func TestMCPAPITools(t *testing.T) {
	st := startStack(t)
	android, ios := uploadFixtures(t, st)
	st.mu.Lock()
	st.writes = nil
	st.mu.Unlock()
	cs := connectMCP(t, st.apiURL(), nil)

	// Every link reads verbatim in the text: an iOS install link's & too.
	var list buildsOut
	text := callOK(t, cs, "builds", nil, &list)
	if len(list.Builds) != 2 || list.Builds[0].ID != ios.ID || list.Builds[1].ID != android.ID {
		t.Fatalf("builds: %+v", list.Builds)
	}
	if !strings.Contains(ios.Links.Install, "&") {
		t.Fatalf("fixture install link %q has no &", ios.Links.Install)
	}
	for _, l := range []string{ios.Links.Page, ios.Links.Install, ios.Links.File, ios.Links.Manifest, android.Links.Page, android.Links.File} {
		if !strings.Contains(text, `"`+l+`"`) {
			t.Errorf("builds text does not carry %s verbatim:\n%s", l, text)
		}
	}
	callOK(t, cs, "builds", map[string]any{"platform": "android"}, &list)
	if len(list.Builds) != 1 || list.Builds[0].ID != android.ID {
		t.Errorf("builds platform=android: %+v", list.Builds)
	}
	callOK(t, cs, "builds", map[string]any{"limit": 1, "project": "example"}, &list)
	if len(list.Builds) != 1 || list.Builds[0].ID != ios.ID {
		t.Errorf("builds limit=1: %+v", list.Builds)
	}
	callOK(t, cs, "builds", map[string]any{"project": "other"}, &list)
	if len(list.Builds) != 0 {
		t.Errorf("builds project=other: %+v", list.Builds)
	}
	callErr(t, cs, "builds", map[string]any{"platform": "windows"})

	var info server.BuildInfo
	text = callOK(t, cs, "build_info", map[string]any{"id": ios.ID}, &info)
	if info.ID != ios.ID || info.Links != ios.Links || !strings.Contains(text, ios.Links.Install) || !strings.Contains(text, ios.Links.Manifest) {
		t.Errorf("build_info: %+v\n%s", info, text)
	}
	if e := callErr(t, cs, "build_info", map[string]any{"id": "../projects"}); !strings.Contains(e, "not a build id") {
		t.Errorf("build_info with a path: %s", e)
	}
	callErr(t, cs, "build_info", map[string]any{"id": "20200101-000000-android-zzzzzz"})

	var projects server.BuildProjectsResponse
	text = callOK(t, cs, "projects", nil, &projects)
	if len(projects.Projects) != 1 || projects.Projects[0].Link == "" || !strings.Contains(text, projects.Projects[0].Link) {
		t.Errorf("projects: %+v\n%s", projects, text)
	}
	oldProjectLink := projects.Projects[0].Link

	var status server.StatusResponse
	callOK(t, cs, "status", nil, &status)

	// pin defaults to pinning; pinned false unpins.
	callOK(t, cs, "pin", map[string]any{"id": android.ID}, &info)
	if !info.Pinned {
		t.Errorf("pin: %+v", info)
	}
	callOK(t, cs, "pin", map[string]any{"id": android.ID, "pinned": true}, &info)
	callOK(t, cs, "pin", map[string]any{"id": android.ID, "pinned": false}, &info)
	if info.Pinned {
		t.Errorf("pin false: %+v", info)
	}

	// rekey: id or project, exactly one.
	if e := callErr(t, cs, "rekey", map[string]any{"id": ios.ID, "project": "example"}); !strings.Contains(e, "not both") {
		t.Errorf("rekey with both: %s", e)
	}
	callErr(t, cs, "rekey", nil)
	callErr(t, cs, "rekey", map[string]any{"project": "../x"})
	var rk rekeyOut
	text = callOK(t, cs, "rekey", map[string]any{"id": ios.ID}, &rk)
	if rk.Build == nil || rk.Build.Links.Page == ios.Links.Page || !strings.Contains(text, rk.Build.Links.Install) {
		t.Errorf("rekey id: %+v\n%s", rk, text)
	}
	text = callOK(t, cs, "rekey", map[string]any{"project": "example"}, &rk)
	if rk.Project != "example" || rk.Link == "" || rk.Link == oldProjectLink || !strings.Contains(text, rk.Link) {
		t.Errorf("rekey project: %+v\n%s", rk, text)
	}

	var del deleteOut
	callOK(t, cs, "delete_build", map[string]any{"id": android.ID}, &del)
	if !del.Deleted || del.ID != android.ID {
		t.Errorf("delete_build: %+v", del)
	}
	callErr(t, cs, "build_info", map[string]any{"id": android.ID})

	st.mu.Lock()
	writes := st.writes
	st.mu.Unlock()
	want := []string{
		"POST /api/builds/" + android.ID + "/pin 1",
		"POST /api/builds/" + android.ID + "/pin 1",
		"DELETE /api/builds/" + android.ID + "/pin 1",
		"POST /api/builds/" + ios.ID + "/rekey 1",
		"POST /api/builds/projects/example/rekey 1",
		"DELETE /api/builds/" + android.ID + " 1",
	}
	if !reflect.DeepEqual(writes, want) {
		t.Errorf("API writes:\n%s\nwant:\n%s", strings.Join(writes, "\n"), strings.Join(want, "\n"))
	}
}

func deadServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + ln.Addr().String()
	ln.Close()
	return dead
}

// A new server's empty answers, and a status panel with a source in it,
// pass the tools' output schemas: a mismatch is a protocol error.
func TestMCPAnswerShapes(t *testing.T) {
	st := startStack(t)
	cs := connectMCP(t, st.apiURL(), nil)

	var list buildsOut
	for _, args := range []map[string]any{nil, {"project": "nothing-here"}} {
		callOK(t, cs, "builds", args, &list)
		if len(list.Builds) != 0 {
			t.Errorf("builds %v on an empty server: %+v", args, list)
		}
	}
	var projects server.BuildProjectsResponse
	callOK(t, cs, "projects", nil, &projects)
	var status server.StatusResponse
	callOK(t, cs, "status", nil, &status)

	link := "https://ci.example/run/7?attempt=2&job=build"
	body := `{"version": 1, "items": [{"id": "run-7", "kind": "ci", "state": "running", "title": "build", "url": "` + link + `", "updated": "2026-11-23T10:00:00Z"}]}`
	req, _ := http.NewRequest(http.MethodPut, st.apiURL()+"/api/status/ci", strings.NewReader(body))
	req.Header.Set(server.RequestHeader, "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/status/ci: %s", resp.Status)
	}
	text := callOK(t, cs, "status", nil, &status)
	var found bool
	for _, f := range status.Sources {
		for _, it := range f.Items {
			found = found || (f.Source == "ci" && it.URL == link)
		}
	}
	if !found || !strings.Contains(text, link) {
		t.Errorf("status with a ci source: %+v\n%s", status, text)
	}
}

// With slipway serve down, the session still starts and lists its tools,
// and each API tool says where it looked and what to start.
func TestMCPServeDown(t *testing.T) {
	dead := deadServer(t)
	cs := connectMCP(t, dead, nil)
	if _, err := cs.ListTools(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	id := "20261123-101500-android-k3x9q2"
	calls := map[string]map[string]any{
		"builds": nil, "build_info": {"id": id}, "projects": nil, "status": nil,
		"pin": {"id": id}, "rekey": {"id": id}, "delete_build": {"id": id},
	}
	for name, args := range calls {
		e := callErr(t, cs, name, args)
		if !strings.Contains(e, "slipway serve isn't reachable at "+dead) || !strings.Contains(e, "`slipway serve`") {
			t.Errorf("%s: %s", name, e)
		}
	}
}

// buildRepo is an Android app repository whose recipe runs steps, then
// copies a prebuilt APK into place.
func buildRepo(t *testing.T, steps ...string) string {
	t.Helper()
	all := append(append([]string{}, steps...), `["cp", "prebuilt.apk", "build/app-debug.apk"]`)
	return androidRepo(t, "["+strings.Join(all, ", ")+"]")
}

// sleepStep writes its pid to pidFile and sleeps: the process a cancel
// must kill. With ignoreTerm, it and the shell around it ignore SIGTERM.
func sleepStep(pidFile string, ignoreTerm bool) string {
	script := "echo $$ > " + pidFile + "; exec sleep 300"
	if ignoreTerm {
		script = "trap '' TERM; sleep 300 & echo $! > " + pidFile + "; wait"
	}
	b, _ := json.Marshal([]string{"sh", "-c", script})
	return string(b)
}

// waitPID waits for a step to write its pid.
func waitPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no pid in %s", path)
	return 0
}

// waitGone waits for pid to be gone, and fails if it outlives d.
func waitGone(t *testing.T, pid int, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("step %d is still running", pid)
}

func TestMCPBuildRefusals(t *testing.T) {
	cs := connectMCP(t, "http://127.0.0.1:1", testJobs(t, slipwayBinary(t)))
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, nil, 0o644)
	repo := buildRepo(t)
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"dir": "relative/repo"}, "absolute path"},
		{map[string]any{"dir": filepath.Join(repo, "missing")}, "no such file"},
		{map[string]any{"dir": file}, "not a directory"},
		{map[string]any{"dir": repo, "platform": "windows"}, "platform"},
		{map[string]any{"dir": repo, "platform": "ios", "configuration": "-quiet"}, "configuration"},
		{map[string]any{"dir": repo, "platform": "ios", "configuration": "Release; rm -rf /"}, "configuration"},
	} {
		if e := callErr(t, cs, "build", c.args); !strings.Contains(e, c.want) {
			t.Errorf("build %v: %s, want %q", c.args, e, c.want)
		}
	}
	callErr(t, cs, "build_status", map[string]any{"job": "job-99"})
	callErr(t, cs, "build_cancel", map[string]any{"job": "job-99"})
}

// An early failure comes back from build itself, with what to do.
func TestMCPBuildFailsEarly(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("SLIPWAY_SERVER", "")
	exe := slipwayBinary(t)

	// No .slipway.json from here up.
	cs := connectMCP(t, "http://127.0.0.1:1", testJobs(t, exe))
	res, text := callTool(t, cs, "build", map[string]any{"dir": tmp})
	var out jobOut
	raw, _ := json.Marshal(res.StructuredContent)
	json.Unmarshal(raw, &out)
	if !res.IsError || out.State != jobFailed || !strings.Contains(out.Error, ".slipway.json") || !strings.Contains(out.Error, "exit status 1") {
		t.Errorf("build with no .slipway.json: %+v\n%s", out, text)
	}

	// The server is down: the recipe never runs.
	jobs := testJobs(t, exe)
	jobs.server = deadServer(t)
	cs = connectMCP(t, "http://127.0.0.1:1", jobs)
	repo := androidRepo(t, `[["cp", "prebuilt.apk", "build/marker.apk"]]`)
	res, text = callTool(t, cs, "build", map[string]any{"dir": repo})
	if !res.IsError || !strings.Contains(text, "slipway serve isn't reachable at "+jobs.server) || !strings.Contains(text, "`slipway serve`") {
		t.Errorf("build with the server down: %s", text)
	}
	if _, err := os.Stat(filepath.Join(repo, "app", "build", "marker.apk")); err == nil {
		t.Error("the build ran before the server answered")
	}
}

// build_cancel ends a build and every step it started, including one
// that ignores SIGTERM.
func TestMCPBuildCancel(t *testing.T) {
	st := startStack(t)
	t.Setenv("ANDROID_HOME", fakeSDK(t))
	jobs := testJobs(t, slipwayBinary(t))
	jobs.server = st.apiURL()
	cs := connectMCP(t, st.apiURL(), jobs)

	for _, ignoreTerm := range []bool{false, true} {
		pidFile := filepath.Join(t.TempDir(), "pid")
		repo := buildRepo(t, sleepStep(pidFile, ignoreTerm))
		var out jobOut
		callOK(t, cs, "build", map[string]any{"dir": repo, "verify": false}, &out)
		if out.State != jobRunning || out.Job == "" {
			t.Fatalf("build: %+v", out)
		}
		pid := waitPID(t, pidFile)

		// One build per repository at a time.
		if e := callErr(t, cs, "build", map[string]any{"dir": repo, "verify": false}); !strings.Contains(e, out.Job+" is already building") {
			t.Errorf("second build of one repository: %s", e)
		}
		sub := filepath.Join(repo, "sub")
		os.Mkdir(sub, 0o755)
		if e := callErr(t, cs, "build", map[string]any{"dir": sub, "verify": false}); !strings.Contains(e, out.Job+" is already building "+repo) {
			t.Errorf("second build from a subdirectory of the repository: %s", e)
		}
		var polled jobOut
		callOK(t, cs, "build_status", map[string]any{"job": out.Job, "wait_seconds": 0}, &polled)
		if polled.State != jobRunning || polled.ElapsedSeconds <= 0 {
			t.Errorf("build_status: %+v", polled)
		}

		start := time.Now()
		var canceled jobOut
		callOK(t, cs, "build_cancel", map[string]any{"job": out.Job}, &canceled)
		if canceled.State != jobCanceled {
			t.Errorf("ignoreTerm %v: build_cancel answered %+v", ignoreTerm, canceled)
		}
		waitGone(t, pid, 5*time.Second)
		if ignoreTerm && time.Since(start) < jobs.killGrace {
			t.Errorf("a step that ignores SIGTERM ended in %v, before the SIGKILL", time.Since(start))
		}
		callOK(t, cs, "build_cancel", map[string]any{"job": out.Job}, &canceled)
		if canceled.State != jobCanceled {
			t.Errorf("second build_cancel: %+v", canceled)
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.writes) != 0 {
		t.Errorf("a canceled build uploaded: %q", st.writes)
	}
}

// Only the last keepFinished finished jobs are kept.
func TestMCPJobsKeepTheLastFinished(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	jobs := testJobs(t, slipwayBinary(t))
	t.Cleanup(jobs.shutdown)
	dir := t.TempDir()
	var first *job
	for i := 0; i <= keepFinished; i++ {
		j, err := jobs.start(dir, "", "", true)
		if err != nil {
			t.Fatal(err)
		}
		<-j.done
		if first == nil {
			first = j
		}
	}
	if _, err := jobs.get(first.id); err == nil {
		t.Errorf("%s is still kept after %d more jobs", first.id, keepFinished)
	}
	if _, err := os.Stat(first.logPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dropped job's log: %v", err)
	}
	jobs.mu.Lock()
	n := len(jobs.jobs)
	jobs.mu.Unlock()
	if n != keepFinished {
		t.Errorf("%d jobs kept, want %d", n, keepFinished)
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

// rpcPeer is a client of a slipway mcp process on raw pipes, as an MCP
// client runs it.
type rpcPeer struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr syncBuffer
	lines  chan json.RawMessage
	nextID int
	done   chan struct{}
	bad    []string // stdout lines that are not JSON-RPC 2.0
	mu     sync.Mutex
}

// syncBuffer is a process's stderr, read while the process may still
// write to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func startMCPProcess(t *testing.T, env []string, args ...string) *rpcPeer {
	t.Helper()
	p := &rpcPeer{t: t, lines: make(chan json.RawMessage, 64), done: make(chan struct{})}
	p.cmd = exec.Command(slipwayBinary(t), append([]string{"mcp"}, args...)...)
	p.cmd.Env = append(os.Environ(), env...)
	p.cmd.Stderr = &p.stderr
	var err error
	if p.stdin, err = p.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	stdout, err := p.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(p.done)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
		for sc.Scan() {
			line := append([]byte(nil), sc.Bytes()...)
			var msg struct {
				JSONRPC string `json:"jsonrpc"`
			}
			if err := json.Unmarshal(line, &msg); err != nil || msg.JSONRPC != "2.0" {
				p.mu.Lock()
				p.bad = append(p.bad, string(line))
				p.mu.Unlock()
				continue
			}
			p.lines <- line
		}
	}()
	t.Cleanup(func() {
		p.stdin.Close()
		p.cmd.Process.Kill()
		p.cmd.Wait()
	})
	return p
}

func (p *rpcPeer) send(method string, params any, notify bool) int {
	p.t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	id := 0
	if !notify {
		p.nextID++
		id = p.nextID
		msg["id"] = id
	}
	b, _ := json.Marshal(msg)
	if _, err := p.stdin.Write(append(b, '\n')); err != nil {
		p.t.Fatalf("write %s: %v", method, err)
	}
	return id
}

// call sends a request and returns its result, failing on an error.
func (p *rpcPeer) call(method string, params any) json.RawMessage {
	p.t.Helper()
	id := p.send(method, params, false)
	timeout := time.After(60 * time.Second)
	for {
		select {
		case line := <-p.lines:
			var resp struct {
				ID     *int            `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			json.Unmarshal(line, &resp)
			if resp.ID == nil || *resp.ID != id {
				continue // a notification, or a log message
			}
			if resp.Error != nil {
				p.t.Fatalf("%s: %s", method, resp.Error)
			}
			return resp.Result
		case <-p.done:
			p.t.Fatalf("%s: slipway mcp exited\n%s", method, p.stderr.String())
		case <-timeout:
			p.t.Fatalf("%s: no answer", method)
		}
	}
}

type rpcToolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

func (p *rpcPeer) tool(name string, args map[string]any) (rpcToolResult, jobOut) {
	p.t.Helper()
	var res rpcToolResult
	if err := json.Unmarshal(p.call("tools/call", map[string]any{"name": name, "arguments": args}), &res); err != nil {
		p.t.Fatal(err)
	}
	var out jobOut
	json.Unmarshal(res.StructuredContent, &out)
	return res, out
}

func (p *rpcPeer) initialize() {
	p.t.Helper()
	p.call("initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "pipe-test", "version": "0"},
	})
	p.send("notifications/initialized", nil, true)
}

// TestMCPOverPipes runs the built binary as an MCP client does: raw
// pipes, a build whose step writes to both stdout and stderr, and nothing
// on stdout but JSON-RPC.
func TestMCPOverPipes(t *testing.T) {
	st := startStack(t)
	repo := buildRepo(t, `["sh", "-c", "echo step-says-stdout; echo step-says-stderr >&2"]`)
	p := startMCPProcess(t, []string{"ANDROID_HOME=" + fakeSDK(t), "SLIPWAY_SERVER="}, "-server", st.apiURL())
	p.initialize()

	var list struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	json.Unmarshal(p.call("tools/list", nil), &list)
	if len(list.Tools) != 11 {
		t.Errorf("tools/list: %d tools", len(list.Tools))
	}

	res, out := p.tool("build", map[string]any{"dir": repo, "verify": false})
	if res.IsError || out.Job == "" {
		t.Fatalf("build: %+v", res)
	}
	// A build this small can finish inside build's own wait; poll anyway.
	for job := out.Job; ; {
		res, out = p.tool("build_status", map[string]any{"job": job, "wait_seconds": 10})
		if out.State != jobRunning {
			break
		}
	}
	if out.State != jobSucceeded || out.Result == nil {
		t.Fatalf("build ended %s: %s\n%s", out.State, out.Error, out.LogTail)
	}
	page := out.Result.Links.Page
	if !strings.HasPrefix(page, "https://"+testTailnetName+":") || out.Result.ProjectLink == "" {
		t.Errorf("result %+v", out.Result)
	}
	text := res.Content[0].Text
	for _, l := range []string{page, out.Result.Links.File, out.Result.ProjectLink} {
		if !strings.Contains(text, `"`+l+`"`) {
			t.Errorf("build_status text does not carry %s:\n%s", l, text)
		}
	}
	if !strings.Contains(out.LogTail, "step-says-stdout") || !strings.Contains(out.LogTail, "step-says-stderr") {
		t.Errorf("log_tail has no step output:\n%s", out.LogTail)
	}

	p.stdin.Close()
	select {
	case <-p.done:
	case <-time.After(20 * time.Second):
		t.Fatal("slipway mcp did not exit at stdin EOF")
	}
	if err := p.cmd.Wait(); err != nil {
		t.Errorf("slipway mcp: %v\n%s", err, p.stderr.String())
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.bad) > 0 {
		t.Errorf("stdout lines that are not JSON-RPC 2.0:\n%s", strings.Join(p.bad, "\n"))
	}
}

// However the session ends, it ends its builds, and promptly: an agent is
// usually inside a build_status wait when its client goes away, and the
// SDK's Run waits for calls in flight. SIGHUP is how a closing terminal
// ends a client's MCP servers.
func TestMCPSessionEndKillsTheBuild(t *testing.T) {
	for _, c := range []struct {
		name string
		end  func(p *rpcPeer)
	}{
		{"stdin EOF", func(p *rpcPeer) { p.stdin.Close() }},
		{"SIGTERM", func(p *rpcPeer) { p.cmd.Process.Signal(syscall.SIGTERM) }},
		{"SIGHUP", func(p *rpcPeer) { p.cmd.Process.Signal(syscall.SIGHUP) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := startStack(t)
			pidFile := filepath.Join(t.TempDir(), "pid")
			repo := buildRepo(t, sleepStep(pidFile, false))
			p := startMCPProcess(t, []string{"ANDROID_HOME=" + fakeSDK(t), "SLIPWAY_SERVER="}, "-server", st.apiURL())
			p.initialize()
			res, out := p.tool("build", map[string]any{"dir": repo, "verify": false})
			if res.IsError || out.State != jobRunning {
				t.Fatalf("build: %+v %+v", res, out)
			}
			pid := waitPID(t, pidFile)
			p.send("tools/call", map[string]any{"name": "build_status", "arguments": map[string]any{"job": out.Job, "wait_seconds": 50}}, false)
			time.Sleep(300 * time.Millisecond) // let the call start its wait

			c.end(p)
			exited := make(chan error, 1)
			go func() { <-p.done; exited <- p.cmd.Wait() }()
			select {
			case err := <-exited:
				if err != nil {
					t.Errorf("slipway mcp: %v\n%s", err, p.stderr.String())
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("slipway mcp still running 10s after %s, with a build_status call in flight", c.name)
			}
			waitGone(t, pid, 5*time.Second)
		})
	}
}

func TestMCPFlags(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"mcp", "extra"}, &out, &errb); code != 2 {
		t.Errorf("mcp extra: %d %q", code, errb.String())
	}
	errb.Reset()
	if code := run(context.Background(), []string{"mcp", "-server", "http://192.0.2.1:18470"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), "loopback") {
		t.Errorf("mcp with a remote http server: %d %q", code, errb.String())
	}
	if out.Len() != 0 {
		t.Errorf("stdout: %q", out.String())
	}
}
