package mirror

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bmcreations/slipway/internal/board"
	"github.com/bmcreations/slipway/internal/builds"
)

// GitHub is what the mirror asks of GitHub.
type GitHub interface {
	// IssueState is OPEN or CLOSED.
	IssueState(ctx context.Context, repo string, n int) (string, error)
	// CreateIssue opens an issue and returns its URL and number. An error
	// with a URL means the issue was opened anyway.
	CreateIssue(ctx context.Context, repo, title, body, label string) (url string, n int, err error)
	// CloseIssue closes an issue with a one-line comment.
	CloseIssue(ctx context.Context, repo string, n int, reason, comment string) error
}

// Labeler sets github=<repo>#<n> on a task. board.Writer is the real one.
type Labeler interface {
	LinkIssue(ctx context.Context, id, repo string, n int) error
}

// GH runs the gh CLI without a shell.
type GH struct {
	Bin string
	// Timeout bounds one call. Zero means a minute.
	Timeout time.Duration
}

func (g *GH) run(ctx context.Context, stdin string, args ...string) (string, error) {
	timeout := g.Timeout
	if timeout <= 0 {
		timeout = time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, g.Bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = strings.NewReader(stdin)
	// gh asks no questions with these set, and prints no colour.
	cmd.Env = append(cmd.Environ(), "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "NO_COLOR=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		msg := firstLine(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		err = fmt.Errorf("gh %s: %s", args[0]+" "+args[1], msg)
	}
	return stdout.String(), err
}

func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			if len(l) > 300 {
				l = l[:300] + "…"
			}
			return l
		}
	}
	return ""
}

// IssueState runs `gh issue view N --repo R --json state`.
func (g *GH) IssueState(ctx context.Context, repo string, n int) (string, error) {
	out, err := g.run(ctx, "", "issue", "view", strconv.Itoa(n), "--repo", repo, "--json", "state")
	if err != nil {
		return "", err
	}
	var v struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.State == "" {
		return "", fmt.Errorf("gh issue view %d: no state in its answer", n)
	}
	return v.State, nil
}

// CreateIssue runs `gh issue create --repo R --title=T --label=L
// --body-file -`, with the body on stdin. The URL is read from stdout
// whatever gh exits with: gh can print it and still fail.
func (g *GH) CreateIssue(ctx context.Context, repo, title, body, label string) (string, int, error) {
	out, err := g.run(ctx, body, "issue", "create", "--repo", repo, "--title="+title, "--label="+label, "--body-file", "-")
	url, n := IssueURL(out, repo)
	if err == nil && n == 0 {
		err = errors.New("gh issue create printed no issue URL for " + repo)
	}
	return url, n, err
}

// CloseIssue runs `gh issue close N --repo R --reason=X --comment=C`.
func (g *GH) CloseIssue(ctx context.Context, repo string, n int, reason, comment string) error {
	_, err := g.run(ctx, "", "issue", "close", strconv.Itoa(n), "--repo", repo, "--reason="+reason, "--comment="+comment)
	return err
}

// IssueURL is the first https://github.com/<repo>/issues/N in out, and N,
// or "", 0. An issue in another repository doesn't count.
func IssueURL(out, repo string) (string, int) {
	re := regexp.MustCompile(`(?i)https://github\.com/` + regexp.QuoteMeta(repo) + `/issues/([1-9][0-9]{0,9})\b`)
	m := re.FindStringSubmatch(out)
	if m == nil {
		return "", 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return "", 0
	}
	return m[0], n
}

// CheckIssues asks GitHub whether each close's issue is still open, and
// makes the ones already closed linked.
func CheckIssues(ctx context.Context, gh GitHub, repo string, out []Outcome) error {
	for i, o := range out {
		if o.Action != Close {
			continue
		}
		state, err := gh.IssueState(ctx, repo, o.Issue)
		if err != nil {
			return err
		}
		if !strings.EqualFold(state, "OPEN") {
			out[i].Action, out[i].Reason = Linked, o.State+", issue already closed"
		}
	}
	return nil
}

// PlanVersion is the plan file's version.
const PlanVersion = 1

// Plan is what `slipway board mirror -plan` writes and `-apply` reads: an
// action per task, with the hash of the text the owner read. It carries
// no text: an open's title, body and label come from the board when the
// plan is applied.
type Plan struct {
	Version int         `json:"version"`
	Repo    string      `json:"repo"`
	Channel string      `json:"channel"`
	Entries []PlanEntry `json:"entries"`
}

// PlanEntry is one task to open or close.
type PlanEntry struct {
	ID     string `json:"id"`
	Action Action `json:"action"`
	Hash   string `json:"hash"`
	Issue  int    `json:"issue,omitempty"`
}

// MakePlan is the opens and closes in out.
func MakePlan(cfg Config, out []Outcome) Plan {
	p := Plan{Version: PlanVersion, Repo: cfg.Repo, Channel: cfg.Channel, Entries: []PlanEntry{}}
	for _, o := range out {
		switch o.Action {
		case Open:
			p.Entries = append(p.Entries, PlanEntry{ID: o.ID, Action: Open, Hash: o.Hash})
		case Close:
			p.Entries = append(p.Entries, PlanEntry{ID: o.ID, Action: Close, Hash: o.Hash, Issue: o.Issue})
		}
	}
	return p
}

var hashShape = regexp.MustCompile(`^[0-9a-f]{64}$`)

// maxPlan bounds a plan file.
const maxPlan = 1 << 20

// ReadPlan reads a plan file and refuses one that isn't exactly what
// MakePlan writes.
func ReadPlan(r io.Reader) (Plan, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxPlan+1))
	if err != nil {
		return Plan{}, err
	}
	if len(raw) > maxPlan {
		return Plan{}, errors.New("plan: larger than 1 MiB")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p Plan
	if err := dec.Decode(&p); err != nil {
		return Plan{}, fmt.Errorf("plan: %w", err)
	}
	if dec.More() {
		return Plan{}, errors.New("plan: more than one JSON value")
	}
	if p.Version != PlanVersion {
		return Plan{}, fmt.Errorf("plan: version %d; want %d", p.Version, PlanVersion)
	}
	if !builds.ValidGitHubRepo(p.Repo) || !board.ValidChannel(p.Channel) {
		return Plan{}, errors.New("plan: its repo or channel is not one slipway writes")
	}
	seen := map[string]bool{}
	for i, e := range p.Entries {
		if !board.ValidID(e.ID) {
			return Plan{}, fmt.Errorf("plan: entry %d: not a message ID", i)
		}
		if seen[e.ID] {
			return Plan{}, fmt.Errorf("plan: entry %d: task %s is in the plan twice", i, e.ID)
		}
		seen[e.ID] = true
		if !hashShape.MatchString(e.Hash) {
			return Plan{}, fmt.Errorf("plan: entry %d: hash is not sha256 hex", i)
		}
		switch {
		case e.Action == Open && e.Issue == 0:
		case e.Action == Close && e.Issue > 0:
		default:
			return Plan{}, fmt.Errorf("plan: entry %d: want open with no issue, or close with one", i)
		}
	}
	return p, nil
}

// Result is what Apply did with one plan entry.
type Result struct {
	ID     string `json:"id"`
	Action Action `json:"action"`
	// Status is done, refused, already closed or failed.
	Status string `json:"status"`
	Issue  int    `json:"issue,omitempty"`
	URL    string `json:"url,omitempty"`
	Reason string `json:"reason,omitempty"`
	// SetByHand is the label to set on the task by hand: its issue was
	// opened and the label write failed.
	SetByHand string `json:"setByHand,omitempty"`
}

// Result statuses.
const (
	Done          = "done"
	Refused       = "refused"
	AlreadyClosed = "already closed"
	Failed        = "failed"
)

// ErrNotApplied says at least one entry was refused or failed.
var ErrNotApplied = errors.New("not every plan entry was applied")

// Applier acts on a plan.
type Applier struct {
	Config Config
	GitHub GitHub
	Board  Labeler
	// CanLabel says the board lets the viewer label tasks in the channel.
	// Apply opens no issue without it.
	CanLabel bool
}

// Apply acts on the plan's entries whose task, as fresh (Classify on a
// read made now) has it, is still the same: the same text hash, the same
// action and, for a close, the same issue. Every other entry is refused,
// and nothing outside the plan is touched. Closes run first. Opens run one
// at a time and stop at the first failure after gh is asked to create an
// issue, since what happened to it is then unknown or needs fixing by hand.
func (a *Applier) Apply(ctx context.Context, p Plan, fresh []Outcome) ([]Result, error) {
	cfg := a.Config
	if !strings.EqualFold(p.Repo, cfg.Repo) || p.Channel != cfg.Channel {
		return nil, fmt.Errorf("the plan is for %s from channel %s; .slipway.json says %s from %s", p.Repo, p.Channel, cfg.Repo, cfg.Channel)
	}
	now := map[string]Outcome{}
	for _, o := range fresh {
		now[o.ID] = o
	}
	results := make([]Result, len(p.Entries))
	var opens, closes []int
	for i, e := range p.Entries {
		r := Result{ID: e.ID, Action: e.Action, Issue: e.Issue}
		o, ok := now[e.ID]
		switch {
		case !ok:
			r.Status, r.Reason = Refused, "no longer a task in channel "+cfg.Channel
		case o.Hash != e.Hash:
			r.Status, r.Reason = Refused, "its text changed since the plan; make a new plan"
		case o.Action != e.Action:
			r.Status, r.Reason = Refused, "now "+string(o.Action)+describe(o)+"; make a new plan"
		case e.Action == Close && o.Issue != e.Issue:
			r.Status, r.Reason = Refused, fmt.Sprintf("now linked to issue %d; make a new plan", o.Issue)
		case e.Action == Open:
			opens = append(opens, i)
		default:
			closes = append(closes, i)
		}
		results[i] = r
	}

	failed := false
	for _, i := range closes {
		r := &results[i]
		o := now[r.ID]
		state, err := a.GitHub.IssueState(ctx, cfg.Repo, r.Issue)
		if err != nil {
			r.Status, r.Reason, failed = Failed, err.Error(), true
			continue
		}
		if !strings.EqualFold(state, "OPEN") {
			r.Status = AlreadyClosed
			continue
		}
		reason, comment := "completed", "The board task this was copied from is completed."
		if o.State == board.Canceled {
			reason, comment = "not planned", "The board task this was copied from was canceled."
		}
		if err := a.GitHub.CloseIssue(ctx, cfg.Repo, r.Issue, reason, comment); err != nil {
			r.Status, r.Reason, failed = Failed, err.Error(), true
			continue
		}
		r.Status = Done
	}

	if len(opens) > 0 && !a.CanLabel {
		for _, i := range opens {
			results[i].Status = Refused
			results[i].Reason = "the board doesn't let this viewer label tasks in " + cfg.Channel + ", so the issue couldn't be linked; nothing was opened"
		}
		return results, ErrNotApplied
	}
	for k, i := range opens {
		r := &results[i]
		o := now[r.ID]
		url, n, err := a.GitHub.CreateIssue(ctx, cfg.Repo, o.Title, o.Body, o.Label)
		if n > 0 {
			r.URL, r.Issue = url, n
			if lerr := a.Board.LinkIssue(ctx, r.ID, cfg.Repo, n); lerr != nil {
				r.Status = Failed
				r.SetByHand = fmt.Sprintf("%s=%s#%d", board.GitHubLabel, cfg.Repo, n)
				r.Reason = fmt.Sprintf("opened %s but couldn't label the task (%v); set %s on it by hand before the next run", url, lerr, r.SetByHand)
				stopOpens(results, opens[k+1:])
				return results, ErrNotApplied
			}
		}
		if err != nil {
			r.Status = Failed
			if n > 0 {
				r.Reason = fmt.Sprintf("opened and labelled %s, but gh said: %v", url, err)
			} else {
				r.Reason = err.Error() + "; check GitHub for the issue before the next run"
			}
			stopOpens(results, opens[k+1:])
			return results, ErrNotApplied
		}
		r.Status = Done
	}
	for _, r := range results {
		if r.Status == Refused || r.Status == Failed {
			failed = true
		}
	}
	if failed {
		return results, ErrNotApplied
	}
	return results, nil
}

func stopOpens(results []Result, rest []int) {
	for _, i := range rest {
		results[i].Status, results[i].Reason = Refused, "not tried: an earlier open failed"
	}
}

func describe(o Outcome) string {
	if o.Reason == "" {
		return ""
	}
	return " (" + o.Reason + ")"
}
