package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/jobs"
)

// fakeBuilder is a build the test ends: each Build logs a line, reports
// its spec on started and waits for an answer on release or for its
// context. It never runs xcodebuild or gradle.
type fakeBuilder struct {
	started chan jobs.Spec
	release chan json.RawMessage
}

func (f *fakeBuilder) Build(ctx context.Context, s jobs.Spec, log io.Writer) (json.RawMessage, error) {
	fmt.Fprintf(log, "step 1 of 2\n")
	f.started <- s
	select {
	case raw := <-f.release:
		fmt.Fprintf(log, "step 2 of 2\nuploaded\n")
		return raw, nil
	case <-ctx.Done():
		fmt.Fprintf(log, "stopped\n")
		return nil, ctx.Err()
	}
}

type jobEnv struct {
	*env
	fake    *fakeBuilder
	project string
	runner  *jobs.Runner
}

func newJobEnv(t *testing.T) *jobEnv {
	t.Helper()
	dir := t.TempDir()
	project := filepath.Join(dir, "app")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, builds.ConfigFile), []byte(`{"version": 1, "name": "example", "android": {"steps": [["true"]], "apk": "app.apk"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	project, _ = filepath.EvalSymlinks(project)
	fake := &fakeBuilder{started: make(chan jobs.Spec, 8), release: make(chan json.RawMessage)}
	runner, err := jobs.New(jobs.Config{
		Projects: []string{project}, LogDir: filepath.Join(dir, "logs"), WorktreeDir: filepath.Join(dir, "wt"), Builder: fake,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runner.Shutdown)
	e := newEnv(t, 1<<20)
	e.s.jobs = runner
	return &jobEnv{env: e, fake: fake, project: project, runner: runner}
}

func (e *jobEnv) post(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	return e.do(t, httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(body)))
}

func (e *jobEnv) started(t *testing.T) jobs.Spec {
	t.Helper()
	select {
	case s := <-e.fake.started:
		return s
	case <-time.After(10 * time.Second):
		t.Fatal("no build started")
		return jobs.Spec{}
	}
}

func decodeInfo(t *testing.T, w *httptest.ResponseRecorder) jobs.Info {
	t.Helper()
	var info jobs.Info
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatalf("%d %q: %v", w.Code, w.Body, err)
	}
	return info
}

func TestJobCreateAndGet(t *testing.T) {
	e := newJobEnv(t)
	w := e.post(t, fmt.Sprintf(`{"project": %q, "platform": "android", "verify": false}`, e.project))
	if w.Code != http.StatusAccepted {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	info := decodeInfo(t, w)
	if info.ID == "" || info.State != jobs.Running || info.Project != e.project || info.Platform != "android" || info.Verify {
		t.Errorf("created %+v", info)
	}
	if loc := w.Header().Get("Location"); loc != "/api/jobs/"+info.ID {
		t.Errorf("Location %q", loc)
	}
	if s := e.started(t); s.Dir != e.project || s.Platform != "android" || s.Verify {
		t.Errorf("spec %+v", s)
	}

	w = e.do(t, httptest.NewRequest(http.MethodGet, "/api/jobs/"+info.ID, nil))
	if got := decodeInfo(t, w); w.Code != 200 || got.State != jobs.Running || !strings.Contains(got.LogTail, "step 1 of 2") {
		t.Errorf("get: %d %+v", w.Code, got)
	}

	// ?wait= answers when the job ends.
	go func() {
		e.fake.release <- json.RawMessage(`{"id": "b1", "links": {"page": "https://mac.example.ts.net:18471/i/k/"}}`)
	}()
	w = e.do(t, httptest.NewRequest(http.MethodGet, "/api/jobs/"+info.ID+"?wait=10", nil))
	got := decodeInfo(t, w)
	if got.State != jobs.Succeeded || !strings.Contains(string(got.Result), `"page"`) || got.Ended == nil {
		t.Errorf("after wait: %+v", got)
	}

	for _, c := range []struct {
		path string
		code int
	}{
		{"/api/jobs/jnope", http.StatusNotFound},
		{"/api/jobs/" + info.ID + "?wait=61", http.StatusBadRequest},
		{"/api/jobs/" + info.ID + "?wait=x", http.StatusBadRequest},
		{"/api/jobs/" + info.ID + "/nope", http.StatusNotFound},
	} {
		if w := e.do(t, httptest.NewRequest(http.MethodGet, c.path, nil)); w.Code != c.code {
			t.Errorf("GET %s: %d, want %d", c.path, w.Code, c.code)
		} else {
			errorOf(t, w)
		}
	}
}

func TestJobRefusals(t *testing.T) {
	e := newJobEnv(t)
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, builds.ConfigFile), []byte(`{"version": 1}`), 0o644)
	for _, c := range []struct {
		name, body string
		code       int
		want       string
	}{
		{"not allowed", fmt.Sprintf(`{"project": %q}`, other), http.StatusForbidden, "not one this server builds"},
		{"parent dir", fmt.Sprintf(`{"project": %q}`, filepath.Dir(e.project)), http.StatusForbidden, "not one this server builds"},
		{"relative", `{"project": "app"}`, http.StatusForbidden, "not one this server builds"},
		{"no project", `{}`, http.StatusBadRequest, "project: required"},
		{"config path", fmt.Sprintf(`{"project": %q, "config": "/tmp/evil.json"}`, e.project), http.StatusBadRequest, "unknown field"},
		{"steps", fmt.Sprintf(`{"project": %q, "steps": [["sh"]]}`, e.project), http.StatusBadRequest, "unknown field"},
		{"two objects", fmt.Sprintf(`{"project": %q}{}`, e.project), http.StatusBadRequest, "one JSON object"},
		{"not json", `project=x`, http.StatusBadRequest, "JSON object"},
		{"platform", fmt.Sprintf(`{"project": %q, "platform": "web"}`, e.project), http.StatusBadRequest, "platform"},
		{"configuration", fmt.Sprintf(`{"project": %q, "configuration": "--x"}`, e.project), http.StatusBadRequest, "configuration"},
		{"ref flag", fmt.Sprintf(`{"project": %q, "ref": "--upload-pack=x"}`, e.project), http.StatusBadRequest, "ref"},
	} {
		w := e.post(t, c.body)
		if w.Code != c.code {
			t.Errorf("%s: %d %s, want %d", c.name, w.Code, w.Body, c.code)
			continue
		}
		if msg := errorOf(t, w); !strings.Contains(msg, c.want) {
			t.Errorf("%s: %q, want %q", c.name, msg, c.want)
		}
	}
	select {
	case s := <-e.fake.started:
		t.Errorf("a refused job built: %+v", s)
	default:
	}
}

// The job routes sit behind the API's guards: a request from a page on
// another origin carries no X-Slipway-Request header, and a rebound name
// carries the wrong Host.
func TestJobRoutesAreGuarded(t *testing.T) {
	e := newJobEnv(t)
	body := fmt.Sprintf(`{"project": %q}`, e.project)

	req := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(body))
	req.Host, req.RemoteAddr = testAPIHost, "127.0.0.1:50000"
	if w := e.raw(req); w.Code != http.StatusForbidden {
		t.Errorf("POST without %s: %d", RequestHeader, w.Code)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(body))
	req.Host, req.RemoteAddr = "attacker.example:18470", "127.0.0.1:50000"
	req.Header.Set(RequestHeader, "1")
	if w := e.raw(req); w.Code != http.StatusMisdirectedRequest {
		t.Errorf("POST with a foreign Host: %d, want 421", w.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/jobs", nil)
	req.Host, req.RemoteAddr = "attacker.example:18470", "127.0.0.1:50000"
	if w := e.raw(req); w.Code != http.StatusMisdirectedRequest {
		t.Errorf("GET with a foreign Host: %d, want 421", w.Code)
	}
	select {
	case s := <-e.fake.started:
		t.Errorf("a guarded request built: %+v", s)
	default:
	}

	// Cancel needs the header too.
	w := e.post(t, body)
	id := decodeInfo(t, w).ID
	e.started(t)
	req = httptest.NewRequest(http.MethodDelete, "/api/jobs/"+id, nil)
	req.Host, req.RemoteAddr = testAPIHost, "127.0.0.1:50000"
	if w := e.raw(req); w.Code != http.StatusForbidden {
		t.Errorf("DELETE without %s: %d", RequestHeader, w.Code)
	}
	if info, _ := e.runner.Get(id); info.State != jobs.Running || info.Canceling {
		t.Errorf("an unguarded DELETE canceled the job: %+v", info)
	}
}

func TestJobCancelAndList(t *testing.T) {
	e := newJobEnv(t)
	body := fmt.Sprintf(`{"project": %q}`, e.project)
	first := decodeInfo(t, e.post(t, body))
	e.started(t)
	second := decodeInfo(t, e.post(t, body))
	if second.State != jobs.Queued {
		t.Fatalf("second job of one project: %+v", second)
	}

	w := e.do(t, httptest.NewRequest(http.MethodGet, "/api/jobs", nil))
	var list JobListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != 200 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if len(list.Jobs) != 2 || list.Jobs[0].ID != second.ID || list.Jobs[1].ID != first.ID {
		t.Errorf("list %+v, want newest first", list.Jobs)
	}
	if len(list.Projects) != 1 || list.Projects[0] != e.project {
		t.Errorf("projects %v", list.Projects)
	}
	for _, j := range list.Jobs {
		if j.LogTail != "" {
			t.Errorf("a listed job carries its log: %+v", j)
		}
	}

	// Cancel the queued one: it ends at once.
	w = e.do(t, httptest.NewRequest(http.MethodDelete, "/api/jobs/"+second.ID, nil))
	if got := decodeInfo(t, w); w.Code != 200 || got.State != jobs.Canceled {
		t.Errorf("cancel queued: %d %+v", w.Code, got)
	}
	// Cancel the running one and wait for it to stop.
	w = e.do(t, httptest.NewRequest(http.MethodDelete, "/api/jobs/"+first.ID+"?wait=10", nil))
	got := decodeInfo(t, w)
	if w.Code != 200 || got.State != jobs.Canceled || !strings.Contains(got.LogTail, "stopped") {
		t.Errorf("cancel running: %d %+v", w.Code, got)
	}
	if w := e.do(t, httptest.NewRequest(http.MethodDelete, "/api/jobs/jnope", nil)); w.Code != http.StatusNotFound {
		t.Errorf("cancel unknown: %d", w.Code)
	}
	select {
	case s := <-e.fake.started:
		t.Errorf("the canceled queued job built: %+v", s)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestNoJobRunner(t *testing.T) {
	e := newEnv(t, 1<<20)
	for _, p := range []string{"/api/jobs", "/api/jobs/j1", "/api/jobs/j1/events"} {
		w := e.do(t, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusNotFound || !strings.Contains(errorOf(t, w), "no build jobs") {
			t.Errorf("%s: %d %s", p, w.Code, w.Body)
		}
	}
}

type event struct{ name, data string }

// readEvents reads server-sent events until the stream closes.
func readEvents(t *testing.T, body io.Reader, each func(event)) {
	t.Helper()
	sc := bufio.NewScanner(body)
	var ev event
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			ev.name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			ev.data = strings.TrimPrefix(line, "data: ")
		case line == "":
			each(ev)
			ev = event{}
		}
	}
}

func (e *jobEnv) stream(t *testing.T, id string) *http.Response {
	t.Helper()
	ts := httptest.NewServer(e.api)
	t.Cleanup(ts.Close)
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/jobs/"+id+"/events", nil)
	req.Host = testAPIHost
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("events: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	return res
}

func TestJobEventStream(t *testing.T) {
	e := newJobEnv(t)
	info := decodeInfo(t, e.post(t, fmt.Sprintf(`{"project": %q}`, e.project)))
	e.started(t)
	res := e.stream(t, info.ID)

	var got []event
	readEvents(t, res.Body, func(ev event) {
		got = append(got, ev)
		// The first log line is in: let the build finish.
		if ev.name == "log" && ev.data == "step 1 of 2" {
			go func() {
				e.fake.release <- json.RawMessage(`{"id": "b1", "links": {"page": "https://mac.example.ts.net:18471/i/k/"}, "projectLink": "https://mac.example.ts.net:18471/p/x/"}`)
			}()
		}
	})
	var names, logs []string
	for _, ev := range got {
		names = append(names, ev.name)
		if ev.name == "log" {
			logs = append(logs, ev.data)
		}
	}
	if len(got) == 0 || got[0].name != "state" || got[len(got)-1].name != "done" {
		t.Fatalf("events %v, want state first and done last", names)
	}
	if strings.Join(logs, "|") != "step 1 of 2|step 2 of 2|uploaded" {
		t.Errorf("log lines %q", logs)
	}
	var done jobs.Info
	if err := json.Unmarshal([]byte(got[len(got)-1].data), &done); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Links       struct{ Page string } `json:"links"`
		ProjectLink string                `json:"projectLink"`
	}
	json.Unmarshal(done.Result, &result)
	if done.State != jobs.Succeeded || result.Links.Page == "" || result.ProjectLink == "" {
		t.Errorf("done %+v", done)
	}

	// A finished job's stream replays its log and ends at once.
	res = e.stream(t, info.ID)
	got = nil
	readEvents(t, res.Body, func(ev event) { got = append(got, ev) })
	if len(got) != 4 || got[3].name != "done" {
		t.Errorf("replay: %+v", got)
	}

	if w := e.do(t, httptest.NewRequest(http.MethodGet, "/api/jobs/jnope/events", nil)); w.Code != http.StatusNotFound {
		t.Errorf("events of an unknown job: %d", w.Code)
	}
}

// A canceled job's stream ends with a done event that says so.
func TestJobEventStreamCancel(t *testing.T) {
	e := newJobEnv(t)
	info := decodeInfo(t, e.post(t, fmt.Sprintf(`{"project": %q}`, e.project)))
	e.started(t)
	res := e.stream(t, info.ID)
	var last event
	readEvents(t, res.Body, func(ev event) {
		last = ev
		if ev.name == "log" {
			e.do(t, httptest.NewRequest(http.MethodDelete, "/api/jobs/"+info.ID, nil))
		}
	})
	var done jobs.Info
	json.Unmarshal([]byte(last.data), &done)
	if last.name != "done" || done.State != jobs.Canceled {
		t.Errorf("last event %s %+v", last.name, done)
	}
}

// Shutdown ends every open stream, so serve's HTTP shutdown is not held
// up by them.
func TestJobStreamEndsOnShutdown(t *testing.T) {
	e := newJobEnv(t)
	info := decodeInfo(t, e.post(t, fmt.Sprintf(`{"project": %q}`, e.project)))
	e.started(t)
	res := e.stream(t, info.ID)
	ended := make(chan event, 1)
	go func() {
		var last event
		readEvents(t, res.Body, func(ev event) {
			last = ev
			if ev.name == "state" {
				go e.runner.Shutdown()
			}
		})
		ended <- last
	}()
	select {
	case last := <-ended:
		if last.name != "done" {
			t.Errorf("stream ended on %q", last.name)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stream outlived the runner's shutdown")
	}
}
