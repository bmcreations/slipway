package board

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The fixtures are invented: no real board, channel, actor or task text.
const (
	testBoard = "https://board.example.test/team/board"
	me        = "vercel:user:u_me"
	helper    = "vercel:user:u_me+helper"
	other     = "vercel:user:u_other"
)

// fake is a stand-in vercel CLI: a script that logs each argv and prints
// the fixture its verb and arguments name, from dir.
type fake struct {
	t   *testing.T
	dir string
	bin string
}

func newFake(t *testing.T) *fake {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "vercel")
	script := `#!/bin/sh
d='` + dir + `'
printf '%s\n' "$*" >> "$d/argv.log"
verb="$2"
after=first
prev=
for a in "$@"; do
  if [ "$prev" = "--after" ]; then after="$a"; fi
  prev="$a"
done
case "$verb" in
whoami) f=whoami ;;
channels)
  if [ "$after" = first ]; then f=channels; else f="channels-$after"; fi ;;
tasks) f="tasks-$after" ;;
label) f=label ;;
read)
  arg=$(printf '%s' "$3" | tr / _)
  case "$*" in
  *--label*) f="finished-$arg" ;;
  *) f="read-$arg" ;;
  esac ;;
*) f=unknown ;;
esac
if [ -f "$d/sleep" ]; then sleep "$(cat "$d/sleep")"; fi
if [ -f "$d/fail-$verb" ]; then cat "$d/fail-$verb"; exit 1; fi
if [ ! -f "$d/$f.json" ]; then echo "no fixture $f" >&2; exit 3; fi
echo '<claude-code-hint v="1" />' >&2
cat "$d/$f.json"
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &fake{t: t, dir: dir, bin: bin}
}

func (f *fake) set(name string, v any) {
	f.t.Helper()
	raw, ok := v.(string)
	if !ok {
		b, err := json.Marshal(v)
		if err != nil {
			f.t.Fatal(err)
		}
		raw = string(b)
	}
	if err := os.WriteFile(filepath.Join(f.dir, name+".json"), []byte(raw), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fake) fail(verb, stdout string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, "fail-"+verb), []byte(stdout), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fake) unfail(verb string) { _ = os.Remove(filepath.Join(f.dir, "fail-"+verb)) }

func (f *fake) argv() []string {
	raw, err := os.ReadFile(filepath.Join(f.dir, "argv.log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func (f *fake) client() *Client {
	return &Client{Bin: f.bin, URL: testBoard, Timeout: 10 * time.Second}
}

var t0 = time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)

func msg(id, channel, text string, labels map[string]string, author string, task *Task) Message {
	name, handle, kind := "Pat Example", "pat", "person"
	if author == helper {
		name, handle, kind = "Helper", "helper", "agent"
	} else if author == other {
		name, handle, kind = "Sam Other", "sam", "person"
	}
	return Message{
		ID: id, Channel: channel, Text: text, Labels: labels,
		Author: Author{ID: "a_" + handle, Kind: kind, Handle: handle, Name: name},
		By:     &By{Actor: author, Principal: strings.Split(author, "+")[0]},
		Thread: "thr_" + id, CreatedAt: t0, Task: task,
	}
}

func id(n int) string { return fmt.Sprintf("msg_00000000-0000-0000-0000-%012d_1", n) }

// standard is a small board: two channels, open tasks of every kind the
// views care about, one failed task, a milestone and a mention.
func standard(f *fake) {
	f.set("whoami", map[string]any{"actor": me, "principal": me, "kind": "person", "handle": "pat", "name": "Pat Example", "board": testBoard, "can": map[string]any{}})
	f.set("channels", map[string]any{"channels": []map[string]string{{"path": "ops"}, {"path": "web/app"}}, "next": nil})
	blocked := msg(id(1), "ops", "rotate the <b>staging</b> keys\nthen tell the team", map[string]string{"kind": "chore", "board.task": "blocked"}, helper,
		&Task{State: BlockedSt, Owner: me, By: helper, Blocked: &Blocked{Kind: "held", Reason: "needs a person to approve"}})
	forMe := msg(id(2), "web/app", "review the login copy", map[string]string{"kind": "docs"}, other,
		&Task{State: Ready, Owner: other, By: other, For: me})
	claimed := msg(id(3), "web/app", "fix the crash on launch", map[string]string{"kind": "bug", "area": "ios"}, other,
		&Task{State: Claimed, Owner: other, By: other, Epoch: 1, Claim: &Claim{Actor: helper, Until: t0.Add(time.Hour)}})
	waiting := msg(id(4), "web/app", "ship the release", map[string]string{"kind": "feature"}, other,
		&Task{State: Waiting, Owner: other, By: other, Needs: []string{id(3), id(9)}})
	f.set("tasks-first", map[string]any{"tasks": []Thread{{Message: blocked}, {Message: forMe, Replies: 2}, {Message: claimed}, {Message: waiting}}, "cursor": "c1"})
	failed := msg(id(5), "ops", "nightly backup", map[string]string{"kind": "chore", "board.task": "failed"}, me,
		&Task{State: Failed, Owner: me, By: me, Reason: "disk full"})
	f.set("finished-ops", map[string]any{"threads": []Thread{{Message: failed}}, "cursor": "x", "older": nil})
	f.set("finished-web_app", map[string]any{"threads": []Thread{}, "cursor": "x", "older": nil})
	milestone := msg(id(6), "web/app", "beta to testers", map[string]string{"kind": "milestone", "date": "2026-11-25"}, other, nil)
	mention := msg(id(7), "ops", "hey @pat can you look", nil, other, nil)
	selfMention := msg(id(8), "ops", "note to self @pat", nil, me, nil)
	f.set("read-ops", map[string]any{"threads": []Thread{{Message: mention, Replies: 1}, {Message: selfMention}, {Message: blocked}}, "cursor": "x", "older": nil})
	f.set("read-web_app", map[string]any{"threads": []Thread{{Message: milestone}}, "cursor": "x", "older": nil})
}

func TestRunRefusesEveryOtherVerb(t *testing.T) {
	f := newFake(t)
	standard(f)
	c := f.client()
	for _, verb := range []string{"post", "reply", "edit", "delete", "label", "react", "schedule", "sync", "conformance", "wait", "watch", "", "tasks create"} {
		if _, err := c.run(context.Background(), verb, nil); err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("verb %q: err %v, want refused", verb, err)
		}
	}
	if got := f.argv(); len(got) != 0 {
		t.Fatalf("a refused verb started a process: %q", got)
	}
}

func TestRefreshRunsOnlyReadVerbs(t *testing.T) {
	f := newFake(t)
	standard(f)
	c := NewCache(f.client(), time.Minute, t.Logf)
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Thread(context.Background(), id(1)); err == nil {
		t.Log("thread fixture missing is fine; argv is what's checked")
	}
	lines := f.argv()
	if len(lines) == 0 {
		t.Fatal("no calls logged")
	}
	for _, l := range lines {
		w := strings.Fields(l)
		if len(w) < 2 || w[0] != "board" || !readVerbs[w[1]] {
			t.Errorf("call %q: not a board read verb", l)
		}
		if !strings.HasSuffix(l, "--json --url "+testBoard) {
			t.Errorf("call %q: want --json --url <board> last", l)
		}
		for _, bad := range []string{"--ensure", "--as", "--name", "--avatar"} {
			if strings.Contains(l, bad) {
				t.Errorf("call %q carries %s", l, bad)
			}
		}
		if w[1] == "tasks" && len(w) > 2 && !strings.HasPrefix(w[2], "--") {
			t.Errorf("call %q: tasks with a positional, which it could read as a subcommand", l)
		}
	}
}

func TestEmptyBoardEncodesEmptyLists(t *testing.T) {
	f := newFake(t)
	f.set("whoami", map[string]any{"actor": me, "principal": me, "kind": "person", "handle": "pat", "name": "Pat Example", "board": testBoard, "can": map[string]any{}})
	f.set("channels", map[string]any{"channels": []map[string]string{}, "next": nil})
	f.set("tasks-first", map[string]any{"tasks": []Thread{}, "cursor": "c1"})
	c := NewCache(f.client(), time.Minute, t.Logf)
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(c.Status().Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"channels", "tasks", "finished", "recent", "mentions"} {
		if !strings.Contains(string(raw), `"`+k+`":[]`) {
			t.Errorf("%s is not [] in %s", k, raw)
		}
	}
}

func TestSnapshotAndViews(t *testing.T) {
	f := newFake(t)
	standard(f)
	c := NewCache(f.client(), time.Minute, t.Logf)
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := c.Status()
	if st.Snapshot == nil || st.StaleSince != nil || st.Error != "" {
		t.Fatalf("status %+v", st)
	}
	s := st.Snapshot
	if len(s.Tasks) != 4 || len(s.Finished) != 1 || len(s.Channels) != 2 || s.Truncated {
		t.Fatalf("snapshot: %d tasks, %d finished, %d channels, truncated %v", len(s.Tasks), len(s.Finished), len(s.Channels), s.Truncated)
	}
	if len(s.Mentions) != 1 || s.Mentions[0].Message.ID != id(7) {
		t.Fatalf("mentions %+v: want only the one someone else wrote", s.Mentions)
	}

	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.Local)
	v := Build(st, ParseFilter(url.Values{}), now)
	why := map[string][]string{}
	for _, c := range v.NeedsYou {
		why[c.ID] = c.Why
	}
	want := map[string]string{id(1): "Held for a person", id(2): "Assigned to you", id(5): "Failed, and it's yours", id(6): "Milestone in 2 days", id(7): "Mentions you"}
	for k, w := range want {
		if len(why[k]) == 0 || why[k][0] != w {
			t.Errorf("needs you %s: %q, want %q", k, why[k], w)
		}
	}
	if len(why) != len(want) {
		t.Errorf("needs you has %d cards, want %d: %v", len(why), len(want), why)
	}
	if v.NeedsYou[0].ID != id(1) {
		t.Errorf("needs you starts with %s, want the held task", v.NeedsYou[0].ID)
	}
	if len(v.Milestones) != 1 || v.Milestones[0].Due != "in 2 days" {
		t.Errorf("milestones %+v", v.Milestones)
	}

	cards := map[string]Card{}
	var names []string
	for _, g := range v.Groups {
		names = append(names, g.Name)
		for _, c := range g.Cards {
			cards[c.ID] = c
		}
	}
	if strings.Join(names, ",") != "blocked,waiting,ready,claimed,failed" {
		t.Errorf("groups %v", names)
	}
	if c := cards[id(3)]; c.ClaimedBy != "Helper" || c.ClaimUntil == "" {
		t.Errorf("claimed card: by %q until %q", c.ClaimedBy, c.ClaimUntil)
	}
	if c := cards[id(2)]; c.For != "you" || c.Replies != 2 {
		t.Errorf("for-me card: for %q replies %d", c.For, c.Replies)
	}
	w := cards[id(4)].WaitsOn
	if len(w) != 2 || !w[0].Known || w[0].Text != "fix the crash on launch" || w[0].State != Claimed || w[1].Known {
		t.Errorf("waits on %+v", w)
	}
	if c := cards[id(1)]; c.Blocked != "needs a person to approve" || len(c.Labels) != 0 || c.Kind != "chore" {
		t.Errorf("blocked card: %+v", c)
	}
	if c := cards[id(3)]; len(c.Labels) != 1 || c.Labels[0] != (Chip{"area", "ios"}) {
		t.Errorf("labels %+v: want area=ios only, no kind or board.*", c.Labels)
	}

	g := Build(st, ParseFilter(url.Values{"channel": {"web/app"}, "state": {"open"}, "group": {"kind"}}), now)
	var kinds []string
	for _, gr := range g.Groups {
		kinds = append(kinds, gr.Name)
	}
	if strings.Join(kinds, ",") != "bug,docs,feature" || g.Shown != 3 {
		t.Errorf("web/app open by kind: %v (%d shown)", kinds, g.Shown)
	}
	q := Build(st, ParseFilter(url.Values{"q": {"CRASH"}}), now)
	if q.Shown != 1 {
		t.Errorf("q=CRASH shows %d, want 1", q.Shown)
	}
}

func TestStaleKeepsLastGood(t *testing.T) {
	f := newFake(t)
	standard(f)
	c := NewCache(f.client(), time.Minute, t.Logf)
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	good := c.Status().Snapshot

	f.fail("channels", `{"status":"error","reason":"unauthorized","message":"sign in again"}`)
	err := c.Refresh(context.Background())
	if err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("refresh err %v, want the board's reason", err)
	}
	st := c.Status()
	if st.Snapshot != good || st.StaleSince == nil || !strings.Contains(st.Error, "sign in again") {
		t.Fatalf("after a failed refresh: %+v", st)
	}
	since := *st.StaleSince
	_ = c.Refresh(context.Background())
	if got := c.Status().StaleSince; got == nil || !got.Equal(since) {
		t.Fatalf("staleSince moved on a second failure: %v, want %v", got, since)
	}
	v := Build(c.Status(), Filter{}, time.Now())
	if !v.HasData || !v.Stale || len(v.Groups) == 0 {
		t.Fatalf("a stale view must keep the last good board: %+v", v)
	}

	f.unfail("channels")
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := c.Status(); st.StaleSince != nil || st.Error != "" || st.Snapshot == good {
		t.Fatalf("after recovery: %+v", st)
	}
}

func TestFailedAnswersAreNeverEmpty(t *testing.T) {
	cases := map[string]func(f *fake){
		"error status, exit 0":    func(f *fake) { f.set("tasks-first", `{"status":"error","reason":"not_supported","message":"no"}`) },
		"error status, exit 1":    func(f *fake) { f.fail("tasks", `{"status":"error","reason":"forbidden","message":"no"}`) },
		"exit 1, no json":         func(f *fake) { f.fail("tasks", "") },
		"no tasks key":            func(f *fake) { f.set("tasks-first", `{"cursor":"c"}`) },
		"not json":                func(f *fake) { f.set("tasks-first", `Error: something broke`) },
		"a channel read fails":    func(f *fake) { f.fail("read", `{"status":"error","reason":"rate_limited","message":"slow down"}`) },
		"threads is not an array": func(f *fake) { f.set("read-ops", `{"threads":{"x":1}}`) },
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			standard(f)
			breakIt(f)
			c := NewCache(f.client(), time.Minute, t.Logf)
			if err := c.Refresh(context.Background()); err == nil {
				t.Fatal("refresh worked")
			}
			st := c.Status()
			if st.Snapshot != nil || st.StaleSince == nil || st.Error == "" {
				t.Fatalf("status %+v: want no snapshot, stale, with the error", st)
			}
			v := Build(st, Filter{}, time.Now())
			if v.HasData || v.Error == "" {
				t.Fatalf("view %+v: want no board and the error", v)
			}
		})
	}
}

func TestOpenTasksPages(t *testing.T) {
	page := func(from, n int, cursor string) map[string]any {
		var list []Thread
		for i := 0; i < n; i++ {
			list = append(list, Thread{Message: msg(id(from+i), "ops", "task", nil, other, &Task{State: Ready, Owner: other})})
		}
		return map[string]any{"tasks": list, "cursor": cursor}
	}
	t.Run("short page ends", func(t *testing.T) {
		f := newFake(t)
		f.set("tasks-first", page(0, taskPage, "c1"))
		f.set("tasks-c1", page(1000, 3, "c2"))
		list, trunc, err := f.client().OpenTasks(context.Background())
		if err != nil || len(list) != taskPage+3 || trunc {
			t.Fatalf("%d tasks, truncated %v, err %v", len(list), trunc, err)
		}
	})
	t.Run("empty page with the same cursor ends", func(t *testing.T) {
		f := newFake(t)
		f.set("tasks-first", page(0, taskPage, "c1"))
		f.set("tasks-c1", page(0, 0, "c1"))
		list, trunc, err := f.client().OpenTasks(context.Background())
		if err != nil || len(list) != taskPage || trunc {
			t.Fatalf("%d tasks, truncated %v, err %v", len(list), trunc, err)
		}
	})
	t.Run("an unchanged cursor ends", func(t *testing.T) {
		f := newFake(t)
		f.set("tasks-first", page(0, taskPage, "c1"))
		f.set("tasks-c1", page(1000, taskPage, "c1"))
		list, trunc, err := f.client().OpenTasks(context.Background())
		if err != nil || len(list) != 2*taskPage || trunc || len(f.argv()) != 2 {
			t.Fatalf("%d tasks, truncated %v, %d calls, err %v", len(list), trunc, len(f.argv()), err)
		}
	})
	t.Run("the cap truncates", func(t *testing.T) {
		f := newFake(t)
		f.set("tasks-first", page(0, taskPage, "c1"))
		for i := 1; i <= taskPages; i++ {
			f.set(fmt.Sprintf("tasks-c%d", i), page(i*1000, taskPage, fmt.Sprintf("c%d", i+1)))
		}
		list, trunc, err := f.client().OpenTasks(context.Background())
		if err != nil || len(list) != taskPage*taskPages || !trunc || len(f.argv()) != taskPages {
			t.Fatalf("%d tasks, truncated %v, %d calls, err %v", len(list), trunc, len(f.argv()), err)
		}
	})
	t.Run("a cursor that reads as a flag is refused", func(t *testing.T) {
		f := newFake(t)
		f.set("tasks-first", page(0, taskPage, "--ensure"))
		if _, _, err := f.client().OpenTasks(context.Background()); err == nil {
			t.Fatal("followed a cursor starting with -")
		}
		if n := len(f.argv()); n != 1 {
			t.Fatalf("%d calls, want 1", n)
		}
	})
}

func TestArgumentsAreChecked(t *testing.T) {
	f := newFake(t)
	c := f.client()
	for _, ch := range []string{"", "-n", "--ensure", "Ops", "a b", "ops;rm", "../x"} {
		if _, err := c.ChannelThreads(context.Background(), ch, 5, false); err == nil {
			t.Errorf("channel %q passed", ch)
		}
	}
	for _, bad := range []string{"", "812", "msg_x_1", "--url", "msg_00ab_1 --ensure"} {
		if _, err := c.Thread(context.Background(), bad); err == nil {
			t.Errorf("id %q passed", bad)
		}
	}
	for _, u := range []string{"http://board.example.test", "-x", "https://", "ftp://x"} {
		if err := CheckURL(u); err == nil {
			t.Errorf("board URL %q passed", u)
		}
	}
	if n := len(f.argv()); n != 0 {
		t.Fatalf("%d calls ran with bad arguments", n)
	}
}

func TestTimeoutKillsTheCall(t *testing.T) {
	f := newFake(t)
	standard(f)
	if err := os.WriteFile(filepath.Join(f.dir, "sleep"), []byte("20"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := f.client()
	c.Timeout = 300 * time.Millisecond
	start := time.Now()
	_, err := c.Whoami(context.Background())
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err %v, want timed out", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v after a 300ms timeout", d)
	}
}

func TestThreadCache(t *testing.T) {
	f := newFake(t)
	root := msg(id(1), "ops", "root", nil, other, nil)
	reply := msg(id(2), "ops", "a reply", nil, me, nil)
	f.set("read-"+id(1), map[string]any{"message": root, "replies": []Message{reply}, "cursor": "x"})
	c := NewCache(f.client(), time.Minute, t.Logf)
	now := t0
	c.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		th, err := c.Thread(context.Background(), id(1))
		if err != nil || th.Message.Text != "root" || len(th.Replies) != 1 {
			t.Fatalf("thread %+v err %v", th, err)
		}
	}
	if n := len(f.argv()); n != 1 {
		t.Fatalf("%d calls for three reads inside the TTL, want 1", n)
	}
	// Fill the per-minute cap with other threads. Past it, a cached thread is
	// served however old, and an unknown one is ErrBusy.
	now = now.Add(threadTTL)
	for i := 0; i < threadCalls-1; i++ {
		n := 100 + i
		f.set("read-"+id(n), map[string]any{"message": msg(id(n), "ops", "other", nil, other, nil), "replies": []Message{}, "cursor": "x"})
		if _, err := c.Thread(context.Background(), id(n)); err != nil {
			t.Fatal(err)
		}
	}
	calls := len(f.argv())
	if th, err := c.Thread(context.Background(), id(1)); err != nil || th.Message.Text != "root" {
		t.Fatalf("past the cap: %+v, %v; want the old copy", th, err)
	}
	if _, err := c.Thread(context.Background(), id(3)); !errors.Is(err, ErrBusy) {
		t.Fatalf("err %v, want ErrBusy", err)
	}
	if n := len(f.argv()); n != calls {
		t.Fatalf("%d calls past the cap, want none", n-calls)
	}
	f.set("read-"+id(1), `{"status":"error","reason":"not_found","message":"gone"}`)
	now = now.Add(threadWindow)
	if _, err := c.Thread(context.Background(), id(1)); err == nil {
		t.Fatal("an error answer read as a thread")
	}
}

func TestMentions(t *testing.T) {
	for text, want := range map[string]bool{
		"@pat look":        true,
		"ping @Pat.":       true,
		"(@pat)":           true,
		"@patrick":         false,
		"mail pat@pat.com": false,
		"x@pat":            false,
		"@pat_two":         false,
		"no mention":       false,
	} {
		if got := Mentions(text, "pat"); got != want {
			t.Errorf("Mentions(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestParseFilterDropsWhatItDoesNotTake(t *testing.T) {
	f := ParseFilter(url.Values{"channel": {"--ensure"}, "state": {"bogus"}, "kind": {"<b>"}, "group": {"x"}, "q": {strings.Repeat("a", 300)}})
	if f != (Filter{Group: "state"}) {
		t.Fatalf("filter %+v", f)
	}
}

func TestChannelNamesPages(t *testing.T) {
	page := func(next any, paths ...string) map[string]any {
		var list []map[string]string
		for _, p := range paths {
			list = append(list, map[string]string{"path": p})
		}
		return map[string]any{"channels": list, "next": next}
	}
	t.Run("follows next and keeps every name", func(t *testing.T) {
		f := newFake(t)
		// "Odd Name" is one Channels drops; the mirror needs it to hold a task.
		f.set("channels", page("c1", "ops", "Odd Name"))
		f.set("channels-c1", page(nil, "web/app"))
		names, complete, err := f.client().ChannelNames(context.Background())
		if err != nil || !complete || strings.Join(names, "|") != "ops|Odd Name|web/app" {
			t.Fatalf("%q complete %v err %v", names, complete, err)
		}
		if got := f.argv(); len(got) != 2 || !strings.HasPrefix(got[1], "board channels --after c1 --json --url ") {
			t.Fatalf("argv %q", got)
		}
	})
	t.Run("the cap is not complete", func(t *testing.T) {
		f := newFake(t)
		f.set("channels", page("c1", "a0"))
		for i := 1; i <= taskPages; i++ {
			f.set(fmt.Sprintf("channels-c%d", i), page(fmt.Sprintf("c%d", i+1), fmt.Sprintf("a%d", i)))
		}
		names, complete, err := f.client().ChannelNames(context.Background())
		if err != nil || complete || len(names) != taskPages {
			t.Fatalf("%d names, complete %v, err %v", len(names), complete, err)
		}
	})
	t.Run("a cursor that reads as a flag is refused", func(t *testing.T) {
		f := newFake(t)
		f.set("channels", page("--ensure", "ops"))
		if _, _, err := f.client().ChannelNames(context.Background()); err == nil {
			t.Fatal("followed a cursor starting with -")
		}
		if n := len(f.argv()); n != 1 {
			t.Fatalf("%d calls, want 1", n)
		}
	})
}

func TestClosedTasks(t *testing.T) {
	f := newFake(t)
	done := msg(id(1), "web/app", "ship it", map[string]string{"kind": "bug", "board.task": Completed}, other, &Task{State: Completed})
	f.set("finished-web_app", map[string]any{"threads": []Thread{{Message: done}}, "cursor": "x"})
	list, err := f.client().ClosedTasks(context.Background(), "web/app", 100)
	if err != nil || len(list) != 1 || list[0].Message.ID != id(1) {
		t.Fatalf("%+v %v", list, err)
	}
	want := "board read web/app -n 100 --label board.task=completed|canceled --json --url " + testBoard
	if got := f.argv(); len(got) != 1 || got[0] != want {
		t.Fatalf("argv %q, want %q", got, want)
	}
	for _, c := range []struct {
		ch string
		n  int
	}{{"--ensure", 5}, {"web/app", 0}, {"web/app", 501}} {
		if _, err := f.client().ClosedTasks(context.Background(), c.ch, c.n); err == nil {
			t.Errorf("%q %d passed", c.ch, c.n)
		}
	}
	if n := len(f.argv()); n != 1 {
		t.Fatalf("%d calls, want 1", n)
	}
}

func TestWriterSetsOnlyTheGitHubLabel(t *testing.T) {
	f := newFake(t)
	f.set("label", map[string]any{"id": id(1)})
	w := &Writer{Bin: f.bin, URL: testBoard, Timeout: 10 * time.Second}
	if err := w.LinkIssue(context.Background(), id(1), "acme/app", 12); err != nil {
		t.Fatal(err)
	}
	want := "board label " + id(1) + " github=acme/app#12 --if-unset github --json --url " + testBoard
	if got := f.argv(); len(got) != 1 || got[0] != want {
		t.Fatalf("argv %q, want %q", got, want)
	}
	for _, c := range []struct {
		id, repo string
		n        int
	}{{"--ensure", "acme/app", 1}, {id(1), "acme", 1}, {id(1), "acme/app x=y", 1}, {id(1), "-x/app", 1}, {id(1), "acme/app", 0}} {
		if err := w.LinkIssue(context.Background(), c.id, c.repo, c.n); err == nil {
			t.Errorf("%+v passed", c)
		}
	}
	if n := len(f.argv()); n != 1 {
		t.Fatalf("%d calls ran with bad arguments", n)
	}
	f.fail("label", `{"status":"error","error":{"code":"forbidden","message":"no"}}`)
	if err := w.LinkIssue(context.Background(), id(1), "acme/app", 12); err == nil {
		t.Fatal("a failed label call passed")
	}
}

func TestViewerMay(t *testing.T) {
	v := Viewer{Can: map[string][]string{"*": {"read"}, "web/app": {"label"}}}
	if !v.May("read", "ops") || !v.May("label", "web/app") || v.May("label", "ops") || (Viewer{}).May("read", "ops") {
		t.Fatalf("May: %+v", v)
	}
}
