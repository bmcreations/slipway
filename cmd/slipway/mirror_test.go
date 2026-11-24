package main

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
	"testing"

	"github.com/bmcreations/slipway/internal/board"
	"github.com/bmcreations/slipway/internal/mirror"
)

// The fixtures are invented: no real board, channel, person or task text.
// Text posted to any channel but app carries otherMark, so a test can show
// none of it reaches gh or the output.
const (
	mirrorBoard = "https://board.example.test/team/b0ardid0000000000000001"
	otherMark   = "OTHER-CHANNEL-TEXT"
)

func mirrorID(n int) string { return fmt.Sprintf("msg_00000000-0000-0000-0000-%012d_1", n) }

// mirrorFake is a stand-in vercel and gh. Each logs every call one
// argument per line, so an argument with a space can't pass for two; gh
// also logs its stdin, where an issue's body goes.
type mirrorFake struct {
	t                *testing.T
	dir, repo        string
	vercel, gh, plan string
}

const fakeLog = `{ for a in "$@"; do printf '%s\n' "$a"; done; printf '<<end>>\n'; } >> "$d/$log"
`

func newMirrorFake(t *testing.T) *mirrorFake {
	t.Helper()
	// Neither real CLI can be found by name, so a wiring slip fails rather
	// than reaching the real board or GitHub.
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("SLIPWAY_SERVER", "http://127.0.0.1:1")
	dir := t.TempDir()
	f := &mirrorFake{t: t, dir: dir, repo: filepath.Join(dir, "repo"), vercel: filepath.Join(dir, "vercel"), gh: filepath.Join(dir, "gh"), plan: filepath.Join(dir, "plan.json")}
	vercel := `#!/bin/sh
d='` + dir + `'
log=vercel.log
` + fakeLog + `verb="$2"
case "$verb" in
whoami|channels|tasks|label) f="$verb" ;;
read)
  case "$*" in
  *--label*) f=finished ;;
  *) f="thread-$3" ;;
  esac ;;
*) f=unknown ;;
esac
if [ -f "$d/fail-$verb" ]; then cat "$d/fail-$verb"; exit 1; fi
if [ ! -f "$d/$f.json" ]; then echo "no fixture $f" >&2; exit 3; fi
cat "$d/$f.json"
`
	gh := `#!/bin/sh
d='` + dir + `'
log=gh.log
` + fakeLog + `{ cat; printf '<<end>>\n'; } >> "$d/gh-stdin.log"
case "$1 $2" in
"issue view")
  s=OPEN
  if [ -f "$d/state-$3" ]; then s=$(cat "$d/state-$3"); fi
  printf '{"state":"%s"}\n' "$s" ;;
"issue create")
  if [ -f "$d/fail-create" ]; then echo "HTTP 502" >&2; exit 1; fi
  n=$(cat "$d/next" 2>/dev/null || echo 200)
  n=$((n+1))
  echo "$n" > "$d/next"
  printf 'https://github.com/acme/app/issues/%s\n' "$n" ;;
"issue close") ;;
*) echo "unexpected gh call" >&2; exit 9 ;;
esac
`
	for path, script := range map[string]string{f.vercel: vercel, f.gh: gh} {
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(f.repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.config(`{"version":1,"name":"app","board":{"channel":"app","mirror":{"to":"github","repo":"acme/app"}}}`)
	f.standard()
	return f
}

func (f *mirrorFake) config(raw string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.repo, ".slipway.json"), []byte(raw), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *mirrorFake) set(name string, v any) {
	f.t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, name+".json"), raw, 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *mirrorFake) touch(name, body string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(body), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// calls is each logged call to the named fake, one argument per element.
func (f *mirrorFake) calls(log string) [][]string {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.dir, log))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	var out [][]string
	for _, rec := range strings.Split(string(raw), "<<end>>\n") {
		if rec == "" {
			continue
		}
		out = append(out, strings.Split(strings.TrimSuffix(rec, "\n"), "\n"))
	}
	return out
}

func (f *mirrorFake) reset() {
	for _, n := range []string{"vercel.log", "gh.log", "gh-stdin.log"} {
		_ = os.Remove(filepath.Join(f.dir, n))
	}
}

func (f *mirrorFake) run(args ...string) (int, string, string) {
	f.t.Helper()
	argv := append([]string{"board", "mirror", "-C", f.repo, "-vercel", f.vercel, "-gh", f.gh}, args...)
	var out, errb bytes.Buffer
	code := run(context.Background(), argv, &out, &errb)
	return code, out.String(), errb.String()
}

func mtask(n int, channel, state, kind, text string, labels ...string) board.Thread {
	l := map[string]string{"board.task": state}
	if kind != "" {
		l["kind"] = kind
	}
	for i := 0; i+1 < len(labels); i += 2 {
		l[labels[i]] = labels[i+1]
	}
	return board.Thread{Message: board.Message{ID: mirrorID(n), Channel: channel, Text: text, Labels: l,
		Author: board.Author{ID: "a_pat", Kind: "person", Handle: "pat", Name: "Pat Example"},
		Task:   &board.Task{State: state, Owner: "vercel:user:u_pat", Needs: []string{mirrorID(90)}}}}
}

// standard is a board with channel app and three others whose names
// overlap it, and a task of each kind the mirror decides on.
func (f *mirrorFake) standard() {
	f.set("whoami", map[string]any{"actor": "vercel:user:u_pat", "kind": "person", "handle": "pat", "board": mirrorBoard, "can": map[string][]string{"*": {"read", "label"}}})
	f.set("channels", map[string]any{"channels": []map[string]string{{"path": "app"}, {"path": "app-x"}, {"path": "x/app"}, {"path": "ops"}}, "next": nil})
	withReply := func(t board.Thread, text string) board.Thread {
		t.Replies = 1
		f.set("thread-"+t.Message.ID, map[string]any{"message": t.Message, "replies": []board.Message{{ID: mirrorID(99), Channel: t.Message.Channel, Text: text}}})
		return t
	}
	other := mtask(12, "ops", board.Ready, "bug", otherMark+" three")
	other.Replies = 1 // no thread fixture: reading it fails the run
	f.set("tasks", map[string]any{"tasks": []board.Thread{
		mtask(1, "app", board.Ready, "bug", "Crash on start. Every time.\nask @sam"),
		mtask(2, "app", board.Claimed, "feature", "Add export"),
		mtask(3, "app", board.Waiting, "bug", "Merge after the launch"),
		mtask(4, "app", board.Ready, "bug", "Keep it here", "mirror", "no"),
		mtask(5, "app", board.Ready, "bug", "Same as the ops one"),
		mtask(6, "app", board.Ready, "bug", "Follows "+mirrorID(3)),
		mtask(7, "app", board.Ready, "bug", "Copied by label", "github", "acme/app#99"),
		withReply(mtask(8, "app", board.Ready, "feature", "Copied by hand"), "Mirrored to GitHub: https://github.com/acme/app/issues/100"),
		withReply(mtask(9, "app", board.Ready, "bug", "Mentioned only"), "see https://github.com/acme/app/issues/7"),
		mtask(10, "app-x", board.Ready, "bug", otherMark+" one"),
		mtask(11, "x/app", board.Ready, "bug", otherMark+" two"),
		other,
		mtask(13, "app", board.Ready, "chore", "Rotate the keys"),
		mtask(14, "app", board.BlockedSt, "bug", "Drops frames on phone.tail0000.ts.net"),
	}, "cursor": ""})
	f.set("finished", map[string]any{"threads": []board.Thread{
		mtask(20, "app", board.Completed, "bug", "Done one", "github", "acme/app#120"),
		mtask(21, "app", board.Canceled, "feature", "Dropped one", "github", "acme/app#121"),
		mtask(22, "app", board.Completed, "bug", "Closed already", "github", "acme/app#122"),
		withReply(mtask(23, "app", board.Completed, "bug", "Never copied"), "fixed in https://github.com/acme/app/issues/9"),
		mtask(24, "ops", board.Completed, "bug", otherMark+" four", "github", "acme/app#130"),
	}, "cursor": "x"})
	f.touch("state-122", "CLOSED")
	f.set("label", map[string]any{"id": mirrorID(1)})
}

func verbs(calls [][]string) []string {
	var out []string
	for _, c := range calls {
		out = append(out, strings.Join(c[:2], " "))
	}
	return out
}

func TestMirrorDryRun(t *testing.T) {
	f := newMirrorFake(t)
	code, out, errs := f.run("-board-url", mirrorBoard)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if !strings.Contains(out, "2 open, 2 close, 3 linked, 5 skipped, 3 held") || !strings.Contains(out, "dry run: nothing changed") {
		t.Fatalf("output:\n%s", out)
	}
	if strings.Contains(out, otherMark) || strings.Contains(out, "@sam") || !strings.Contains(out, "ask sam") {
		t.Fatalf("output:\n%s", out)
	}
	for _, v := range verbs(f.calls("vercel.log")) {
		if v != "board channels" && v != "board tasks" && v != "board read" {
			t.Errorf("dry run ran vercel %s", v)
		}
	}
	var views []string
	for _, c := range f.calls("gh.log") {
		if strings.Join(c[:2], " ") != "issue view" {
			t.Errorf("dry run ran gh %q", c)
		}
		views = append(views, c[2])
	}
	if strings.Join(views, ",") != "120,121,122" {
		t.Errorf("issue views %q, want only the linked finished tasks in app", views)
	}

	f.reset()
	code, out, errs = f.run("-board-url", mirrorBoard, "-json", "-plan", f.plan)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	var rep mirrorReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := map[int]string{1: "open", 2: "open", 3: "skipped waiting", 4: "skipped mirror=no",
		5: "held the name of another board channel (ops)", 6: "held " + mirror.HoldMessageID,
		7: "linked by github label", 8: "linked by Mirrored to GitHub: reply",
		9: "skipped references issue 7; check by hand", 13: "skipped kind chore is not mirrored",
		14: "held " + mirror.HoldTailnetName, 20: "close completed", 21: "close canceled",
		22: "linked completed, issue already closed", 23: "skipped completed, never mirrored"}
	got := map[string]string{}
	for _, o := range rep.Tasks {
		got[o.ID] = strings.TrimSpace(string(o.Action) + " " + o.Reason)
	}
	for n, w := range want {
		if got[mirrorID(n)] != w {
			t.Errorf("task %d: %q, want %q", n, got[mirrorID(n)], w)
		}
	}
	if len(got) != len(want) || rep.Repo != "acme/app" || rep.Channel != "app" {
		t.Errorf("report: %d tasks, %s %s", len(got), rep.Repo, rep.Channel)
	}
	st, err := os.Stat(f.plan)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("plan: %v %v", st, err)
	}
	raw, _ := os.ReadFile(f.plan)
	if strings.Contains(string(raw), "Crash") || strings.Contains(string(raw), otherMark) {
		t.Errorf("the plan holds task text: %s", raw)
	}
	p, err := mirror.ReadPlan(bytes.NewReader(raw))
	if err != nil || len(p.Entries) != 4 {
		t.Fatalf("plan %+v %v", p, err)
	}
}

func TestMirrorApplyMakesExactlyThePlannedCalls(t *testing.T) {
	f := newMirrorFake(t)
	if code, _, errs := f.run("-board-url", mirrorBoard, "-plan", f.plan); code != 0 {
		t.Fatalf("plan: %s", errs)
	}
	f.reset()
	code, out, errs := f.run("-board-url", mirrorBoard, "-apply", f.plan)
	if code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, errs, out)
	}
	repo := []string{"--repo", "acme/app"}
	wantGH := [][]string{
		append([]string{"issue", "view", "120"}, append(repo, "--json", "state")...),
		append([]string{"issue", "close", "120"}, append(repo, "--reason=completed", "--comment=The board task this was copied from is completed.")...),
		append([]string{"issue", "view", "121"}, append(repo, "--json", "state")...),
		append([]string{"issue", "close", "121"}, append(repo, "--reason=not planned", "--comment=The board task this was copied from was canceled.")...),
		append([]string{"issue", "create"}, append(repo, "--title=Crash on start", "--label=bug", "--body-file", "-")...),
		append([]string{"issue", "create"}, append(repo, "--title=Add export", "--label=enhancement", "--body-file", "-")...),
	}
	if got := f.calls("gh.log"); fmt.Sprint(got) != fmt.Sprint(wantGH) {
		t.Fatalf("gh calls\n%q\nwant\n%q", got, wantGH)
	}
	stdin := f.calls("gh-stdin.log")
	// Only the creates send stdin; the views' and closes' empty records drop out.
	if len(stdin) != 2 || strings.Join(stdin[0], "\n") != "Every time.\n\nask sam\n\nCopied from the team board." || strings.Join(stdin[1], "\n") != "Copied from the team board." {
		t.Fatalf("gh stdin %q", stdin)
	}
	var labels [][]string
	for _, c := range f.calls("vercel.log") {
		switch c[1] {
		case "channels", "tasks", "read", "whoami":
		case "label":
			labels = append(labels, c)
		default:
			t.Errorf("apply ran vercel %q", c)
		}
	}
	wantLabels := [][]string{
		{"board", "label", mirrorID(1), "github=acme/app#201", "--if-unset", "github", "--json", "--url", mirrorBoard},
		{"board", "label", mirrorID(2), "github=acme/app#202", "--if-unset", "github", "--json", "--url", mirrorBoard},
	}
	if fmt.Sprint(labels) != fmt.Sprint(wantLabels) {
		t.Fatalf("label calls\n%q\nwant\n%q", labels, wantLabels)
	}
	for _, log := range []string{"gh.log", "gh-stdin.log"} {
		raw, _ := os.ReadFile(filepath.Join(f.dir, log))
		if strings.Contains(string(raw), otherMark) || strings.Contains(string(raw), "@sam") {
			t.Errorf("%s holds text it must not:\n%s", log, raw)
		}
	}
	if !strings.Contains(out, "https://github.com/acme/app/issues/201") {
		t.Errorf("output:\n%s", out)
	}
}

func TestMirrorApplyRefusesAnEditedTask(t *testing.T) {
	f := newMirrorFake(t)
	f.set("finished", map[string]any{"threads": []board.Thread{}})
	if code, _, errs := f.run("-board-url", mirrorBoard, "-plan", f.plan); code != 0 {
		t.Fatalf("plan: %s", errs)
	}
	var tasks struct {
		Tasks []board.Thread `json:"tasks"`
	}
	raw, _ := os.ReadFile(filepath.Join(f.dir, "tasks.json"))
	if err := json.Unmarshal(raw, &tasks); err != nil {
		t.Fatal(err)
	}
	tasks.Tasks[0].Message.Text = "Crash on start, edited after the plan"
	f.set("tasks", tasks)
	f.reset()
	code, out, _ := f.run("-board-url", mirrorBoard, "-apply", f.plan)
	if code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, out)
	}
	if !strings.Contains(out, mirrorID(1)+"  refused: its text changed") {
		t.Fatalf("output:\n%s", out)
	}
	var titles []string
	for _, c := range f.calls("gh.log") {
		if c[1] == "create" {
			titles = append(titles, c[4])
		}
	}
	if strings.Join(titles, "|") != "--title=Add export" {
		t.Fatalf("creates %q, want only the unchanged task", titles)
	}
}

func TestMirrorApplyLabelFailureNamesTheIssue(t *testing.T) {
	f := newMirrorFake(t)
	f.set("finished", map[string]any{"threads": []board.Thread{}})
	if code, _, errs := f.run("-board-url", mirrorBoard, "-plan", f.plan); code != 0 {
		t.Fatalf("plan: %s", errs)
	}
	f.touch("fail-label", `{"status":"error","error":{"code":"forbidden","message":"no"}}`)
	f.reset()
	code, out, errs := f.run("-board-url", mirrorBoard, "-apply", f.plan)
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	url := "https://github.com/acme/app/issues/201"
	if !strings.Contains(out, url) || !strings.Contains(errs, url) || !strings.Contains(errs, "set github=acme/app#201 on task "+mirrorID(1)+" by hand") {
		t.Fatalf("out:\n%s\nerr:\n%s", out, errs)
	}
	if n := len(f.calls("gh.log")); n != 1 {
		t.Fatalf("%d gh calls, want the one create: the second open must not run", n)
	}
}

func TestMirrorNeedsLabelPermission(t *testing.T) {
	f := newMirrorFake(t)
	f.set("finished", map[string]any{"threads": []board.Thread{}})
	if code, _, errs := f.run("-board-url", mirrorBoard, "-plan", f.plan); code != 0 {
		t.Fatalf("plan: %s", errs)
	}
	f.set("whoami", map[string]any{"actor": "vercel:user:u_pat", "board": mirrorBoard, "can": map[string][]string{"*": {"read"}}})
	f.reset()
	if code, _, _ := f.run("-board-url", mirrorBoard, "-apply", f.plan); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if n := len(f.calls("gh.log")); n != 0 {
		t.Fatalf("%d gh calls: an issue opened that couldn't be linked", n)
	}
}

func TestMirrorWithoutABlockDoesNothing(t *testing.T) {
	f := newMirrorFake(t)
	for name, cfg := range map[string]string{
		"build only":       `{"version":1,"name":"app","android":{"steps":[["./gradlew","assembleDebug"]],"apk":"*.apk"}}`,
		"board, no mirror": `{"version":1,"name":"app","board":{"channel":"app"}}`,
	} {
		f.config(cfg)
		code, out, errs := f.run()
		if code != 0 || !strings.Contains(out, "no board mirror block: nothing to copy") {
			t.Errorf("%s: exit %d %q %q", name, code, out, errs)
		}
	}
	if err := os.Remove(filepath.Join(f.repo, ".slipway.json")); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := f.run(); code != 1 || !strings.Contains(errs, ".slipway.json") {
		t.Errorf("no config: exit %d %q", code, errs)
	}
	if v, g := f.calls("vercel.log"), f.calls("gh.log"); len(v)+len(g) != 0 {
		t.Fatalf("calls %q %q, want none", v, g)
	}
}

func TestMirrorBoardURLFromServe(t *testing.T) {
	f := newMirrorFake(t)
	var snap any = map[string]any{"viewer": map[string]any{"board": mirrorBoard}, "channels": []string{}, "tasks": []any{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/board" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"snapshot": snap})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SLIPWAY_SERVER", srv.URL)
	if code, out, errs := f.run(); code != 0 || !strings.Contains(out, "2 open") {
		t.Fatalf("exit %d %q %q", code, out, errs)
	}
	snap = nil
	if code, _, errs := f.run(); code != 1 || !strings.Contains(errs, "-board-url") {
		t.Fatalf("no snapshot: exit %d %q", code, errs)
	}
}

func TestMirrorFlags(t *testing.T) {
	f := newMirrorFake(t)
	for name, args := range map[string][]string{
		"plan and apply":  {"-plan", "a.json", "-apply", "b.json"},
		"C and config":    {"-config", "x.json"},
		"extra argument":  {"now"},
		"http board":      {"-board-url", "http://board.example.test/b"},
		"unknown flag":    {"-force"},
		"flag-like board": {"-board-url", "-x"},
	} {
		if code, _, errs := f.run(args...); code != 2 {
			t.Errorf("%s: exit %d %q, want 2", name, code, errs)
		}
	}
	f.touch("bad-plan.json", `{"version":1,"repo":"acme/app","channel":"app","entries":[{"id":"msg_x","action":"open","hash":"x"}]}`)
	if code, _, _ := f.run("-board-url", mirrorBoard, "-apply", filepath.Join(f.dir, "bad-plan.json")); code != 1 {
		t.Errorf("bad plan: exit %d, want 1", code)
	}
	if v, g := f.calls("vercel.log"), f.calls("gh.log"); len(v)+len(g) != 0 {
		t.Fatalf("calls %q %q, want none", v, g)
	}
}
