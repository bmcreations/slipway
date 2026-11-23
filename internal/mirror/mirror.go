// Package mirror copies a repository's board channel to GitHub issues, one
// way, for `slipway board mirror`. Classify decides what happens to each
// task and does no I/O. Gather reads what it needs through the read-only
// board client. Apply acts on a plan the owner has read, and only on the
// entries whose task is still the one the plan saw.
package mirror

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bmcreations/slipway/internal/board"
	"github.com/bmcreations/slipway/internal/builds"
)

// Config is what the mirror needs: the board block of .slipway.json and
// the board's URL, which the file never holds.
type Config struct {
	// Channel is the repository's channel. Only a task posted to exactly
	// this channel is copied.
	Channel string
	// Repo is the GitHub repository, owner/name.
	Repo string
	// Kinds maps a task's kind label to the GitHub label its issue gets. A
	// kind not listed is not copied.
	Kinds map[string]string
	// BoardURL is the board. Task text that names it is held.
	BoardURL string
}

// FromRepoConfig is the mirror's Config for cfg, or false when cfg has no
// board mirror block.
func FromRepoConfig(cfg builds.RepoConfig, boardURL string) (Config, bool) {
	if cfg.Board == nil || cfg.Board.Mirror == nil {
		return Config{}, false
	}
	return Config{
		Channel:  cfg.Board.Channel,
		Repo:     cfg.Board.Mirror.Repo,
		Kinds:    cfg.Board.Mirror.KindLabels(),
		BoardURL: boardURL,
	}, true
}

// Action is what the mirror does with a task.
type Action string

const (
	// Open copies the task to a new issue and labels the task with it.
	Open Action = "open"
	// Close closes the issue of a task that completed or was canceled.
	Close Action = "close"
	// Linked is a task already copied, with nothing to do.
	Linked Action = "linked"
	// Skipped is a task that is not copied: Reason says why.
	Skipped Action = "skipped"
	// Held is a task whose text has something that must not go public:
	// Reason names each rule that held it.
	Held Action = "held"
)

// Outcome is one task and what the mirror does with it.
type Outcome struct {
	ID     string `json:"id"`
	Action Action `json:"action"`
	State  string `json:"state"`
	Kind   string `json:"kind,omitempty"`
	// Issue is the issue a close or linked task is linked to.
	Issue int `json:"issue,omitempty"`
	// Reason is why a task is skipped, the rules that held it, how a task
	// is linked, or the state a close follows.
	Reason string `json:"reason,omitempty"`
	// Title, Body and Label are the issue an open creates.
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
	Label string `json:"label,omitempty"`
	// Hash is the sha256 of the task's text, in hex: a plan entry acts only
	// while it still matches.
	Hash string `json:"hash"`
}

// Input is what Classify reads.
type Input struct {
	// Channels is every channel on the board, the configured one included.
	Channels []string
	// Open is every open task on the board, oldest first.
	Open []board.Thread
	// OpenTruncated says Open stopped at the client's page cap.
	OpenTruncated bool
	// Closed is the channel's latest completed and canceled tasks.
	Closed []board.Thread
	// Threads holds whole threads by root ID, for each task NeedsThread
	// names.
	Threads map[string]board.FullThread
}

// LinkPrefix starts a reply that says, by hand, which issue a task was
// copied to.
const LinkPrefix = "Mirrored to GitHub:"

// Footer ends every issue's body.
const Footer = "Copied from the team board."

// MaxTitle bounds an issue's title, in characters.
const MaxTitle = 100

// ClosedLimit is how many of the channel's latest finished tasks a run
// reads to find issues to close.
const ClosedLimit = 100

// NeedsThread reports whether Classify needs t's whole thread: a task in
// the channel with replies and no github label, where a reply may say it
// was copied by hand.
func NeedsThread(cfg Config, t board.Thread) bool {
	m := t.Message
	return m.Channel == cfg.Channel && m.Task != nil && t.Replies > 0 &&
		m.Labels[board.GitHubLabel] == "" && m.Labels["mirror"] != "no" && board.ValidID(m.ID)
}

// Gather reads what Classify needs through the read-only client: every
// channel's name, every open task, the channel's finished tasks and the
// threads NeedsThread names.
func Gather(ctx context.Context, c *board.Client, cfg Config) (Input, error) {
	names, complete, err := c.ChannelNames(ctx)
	if err != nil {
		return Input{}, err
	}
	if !complete {
		return Input{}, errors.New("the board lists more channels than slipway reads, so a task can't be checked for every other channel's name")
	}
	open, truncated, err := c.OpenTasks(ctx)
	if err != nil {
		return Input{}, err
	}
	closed, err := c.ClosedTasks(ctx, cfg.Channel, ClosedLimit)
	if err != nil {
		return Input{}, err
	}
	in := Input{Channels: names, Open: open, OpenTruncated: truncated, Closed: closed, Threads: map[string]board.FullThread{}}
	for _, list := range [][]board.Thread{open, closed} {
		for _, t := range list {
			if !NeedsThread(cfg, t) {
				continue
			}
			if _, ok := in.Threads[t.Message.ID]; ok {
				continue
			}
			ft, err := c.Thread(ctx, t.Message.ID)
			if err != nil {
				return Input{}, err
			}
			in.Threads[t.Message.ID] = ft
		}
	}
	return in, nil
}

// Classify decides what happens to each task posted to exactly
// cfg.Channel: open tasks first, oldest first, then finished ones. A task
// in any other channel is left out, and nothing from it is read.
func Classify(cfg Config, in Input) []Outcome {
	seen := map[string]bool{}
	out := []Outcome{}
	for _, list := range [][]board.Thread{in.Open, in.Closed} {
		for _, t := range list {
			m := t.Message
			if m.Channel != cfg.Channel || m.Task == nil || seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			out = append(out, classify(cfg, in, t))
		}
	}
	return out
}

// classify is one task. The order matters: mirror=no, then a link, then
// the state, then a reference to an issue, the kind and the holds.
func classify(cfg Config, in Input, t board.Thread) Outcome {
	m := t.Message
	state := m.State()
	o := Outcome{ID: m.ID, State: state, Kind: cleanKind(m.Kind()), Hash: Hash(m.Text)}
	skip := func(reason string) Outcome {
		o.Action, o.Reason = Skipped, reason
		return o
	}
	if !board.ValidID(m.ID) {
		return skip("its ID is not one slipway passes on")
	}
	if m.Deleted {
		return skip("deleted")
	}
	if m.Labels["mirror"] == "no" {
		return skip("mirror=no")
	}
	full, haveThread := in.Threads[m.ID]
	var replies []board.Message
	if haveThread {
		replies = full.Replies
		// A reply not read may be the one that says it was copied.
		if len(replies) < t.Replies {
			return skip("not every reply was read; check by hand")
		}
	}
	l := findLink(cfg.Repo, m.Labels[board.GitHubLabel], replies)
	if l.problem != "" {
		return skip(l.problem)
	}
	finished := state == board.Completed || state == board.Canceled
	if l.issue > 0 {
		o.Issue = l.issue
		if finished {
			o.Action, o.Reason = Close, state
			return o
		}
		o.Action, o.Reason = Linked, "by "+l.via
		return o
	}
	switch state {
	case board.Ready, board.Claimed, board.BlockedSt:
	case board.Waiting:
		return skip("waiting")
	case board.Completed, board.Canceled:
		return skip(state + ", never mirrored")
	default:
		return skip("state " + cleanKind(state))
	}
	if t.Replies > 0 && !haveThread {
		return skip("its replies were not read")
	}
	if r := reference(cfg.Repo, m.Text, replies); r != "" {
		return skip(r)
	}
	if o.Kind == "" {
		return skip("no kind label")
	}
	label, ok := cfg.Kinds[o.Kind]
	if !ok {
		return skip("kind " + o.Kind + " is not mirrored")
	}
	if rules := Holds(cfg, in.Channels, m.Text); len(rules) > 0 {
		o.Action, o.Reason = Held, strings.Join(rules, "; ")
		return o
	}
	title, body := IssueText(m.Text)
	if title == "" {
		return skip("no text")
	}
	o.Action, o.Title, o.Body, o.Label = Open, title, body, label
	return o
}

var kindShape = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// cleanKind is a kind or state as the output may quote it, or "?" for one
// that isn't shaped like a label.
func cleanKind(k string) string {
	if k == "" || kindShape.MatchString(k) {
		return k
	}
	return "?"
}

// Hash is the sha256 of a task's text, in hex.
func Hash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

var (
	// issueURL is a link to a GitHub issue.
	issueURL = regexp.MustCompile(`(?i)github\.com/([A-Za-z0-9][A-Za-z0-9-]*)/([A-Za-z0-9._-]+)/issues/([0-9]{1,10})\b`)
	// githubRef is a github label's value: owner/name#N.
	githubRef = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9._-]+)#([1-9][0-9]{0,9})$`)
)

type issueRef struct {
	repo  string
	issue int
}

func issueRefs(text string) []issueRef {
	var refs []issueRef
	for _, m := range issueURL.FindAllStringSubmatch(text, -1) {
		n, err := strconv.Atoi(m[3])
		if err != nil || n < 1 {
			continue
		}
		refs = append(refs, issueRef{repo: m[1] + "/" + m[2], issue: n})
	}
	return refs
}

func isLinkReply(text string) bool {
	t := strings.TrimSpace(text)
	return len(t) >= len(LinkPrefix) && strings.EqualFold(t[:len(LinkPrefix)], LinkPrefix)
}

type link struct {
	issue   int
	via     string
	problem string
}

// findLink is the issue a task is linked to: its github label, or a reply
// starting LinkPrefix. Anything that doesn't name one issue in repo is a
// problem to check by hand, never a reason to open another.
func findLink(repo, label string, replies []board.Message) link {
	var fromLabel, fromReply int
	if label != "" {
		m := githubRef.FindStringSubmatch(label)
		if m == nil {
			return link{problem: "its github label is not owner/name#N; check by hand"}
		}
		if !strings.EqualFold(m[1], repo) {
			return link{problem: "its github label names another repository; check by hand"}
		}
		fromLabel, _ = strconv.Atoi(m[2])
	}
	for _, r := range replies {
		if r.Deleted || !isLinkReply(r.Text) {
			continue
		}
		refs := issueRefs(r.Text)
		if len(refs) == 0 {
			return link{problem: "a " + LinkPrefix + " reply holds no issue link; check by hand"}
		}
		for _, ref := range refs {
			if !strings.EqualFold(ref.repo, repo) {
				return link{problem: "a " + LinkPrefix + " reply links another repository's issue; check by hand"}
			}
			if fromReply != 0 && fromReply != ref.issue {
				return link{problem: LinkPrefix + " replies name more than one issue; check by hand"}
			}
			fromReply = ref.issue
		}
	}
	switch {
	case fromLabel != 0 && fromReply != 0 && fromLabel != fromReply:
		return link{problem: "its github label and a " + LinkPrefix + " reply name different issues; check by hand"}
	case fromLabel != 0:
		return link{issue: fromLabel, via: "github label"}
	case fromReply != 0:
		return link{issue: fromReply, via: LinkPrefix + " reply"}
	}
	return link{}
}

// reference is why a task whose text or replies link a GitHub issue,
// without saying it was copied there, is skipped: it may already have one.
func reference(repo, text string, replies []board.Message) string {
	texts := []string{text}
	for _, r := range replies {
		if !r.Deleted && !isLinkReply(r.Text) {
			texts = append(texts, r.Text)
		}
	}
	for _, t := range texts {
		for _, ref := range issueRefs(t) {
			if strings.EqualFold(ref.repo, repo) {
				return fmt.Sprintf("references issue %d; check by hand", ref.issue)
			}
			return "references an issue in another repository; check by hand"
		}
	}
	return ""
}

// The hold rules. Each names what it found without quoting the text.
const (
	HoldTailnetName    = "a tailnet name (*.ts.net)"
	HoldTailnetAddress = "a tailnet address (100.64.0.0/10)"
	HoldSlipwayLink    = "a slipway install or board link (/i/<key> or /b/<key>)"
	HoldMessageID      = "a board message ID (msg_)"
	HoldEmail          = "an email address"
	HoldBoard          = "a link to the board, or its ID"
	holdChannel        = "the name of another board channel"
)

var (
	tsNet    = regexp.MustCompile(`(?i)[a-z0-9-]\.ts\.net\b`)
	ipv4     = regexp.MustCompile(`\b[0-9]{1,3}(?:\.[0-9]{1,3}){3}\b`)
	tailnet4 = netip.MustParsePrefix("100.64.0.0/10")
	// tailnet6 is Tailscale's IPv6 range, fd7a:115c:a1e0::/48.
	tailnet6    = regexp.MustCompile(`(?i)\bfd7a:115c:a1e0:`)
	slipwayLink = regexp.MustCompile(`(?i)/[ib]/` + builds.KeyExpr + `(?:[^a-z2-7]|$)`)
	messageID   = regexp.MustCompile(`msg_[0-9A-Za-z]`)
	email       = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`)
)

// Holds lists the rules text breaks: each is something that must not
// reach a public issue. channels is every channel on the board; any but
// cfg.Channel that text names holds it.
func Holds(cfg Config, channels []string, text string) []string {
	var rules []string
	if tsNet.MatchString(text) {
		rules = append(rules, HoldTailnetName)
	}
	if tailnetAddress(text) {
		rules = append(rules, HoldTailnetAddress)
	}
	if slipwayLink.MatchString(text) {
		rules = append(rules, HoldSlipwayLink)
	}
	if messageID.MatchString(text) {
		rules = append(rules, HoldMessageID)
	}
	if email.MatchString(text) {
		rules = append(rules, HoldEmail)
	}
	lower := strings.ToLower(text)
	for _, needle := range boardNeedles(cfg.BoardURL) {
		if strings.Contains(lower, needle) {
			rules = append(rules, HoldBoard)
			break
		}
	}
	for _, ch := range channels {
		if names(lower, ch, cfg.Channel) {
			rules = append(rules, holdChannel+" ("+ch+")")
		}
	}
	return rules
}

func tailnetAddress(text string) bool {
	if tailnet6.MatchString(text) {
		return true
	}
	for _, s := range ipv4.FindAllString(text, -1) {
		if a, err := netip.ParseAddr(s); err == nil && tailnet4.Contains(a) {
			return true
		}
	}
	return false
}

// boardNeedles are the board URL's parts that would identify it: host and
// path, each long path segment and each long query value, lowercased.
func boardNeedles(raw string) []string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	var out []string
	if p := strings.Trim(u.EscapedPath(), "/"); p != "" {
		out = append(out, strings.ToLower(u.Hostname()+"/"+p))
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if len(seg) >= 16 {
			out = append(out, strings.ToLower(seg))
		}
	}
	for _, vs := range u.Query() {
		for _, v := range vs {
			if len(v) >= 8 {
				out = append(out, strings.ToLower(v))
			}
		}
	}
	return out
}

// names reports whether lower (lowercased text) names channel ch, which is
// not own: its whole path, or its last segment, as a word.
func names(lower, ch, own string) bool {
	ch, own = strings.ToLower(ch), strings.ToLower(own)
	if ch == "" || ch == own {
		return false
	}
	needles := []string{ch}
	if i := strings.LastIndex(ch, "/"); i >= 0 && i < len(ch)-1 {
		last := ch[i+1:]
		ownLast := own[strings.LastIndex(own, "/")+1:]
		if last != own && last != ownLast {
			needles = append(needles, last)
		}
	}
	for _, n := range needles {
		if containsWord(lower, n) {
			return true
		}
	}
	return false
}

// containsWord reports whether word appears in s with no letter or digit
// either side.
func containsWord(s, word string) bool {
	for i := 0; ; {
		j := strings.Index(s[i:], word)
		if j < 0 {
			return false
		}
		at := i + j
		end := at + len(word)
		if (at == 0 || !wordByte(s[at-1])) && (end == len(s) || !wordByte(s[end])) {
			return true
		}
		i = at + 1
	}
}

func wordByte(b byte) bool { return b >= 'a' && b <= 'z' || b >= '0' && b <= '9' }

// mention is an @handle GitHub would notify: at the start or after a
// character that can't end an email's local part or a URL path.
var mention = regexp.MustCompile(`(^|[^A-Za-z0-9_.+/:@-])@([A-Za-z0-9])`)

// Unmention drops the @ from each @handle in text, so the issue notifies
// no one on GitHub who happens to hold that name.
func Unmention(text string) string { return mention.ReplaceAllString(text, "${1}${2}") }

// IssueText is a task's text as an issue: the title is its first line, or
// that line's first sentence, at most MaxTitle characters; the body is the
// rest and then Footer. Nothing else about the task is copied.
func IssueText(text string) (title, body string) {
	text = Unmention(strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n")))
	first, rest, _ := strings.Cut(text, "\n")
	first = strings.TrimSpace(first)
	if h := strings.TrimLeft(first, "#"); len(h) < len(first) && strings.HasPrefix(h, " ") {
		first = strings.TrimSpace(h)
	}
	title = first
	if i := sentenceEnd(first); i > 0 {
		title = first[:i]
		rest = joinParas(strings.TrimSpace(first[i:]), rest)
	}
	title = strings.TrimSuffix(strings.TrimSpace(title), ".")
	if utf8.RuneCountInString(title) > MaxTitle {
		title = shorten(title, MaxTitle)
		// The cut title loses words: the body starts with all of them.
		rest = joinParas(first, strings.TrimSpace(text[len(strings.SplitN(text, "\n", 2)[0]):]))
	}
	body = strings.TrimSpace(rest)
	if body != "" {
		body += "\n\n"
	}
	return title, body + Footer
}

func joinParas(a, b string) string {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "\n\n" + b
}

// sentenceEnd is the index just past the first sentence of s that has
// more after it, or 0.
func sentenceEnd(s string) int {
	for i := 1; i < len(s)-1; i++ {
		if (s[i] == '.' || s[i] == '?' || s[i] == '!') && s[i+1] == ' ' {
			return i + 1
		}
	}
	return 0
}

// shorten cuts s to at most n characters, at a space where there is one,
// and ends it with an ellipsis.
func shorten(s string, n int) string {
	r := []rune(s)
	cut := string(r[:n-1])
	if i := strings.LastIndex(cut, " "); i > n/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,;:") + "…"
}
