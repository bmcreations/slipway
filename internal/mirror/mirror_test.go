package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/bmcreations/slipway/internal/board"
	"github.com/bmcreations/slipway/internal/builds"
)

// The fixtures are invented: no real board, channel, person or task text.
const testBoard = "https://board.example.test/team/b0ardid0000000000000001"

var testCfg = Config{Channel: "app", Repo: "acme/app", Kinds: builds.DefaultMirrorKinds, BoardURL: testBoard}

var channels = []string{"app", "app-x", "x/app", "ops", "web/admin"}

func id(n int) string { return fmt.Sprintf("msg_00000000-0000-0000-0000-%012d_1", n) }

func task(n int, channel, state, kind, text string, labels ...string) board.Thread {
	l := map[string]string{"board.task": state}
	if kind != "" {
		l["kind"] = kind
	}
	for i := 0; i+1 < len(labels); i += 2 {
		l[labels[i]] = labels[i+1]
	}
	return board.Thread{Message: board.Message{ID: id(n), Channel: channel, Text: text, Labels: l, Task: &board.Task{State: state}}}
}

func reply(text string) board.Message { return board.Message{ID: id(999), Text: text} }

func withReplies(t board.Thread, in *Input, replies ...board.Message) board.Thread {
	t.Replies = len(replies)
	if in.Threads == nil {
		in.Threads = map[string]board.FullThread{}
	}
	in.Threads[t.Message.ID] = board.FullThread{Message: t.Message, Replies: replies}
	return t
}

func byID(out []Outcome) map[string]Outcome {
	m := map[string]Outcome{}
	for _, o := range out {
		m[o.ID] = o
	}
	return m
}

func TestClassify(t *testing.T) {
	key := strings.Repeat("a", 20) + "234567"
	in := Input{Channels: channels}
	in.Open = []board.Thread{
		task(1, "app", board.Ready, "bug", "Crash when opening settings. It happens every time.\nTap the gear."),
		task(2, "app", board.Claimed, "feature", "Add a dark theme\nask @sam and @pat-2 first; mail sam@ not sent"),
		task(3, "app", board.Waiting, "bug", "Merge the fix after the launch"),
		task(4, "app", board.Ready, "bug", "Not for GitHub", "mirror", "no"),
		task(5, "app", board.Ready, "chore", "Rotate the keys"),
		task(6, "app-x", board.Ready, "bug", "OTHER-CHANNEL-TEXT one"),
		task(7, "x/app", board.Ready, "bug", "OTHER-CHANNEL-TEXT two"),
		task(8, "ops", board.Ready, "bug", "OTHER-CHANNEL-TEXT three"),
		task(9, "app", board.Ready, "bug", "Device on phone-1.tail0000.ts.net drops frames"),
		task(10, "app", board.Ready, "bug", "Reach it at 100.101.102.103 port 80"),
		task(11, "app", board.Ready, "bug", "The link https://mac.example.test/i/"+key+"/ fails"),
		task(12, "app", board.BlockedSt, "bug", "Follows "+id(3)),
		task(13, "app", board.Ready, "bug", "Same as the ops one"),
		task(14, "app", board.Ready, "bug", "Already copied", "github", "acme/app#99"),
		withReplies(task(15, "app", board.Ready, "feature", "Copied by hand"), &in, reply("looking"), reply("Mirrored to GitHub: https://github.com/acme/app/issues/100")),
		withReplies(task(16, "app", board.Ready, "bug", "Mentioned only"), &in, reply("see https://github.com/acme/app/issues/7")),
		task(17, "app", board.BlockedSt, "bug", "Mail pat@example.test the log"),
		task(18, "app", board.Ready, "bug", "Board is "+testBoard),
		task(19, "app", board.Ready, "", "No kind"),
		task(20, "app", board.Ready, "bug", "Check web/admin and admin too"),
		task(21, "app", board.Ready, "bug", "Bad label", "github", "acme/app"),
		task(22, "app", board.Ready, "bug", "Other repo label", "github", "other/app#5"),
		withReplies(task(23, "app", board.Ready, "bug", "Two links"), &in, reply("Mirrored to GitHub: https://github.com/acme/app/issues/1"), reply("Mirrored to GitHub: https://github.com/acme/app/issues/2")),
		withReplies(task(24, "app", board.Ready, "bug", "Disagree"), &in, reply("Mirrored to GitHub: https://github.com/acme/app/issues/1")),
		{Message: task(25, "app", board.Ready, "bug", "Replies not read").Message, Replies: 2},
		task(26, "app", board.Ready, "bug", "Tailnet v6 fd7a:115c:a1e0::1 here"),
	}
	in.Open[23].Message.Labels["github"] = "acme/app#2"
	in.Closed = []board.Thread{
		task(30, "app", board.Completed, "bug", "Done one", "github", "acme/app#120"),
		task(31, "app", board.Canceled, "feature", "Dropped one", "github", "acme/app#121"),
		task(32, "app", board.Completed, "bug", "Never copied"),
		withReplies(task(33, "app", board.Completed, "bug", "Mentioned, finished"), &in, reply("https://github.com/acme/app/issues/9")),
		task(34, "ops", board.Completed, "bug", "OTHER-CHANNEL-TEXT four", "github", "acme/app#130"),
		task(1, "app", board.Ready, "bug", "a repeat of an open task is read once"),
	}

	got := byID(Classify(testCfg, in))
	want := map[int]struct {
		action Action
		reason string
		issue  int
	}{
		1:  {Open, "", 0},
		2:  {Open, "", 0},
		3:  {Skipped, "waiting", 0},
		4:  {Skipped, "mirror=no", 0},
		5:  {Skipped, "kind chore is not mirrored", 0},
		9:  {Held, HoldTailnetName, 0},
		10: {Held, HoldTailnetAddress, 0},
		11: {Held, HoldSlipwayLink, 0},
		12: {Held, HoldMessageID, 0},
		13: {Held, "the name of another board channel (ops)", 0},
		14: {Linked, "by github label", 99},
		15: {Linked, "by Mirrored to GitHub: reply", 100},
		16: {Skipped, "references issue 7; check by hand", 0},
		17: {Held, HoldEmail, 0},
		18: {Held, HoldBoard, 0},
		19: {Skipped, "no kind label", 0},
		20: {Held, "the name of another board channel (web/admin)", 0},
		21: {Skipped, "its github label is not owner/name#N; check by hand", 0},
		22: {Skipped, "its github label names another repository; check by hand", 0},
		23: {Skipped, "Mirrored to GitHub: replies name more than one issue; check by hand", 0},
		24: {Skipped, "its github label and a Mirrored to GitHub: reply name different issues; check by hand", 0},
		25: {Skipped, "its replies were not read", 0},
		26: {Held, HoldTailnetAddress, 0},
		30: {Close, board.Completed, 120},
		31: {Close, board.Canceled, 121},
		32: {Skipped, "completed, never mirrored", 0},
		33: {Skipped, "completed, never mirrored", 0},
	}
	for n, w := range want {
		o, ok := got[id(n)]
		if !ok {
			t.Errorf("task %d: missing", n)
			continue
		}
		if o.Action != w.action || (w.reason != "" && o.Reason != w.reason) || o.Issue != w.issue {
			t.Errorf("task %d: %s %q issue %d, want %s %q issue %d", n, o.Action, o.Reason, o.Issue, w.action, w.reason, w.issue)
		}
		if o.Hash != Hash(o.textFor(in)) {
			t.Errorf("task %d: hash is not the text's", n)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d tasks, want %d", len(got), len(want))
	}
	for _, n := range []int{6, 7, 8, 34} {
		if _, ok := got[id(n)]; ok {
			t.Errorf("task %d from another channel was classified", n)
		}
	}
	for _, o := range got {
		if strings.Contains(o.Title+o.Body+o.Reason, "OTHER-CHANNEL-TEXT") {
			t.Errorf("another channel's text reached %s", o.ID)
		}
	}

	o := got[id(1)]
	if o.Title != "Crash when opening settings" || o.Label != "bug" || o.Kind != "bug" {
		t.Errorf("task 1: %+v", o)
	}
	if o.Body != "It happens every time.\n\nTap the gear.\n\n"+Footer {
		t.Errorf("task 1 body %q", o.Body)
	}
	o = got[id(2)]
	if o.Label != "enhancement" || !strings.Contains(o.Body, "ask sam and pat-2 first") || strings.Contains(o.Body, "@sam ") || !strings.Contains(o.Body, "sam@") {
		t.Errorf("task 2: label %q body %q", o.Label, o.Body)
	}
}

// textFor is the text Classify hashed for o.
func (o Outcome) textFor(in Input) string {
	for _, list := range [][]board.Thread{in.Open, in.Closed} {
		for _, t := range list {
			if t.Message.ID == o.ID {
				return t.Message.Text
			}
		}
	}
	return ""
}

func TestNoMirrorWithoutABoardBlock(t *testing.T) {
	for name, cfg := range map[string]builds.RepoConfig{
		"no board":  {},
		"no mirror": {Board: &builds.BoardConfig{Channel: "app"}},
	} {
		if _, ok := FromRepoConfig(cfg, testBoard); ok {
			t.Errorf("%s: a mirror config", name)
		}
	}
	c, ok := FromRepoConfig(builds.RepoConfig{Board: &builds.BoardConfig{Channel: "app", Mirror: &builds.MirrorConfig{To: "github", Repo: "acme/app", Kinds: map[string]string{"test": "testing"}}}}, testBoard)
	if !ok || c.Channel != "app" || c.Repo != "acme/app" || c.Kinds["test"] != "testing" || c.Kinds["bug"] != "" {
		t.Errorf("explicit kinds: %+v", c)
	}
}

func TestHoldsNameChannelsAsWords(t *testing.T) {
	for text, held := range map[string]bool{
		"the ops team":            true,
		"opsfoo and fooops":       false,
		"app-x is slow":           true,
		"the app is slow":         false,
		"x/app lags":              true,
		"web/admin and stuff":     true,
		"an admin page":           true,
		"see 100.63.255.255":      false,
		"see 100.128.0.1":         false,
		"see 100.64.0.1":          true,
		"/i/short/":               false,
		"msg_ alone":              false,
		"git@example.test:a/b":    true,
		"ping @sam":               false,
		"node phone.ts.network":   false,
		"b0ardid0000000000000001": true,
	} {
		if got := len(Holds(testCfg, channels, text)) > 0; got != held {
			t.Errorf("%q: held %v, want %v (%v)", text, got, held, Holds(testCfg, channels, text))
		}
	}
}

func TestIssueText(t *testing.T) {
	long := strings.Repeat("word ", 30) + "end"
	for _, c := range []struct{ text, title, body string }{
		{"Fix it", "Fix it", Footer},
		{"Fix it.", "Fix it", Footer},
		{"# Heading line\r\nmore", "Heading line", "more\n\n" + Footer},
		{"One. Two.\n\nThree", "One", "Two.\n\nThree\n\n" + Footer},
		{"v1.2 crashes", "v1.2 crashes", Footer},
		{"cc @sam: look", "cc sam: look", Footer},
		{long + "\nrest", strings.TrimSpace(strings.Repeat("word ", 19)) + "…", long + "\n\nrest\n\n" + Footer},
	} {
		title, body := IssueText(c.text)
		if title != c.title || body != c.body {
			t.Errorf("%q: title %q body %q, want %q %q", c.text, title, body, c.title, c.body)
		}
		if n := len([]rune(title)); n > MaxTitle {
			t.Errorf("%q: title is %d characters", c.text, n)
		}
	}
}

// fakeGitHub records each call.
type fakeGitHub struct {
	calls  []string
	state  map[int]string
	next   int
	failOn string
	// noURL makes a failing create print no URL.
	noURL bool
	texts []string
}

func (f *fakeGitHub) IssueState(_ context.Context, repo string, n int) (string, error) {
	f.calls = append(f.calls, fmt.Sprintf("view %s#%d", repo, n))
	if s, ok := f.state[n]; ok {
		return s, nil
	}
	return "OPEN", nil
}

func (f *fakeGitHub) CreateIssue(_ context.Context, repo, title, body, label string) (string, int, error) {
	f.calls = append(f.calls, fmt.Sprintf("create %s %q [%s]", repo, title, label))
	f.texts = append(f.texts, title, body)
	if f.failOn == "create" {
		if f.noURL {
			return "", 0, errors.New("gh issue create: HTTP 502")
		}
	}
	f.next++
	n := 200 + f.next
	url := fmt.Sprintf("https://github.com/%s/issues/%d", repo, n)
	if f.failOn == "create" {
		return url, n, errors.New("gh issue create: exit 1")
	}
	return url, n, nil
}

func (f *fakeGitHub) CloseIssue(_ context.Context, repo string, n int, reason, comment string) error {
	f.calls = append(f.calls, fmt.Sprintf("close %s#%d %s", repo, n, reason))
	return nil
}

type fakeLabeler struct {
	calls []string
	fail  bool
}

func (f *fakeLabeler) LinkIssue(_ context.Context, id, repo string, n int) error {
	f.calls = append(f.calls, fmt.Sprintf("label %s %s#%d", id, repo, n))
	if f.fail {
		return errors.New("vercel board label: 403")
	}
	return nil
}

func applyInput() Input {
	return Input{Channels: channels, Open: []board.Thread{
		task(1, "app", board.Ready, "bug", "First bug"),
		task(2, "app", board.Ready, "feature", "Second feature"),
		task(3, "app", board.Ready, "bug", "Third bug"),
	}, Closed: []board.Thread{
		task(30, "app", board.Completed, "bug", "Done", "github", "acme/app#120"),
		task(31, "app", board.Canceled, "bug", "Dropped", "github", "acme/app#121"),
	}}
}

func TestApplyActsOnlyOnThePlan(t *testing.T) {
	in := applyInput()
	plan := MakePlan(testCfg, Classify(testCfg, in))
	if len(plan.Entries) != 5 {
		t.Fatalf("plan: %+v", plan)
	}
	// Only the first open and the first close are approved.
	plan.Entries = []PlanEntry{plan.Entries[0], plan.Entries[3]}
	gh := &fakeGitHub{}
	lb := &fakeLabeler{}
	a := &Applier{Config: testCfg, GitHub: gh, Board: lb, CanLabel: true}
	res, err := a.Apply(context.Background(), plan, Classify(testCfg, in))
	if err != nil {
		t.Fatalf("apply: %v %+v", err, res)
	}
	wantGH := []string{"view acme/app#120", "close acme/app#120 completed", `create acme/app "First bug" [bug]`}
	if strings.Join(gh.calls, "|") != strings.Join(wantGH, "|") {
		t.Errorf("gh calls %q, want %q", gh.calls, wantGH)
	}
	if want := "label " + id(1) + " acme/app#201"; strings.Join(lb.calls, "|") != want {
		t.Errorf("label calls %q, want %q", lb.calls, want)
	}
	if res[0].Status != Done || res[0].Issue != 201 || res[1].Status != Done {
		t.Errorf("results %+v", res)
	}
}

func TestApplyRefusesWhatChanged(t *testing.T) {
	in := applyInput()
	plan := MakePlan(testCfg, Classify(testCfg, in))
	in.Open[0].Message.Text = "First bug, edited"
	in.Open[1].Message.Labels["mirror"] = "no"
	in.Open[2] = task(4, "app", board.Ready, "bug", "A new task")
	in.Closed[0].Message.Labels["github"] = "acme/app#125"
	in.Closed[1].Message.Task.State = board.Ready
	in.Closed[1].Message.Labels["board.task"] = board.Ready
	gh := &fakeGitHub{}
	lb := &fakeLabeler{}
	a := &Applier{Config: testCfg, GitHub: gh, Board: lb, CanLabel: true}
	res, err := a.Apply(context.Background(), plan, Classify(testCfg, in))
	if !errors.Is(err, ErrNotApplied) {
		t.Fatalf("err %v", err)
	}
	for i, r := range res {
		if r.Status != Refused {
			t.Errorf("entry %d: %+v, want refused", i, r)
		}
	}
	for i, frag := range []string{"text changed", "now skipped (mirror=no)", "no longer a task", "now linked to issue 125", "now linked (by github label)"} {
		if !strings.Contains(res[i].Reason, frag) {
			t.Errorf("entry %d reason %q, want %q", i, res[i].Reason, frag)
		}
	}
	if len(gh.calls) != 0 || len(lb.calls) != 0 {
		t.Errorf("calls %q %q, want none", gh.calls, lb.calls)
	}
}

func TestApplyStopsWhenTheLabelFails(t *testing.T) {
	in := applyInput()
	in.Closed = nil
	plan := MakePlan(testCfg, Classify(testCfg, in))
	gh := &fakeGitHub{}
	lb := &fakeLabeler{fail: true}
	a := &Applier{Config: testCfg, GitHub: gh, Board: lb, CanLabel: true}
	res, err := a.Apply(context.Background(), plan, Classify(testCfg, in))
	if !errors.Is(err, ErrNotApplied) {
		t.Fatalf("err %v", err)
	}
	if res[0].Status != Failed || res[0].URL != "https://github.com/acme/app/issues/201" || res[0].SetByHand != "github=acme/app#201" {
		t.Errorf("first: %+v", res[0])
	}
	for _, r := range res[1:] {
		if r.Status != Refused || !strings.Contains(r.Reason, "not tried") {
			t.Errorf("later: %+v", r)
		}
	}
	if len(gh.calls) != 1 {
		t.Errorf("gh calls %q, want one create", gh.calls)
	}
}

func TestApplyStopsWhenCreateFails(t *testing.T) {
	for _, noURL := range []bool{true, false} {
		in := applyInput()
		in.Closed = nil
		plan := MakePlan(testCfg, Classify(testCfg, in))
		gh := &fakeGitHub{failOn: "create", noURL: noURL}
		lb := &fakeLabeler{}
		a := &Applier{Config: testCfg, GitHub: gh, Board: lb, CanLabel: true}
		res, err := a.Apply(context.Background(), plan, Classify(testCfg, in))
		if !errors.Is(err, ErrNotApplied) || res[0].Status != Failed || len(gh.calls) != 1 {
			t.Fatalf("noURL %v: %v %+v %q", noURL, err, res, gh.calls)
		}
		// An issue gh printed is labelled even though gh failed.
		if wantLabels := map[bool]int{true: 0, false: 1}[noURL]; len(lb.calls) != wantLabels {
			t.Errorf("noURL %v: label calls %q", noURL, lb.calls)
		}
	}
}

func TestApplyNeedsLabelPermissionToOpen(t *testing.T) {
	in := applyInput()
	plan := MakePlan(testCfg, Classify(testCfg, in))
	gh := &fakeGitHub{state: map[int]string{121: "CLOSED"}}
	a := &Applier{Config: testCfg, GitHub: gh, Board: &fakeLabeler{}, CanLabel: false}
	res, err := a.Apply(context.Background(), plan, Classify(testCfg, in))
	if !errors.Is(err, ErrNotApplied) {
		t.Fatalf("err %v", err)
	}
	for _, c := range gh.calls {
		if strings.HasPrefix(c, "create") {
			t.Errorf("created without label permission: %q", gh.calls)
		}
	}
	if res[3].Status != Done || res[4].Status != AlreadyClosed {
		t.Errorf("closes: %+v %+v", res[3], res[4])
	}
	if res[0].Status != Refused || !strings.Contains(res[0].Reason, "label") {
		t.Errorf("open: %+v", res[0])
	}
}

func TestApplyRefusesAPlanForAnotherRepo(t *testing.T) {
	a := &Applier{Config: testCfg, GitHub: &fakeGitHub{}, Board: &fakeLabeler{}, CanLabel: true}
	for _, p := range []Plan{
		{Version: 1, Repo: "other/app", Channel: "app"},
		{Version: 1, Repo: "acme/app", Channel: "ops"},
	} {
		if _, err := a.Apply(context.Background(), p, nil); err == nil {
			t.Errorf("%+v: applied", p)
		}
	}
}

func TestCheckIssuesLinksAClosedIssue(t *testing.T) {
	in := applyInput()
	out := Classify(testCfg, in)
	gh := &fakeGitHub{state: map[int]string{120: "CLOSED"}}
	if err := CheckIssues(context.Background(), gh, "acme/app", out); err != nil {
		t.Fatal(err)
	}
	got := byID(out)
	if o := got[id(30)]; o.Action != Linked || o.Reason != "completed, issue already closed" {
		t.Errorf("closed issue: %+v", o)
	}
	if o := got[id(31)]; o.Action != Close {
		t.Errorf("open issue: %+v", o)
	}
	if len(gh.calls) != 2 {
		t.Errorf("calls %q, want a view per close", gh.calls)
	}
}

func TestReadPlan(t *testing.T) {
	h := strings.Repeat("ab", 32)
	good := `{"version":1,"repo":"acme/app","channel":"app","entries":[{"id":"` + id(1) + `","action":"open","hash":"` + h + `"},{"id":"` + id(2) + `","action":"close","hash":"` + h + `","issue":4}]}`
	if p, err := ReadPlan(strings.NewReader(good)); err != nil || len(p.Entries) != 2 {
		t.Fatalf("good: %v %+v", err, p)
	}
	for name, raw := range map[string]string{
		"unknown field":  strings.Replace(good, `"action":"open"`, `"action":"open","title":"x"`, 1),
		"bad version":    strings.Replace(good, `"version":1`, `"version":2`, 1),
		"bad repo":       strings.Replace(good, `acme/app`, `acme`, 1),
		"bad id":         strings.Replace(good, id(1), "msg_x", 1),
		"bad hash":       strings.Replace(good, h, "zz", 1),
		"open w/ issue":  strings.Replace(good, `"action":"open"`, `"action":"open","issue":3`, 1),
		"close no issue": strings.Replace(good, `,"issue":4`, ``, 1),
		"other action":   strings.Replace(good, `"action":"open"`, `"action":"held"`, 1),
		"twice":          strings.Replace(good, id(2), id(1), 1),
		"two values":     good + good,
	} {
		if _, err := ReadPlan(strings.NewReader(raw)); err == nil {
			t.Errorf("%s: read", name)
		}
	}
	if _, err := ReadPlan(bytes.NewReader(make([]byte, maxPlan+1))); err == nil {
		t.Error("oversized: read")
	}
}

func TestIssueURL(t *testing.T) {
	for out, n := range map[string]int{
		"https://github.com/acme/app/issues/12\n":              12,
		"Creating issue\nhttps://github.com/ACME/app/issues/3": 3,
		"https://github.com/acme/app-x/issues/12":              0,
		"https://github.com/other/app/issues/12":               0,
		"https://github.com/acme/app/pull/12":                  0,
		"":                                                     0,
	} {
		if _, got := IssueURL(out, "acme/app"); got != n {
			t.Errorf("%q: %d, want %d", out, got, n)
		}
	}
}
