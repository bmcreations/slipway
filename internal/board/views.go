package board

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Filter is the view a page's query string asks for. Every field narrows
// every section.
type Filter struct {
	Channel string // a channel, or a prefix ending in /
	State   string // "", open, or one task state
	Kind    string
	Q       string // substring of the text, any case
	Group   string // state, channel or kind
}

// States is what Filter.State takes, in the order a select lists them.
var States = []string{"", "open", Waiting, Ready, Claimed, BlockedSt, Completed, Failed}

// Groups is what Filter.Group takes.
var Groups = []string{"state", "channel", "kind"}

var kindPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ParseFilter reads a filter from a query string. A value it does not
// take is dropped, not refused, so a stale bookmark still opens.
func ParseFilter(q url.Values) Filter {
	f := Filter{Group: "state"}
	if c := q.Get("channel"); ValidChannel(c) {
		f.Channel = c
	}
	for _, s := range States {
		if q.Get("state") == s {
			f.State = s
		}
	}
	if k := q.Get("kind"); kindPattern.MatchString(k) {
		f.Kind = k
	}
	if s := strings.TrimSpace(q.Get("q")); len(s) <= 200 {
		f.Q = s
	}
	for _, g := range Groups {
		if q.Get("group") == g {
			f.Group = g
		}
	}
	return f
}

func (f Filter) match(m Message) bool {
	if f.Channel != "" && m.Channel != f.Channel && !(strings.HasSuffix(f.Channel, "/") && strings.HasPrefix(m.Channel, f.Channel)) {
		return false
	}
	switch s := m.State(); f.State {
	case "":
	case "open":
		if !open(s) {
			return false
		}
	default:
		if s != f.State {
			return false
		}
	}
	if f.Kind != "" && m.Kind() != f.Kind {
		return false
	}
	if f.Q != "" && !strings.Contains(strings.ToLower(m.Text), strings.ToLower(f.Q)) {
		return false
	}
	return true
}

func open(state string) bool {
	switch state {
	case Waiting, Ready, Claimed, BlockedSt:
		return true
	}
	return false
}

// Chip is one label on a card.
type Chip struct{ Key, Value string }

// Ref is a task a card waits on.
type Ref struct {
	ID, Text, State string
	// Known is false when the task is not in the snapshot.
	Known bool
}

// Card is one thread as the page shows it.
type Card struct {
	ID      string
	Channel string
	Text    string
	// Cut says Text was shortened; the thread page has all of it.
	Cut        bool
	Kind       string
	Labels     []Chip
	Author     string
	AuthorKind string
	Age        string
	Created    time.Time
	Replies    int
	State      string
	WaitsOn    []Ref
	Blocked    string
	ClaimedBy  string
	ClaimUntil string
	For        string
	Result     string
	Reason     string
	// Why is why a Needs you card is there.
	Why []string
	// Date and Due are a milestone's date and how far off it is.
	Date string
	Due  string
	// Late is a milestone past its date.
	Late bool
}

// Group is one heading of the task list.
type Group struct {
	Name  string
	Cards []Card
}

// View is everything the board page shows.
type View struct {
	Filter     Filter
	Channels   []string
	Kinds      []string
	HasData    bool
	FetchedAt  string
	Fetched    string // how long ago
	Stale      bool
	StaleFor   string
	Error      string
	Truncated  bool
	ViewerName string

	NeedsYou   []Card
	Milestones []Card
	Groups     []Group
	Shown      int
}

// cardText is how much of a message a card shows.
const cardText = 1200

// Build makes the page's view of st under f, as of now.
func Build(st Status, f Filter, now time.Time) View {
	v := View{Filter: f, Error: st.Error}
	if st.StaleSince != nil {
		v.Stale = true
		v.StaleFor = Ago(*st.StaleSince, now)
	}
	s := st.Snapshot
	if s == nil {
		return v
	}
	v.HasData = true
	v.Channels = s.Channels
	v.Truncated = s.Truncated
	v.FetchedAt = s.FetchedAt.Local().Format("Jan 2 15:04:05")
	v.Fetched = Ago(s.FetchedAt, now)
	v.ViewerName = s.Viewer.Name
	if v.ViewerName == "" {
		v.ViewerName = s.Viewer.Handle
	}

	known := map[string]Message{}
	names := map[string]string{}
	var all []Message
	add := func(m Message) {
		if m.ID == "" {
			return
		}
		if _, ok := known[m.ID]; !ok {
			all = append(all, m)
		}
		known[m.ID] = m
		if m.By != nil && m.By.Actor != "" && m.Author.Name != "" {
			names[m.By.Actor] = m.Author.Name
		}
	}
	for _, t := range s.Recent {
		add(t.Message)
		if t.Last != nil && t.Last.By != nil && t.Last.Author.Name != "" {
			names[t.Last.By.Actor] = t.Last.Author.Name
		}
	}
	// Tasks and Finished come after Recent so their copy of a root wins: a
	// task list is the source for a task's state.
	for _, t := range s.Finished {
		add(t.Message)
	}
	for _, t := range s.Tasks {
		add(t.Message)
	}
	replies := map[string]int{}
	for _, list := range [][]Thread{s.Recent, s.Finished, s.Tasks} {
		for _, t := range list {
			replies[t.Message.ID] = t.Replies
		}
	}
	kinds := map[string]bool{}
	for _, m := range all {
		if k := m.Kind(); k != "" {
			kinds[k] = true
		}
	}
	for k := range kinds {
		v.Kinds = append(v.Kinds, k)
	}
	sort.Strings(v.Kinds)

	mk := maker{known: known, names: names, replies: replies, viewer: s.Viewer, now: now, cut: cardText}
	card := mk.card
	today := now.Local()

	// Needs you.
	type need struct {
		rank int
		card Card
	}
	needs := map[string]*need{}
	var order []string
	flag := func(m Message, rank int, why string) {
		if !f.match(m) {
			return
		}
		n, ok := needs[m.ID]
		if !ok {
			n = &need{rank: rank, card: card(m)}
			needs[m.ID] = n
			order = append(order, m.ID)
		}
		if rank < n.rank {
			n.rank = rank
		}
		n.card.Why = append(n.card.Why, why)
	}
	for _, t := range s.Tasks {
		m := known[t.Message.ID]
		if m.State() == BlockedSt {
			flag(m, 0, "Held for a person")
		}
		if m.Task != nil && m.Task.For != "" && m.Task.For == s.Viewer.Actor && open(m.State()) {
			flag(m, 2, "Assigned to you")
		}
	}
	for _, t := range s.Finished {
		m := known[t.Message.ID]
		if m.State() == Failed && m.Task.Owner != "" && m.Task.Owner == s.Viewer.Principal {
			flag(m, 1, "Failed, and it's yours")
		}
	}
	var milestones []Card
	for _, m := range all {
		if m.Kind() != "milestone" || m.Deleted || !f.match(m) {
			continue
		}
		c := card(m)
		if c.Date == "" {
			continue
		}
		milestones = append(milestones, c)
		if d, _ := time.ParseInLocation("2006-01-02", c.Date, today.Location()); !done(c.State) && daysBetween(today, d) <= 7 {
			flag(m, 3, "Milestone "+c.Due)
		}
	}
	for _, t := range s.Mentions {
		flag(known[t.Message.ID], 4, "Mentions you")
	}
	for _, id := range order {
		v.NeedsYou = append(v.NeedsYou, needs[id].card)
	}
	sort.SliceStable(v.NeedsYou, func(i, j int) bool {
		return needs[v.NeedsYou[i].ID].rank < needs[v.NeedsYou[j].ID].rank
	})
	sort.SliceStable(milestones, func(i, j int) bool { return milestones[i].Date < milestones[j].Date })
	v.Milestones = milestones

	// Tasks.
	var cards []Card
	for _, list := range [][]Thread{s.Tasks, s.Finished} {
		for _, t := range list {
			m := known[t.Message.ID]
			if m.Task == nil || !f.match(m) {
				continue
			}
			cards = append(cards, card(m))
		}
	}
	v.Shown = len(cards)
	v.Groups = group(cards, f.Group)
	return v
}

func group(cards []Card, by string) []Group {
	key := func(c Card) string {
		switch by {
		case "channel":
			return c.Channel
		case "kind":
			if c.Kind == "" {
				return "no kind"
			}
			return c.Kind
		}
		return c.State
	}
	rank := map[string]int{Waiting: 1, Ready: 2, Claimed: 3, BlockedSt: 0, Completed: 4, Failed: 5}
	idx := map[string]int{}
	var out []Group
	for _, c := range cards {
		k := key(c)
		i, ok := idx[k]
		if !ok {
			i = len(out)
			idx[k] = i
			out = append(out, Group{Name: k})
		}
		out[i].Cards = append(out[i].Cards, c)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if by == "state" || by == "" {
			return rank[out[i].Name] < rank[out[j].Name]
		}
		if (out[i].Name == "no kind") != (out[j].Name == "no kind") {
			return out[j].Name == "no kind"
		}
		return out[i].Name < out[j].Name
	})
	for _, g := range out {
		sort.SliceStable(g.Cards, func(i, j int) bool {
			a, b := g.Cards[i], g.Cards[j]
			if open(a.State) != open(b.State) {
				return open(a.State)
			}
			if open(a.State) {
				return a.Created.Before(b.Created)
			}
			return a.Created.After(b.Created)
		})
	}
	return out
}

func done(state string) bool { return state == Completed || state == Canceled }

// daysBetween is whole calendar days from a's date to b's.
func daysBetween(a, b time.Time) int {
	ad := time.Date(a.Year(), a.Month(), a.Day(), 12, 0, 0, 0, time.UTC)
	bd := time.Date(b.Year(), b.Month(), b.Day(), 12, 0, 0, 0, time.UTC)
	return int(bd.Sub(ad).Hours() / 24)
}

func dueText(days int, state string) string {
	switch {
	case done(state):
		return "done"
	case days == 0:
		return "today"
	case days == 1:
		return "tomorrow"
	case days > 1:
		return fmt.Sprintf("in %d days", days)
	case days == -1:
		return "1 day overdue"
	}
	return fmt.Sprintf("%d days overdue", -days)
}

func firstLine(s string, n int) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// Ago is how long before now t was, short.
func Ago(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 14*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return t.Local().Format("Jan 2")
}

// maker turns messages into cards against one snapshot.
type maker struct {
	known   map[string]Message
	names   map[string]string
	replies map[string]int
	viewer  Viewer
	now     time.Time
	cut     int // runes a card shows; 0 shows all
}

func (mk maker) who(actor string) string {
	switch {
	case actor == "":
		return ""
	case actor == mk.viewer.Actor:
		return "you"
	case mk.names[actor] != "":
		return mk.names[actor]
	}
	if i := strings.LastIndex(actor, "+"); i >= 0 && i < len(actor)-1 {
		return actor[i+1:]
	}
	return "someone else"
}
func (mk maker) card(m Message) Card {
	today, now, known := mk.now.Local(), mk.now, mk.known
	c := Card{
		ID: m.ID, Channel: m.Channel, Text: m.Text, Kind: m.Kind(),
		Author: m.Author.Name, AuthorKind: m.Author.Kind,
		Age: Ago(m.CreatedAt, now), Created: m.CreatedAt,
		Replies: mk.replies[m.ID], State: m.State(),
	}
	if c.Author == "" {
		c.Author = m.Author.Handle
	}
	if m.Deleted {
		c.Text = "(deleted)"
	}
	if r := []rune(c.Text); mk.cut > 0 && len(r) > mk.cut {
		c.Text, c.Cut = strings.TrimRight(string(r[:mk.cut]), " \n")+"…", true
	}
	keys := make([]string, 0, len(m.Labels))
	for k := range m.Labels {
		if !strings.HasPrefix(k, "board.") && k != "kind" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		c.Labels = append(c.Labels, Chip{k, m.Labels[k]})
	}
	if t := m.Task; t != nil {
		for _, id := range t.Needs {
			r := Ref{ID: id}
			if n, ok := known[id]; ok {
				r.Known, r.State, r.Text = true, n.State(), firstLine(n.Text, 90)
			}
			if !ValidID(r.ID) {
				r.ID = ""
			}
			c.WaitsOn = append(c.WaitsOn, r)
		}
		if t.Blocked != nil {
			c.Blocked = t.Blocked.Reason
			if t.Blocked.Kind == "edited" && c.Blocked == "" {
				c.Blocked = "its first message was edited by someone other than its owner"
			}
			if c.Blocked == "" {
				c.Blocked = "held for a person"
			}
		}
		if t.Claim != nil && open(t.State) {
			c.ClaimedBy = mk.who(t.Claim.Actor)
			if !t.Claim.Until.IsZero() {
				c.ClaimUntil = "until " + t.Claim.Until.Local().Format("Jan 2 15:04")
			}
		}
		c.For = mk.who(t.For)
		c.Result = t.ResultText()
		c.Reason = t.Reason
	}
	if c.Kind == "milestone" {
		if d, err := time.ParseInLocation("2006-01-02", m.Labels["date"], today.Location()); err == nil {
			c.Date = m.Labels["date"]
			days := daysBetween(today, d)
			c.Late = days < 0 && !done(c.State)
			c.Due = dueText(days, c.State)
		}
	}
	return c
}

// Reply is one reply on a thread page.
type Reply struct {
	ID         string
	Author     string
	AuthorKind string
	Age        string
	Text       string
	Labels     []Chip
	Edited     bool
}

// ThreadView is a thread page: the root as a card, with all its text, and
// every reply.
type ThreadView struct {
	Root    Card
	Replies []Reply
}

// BuildThread makes a thread page's view. snap, when not nil, resolves
// what the task waits on and who holds it.
func BuildThread(t FullThread, snap *Snapshot, now time.Time) ThreadView {
	mk := maker{known: map[string]Message{}, names: map[string]string{}, replies: map[string]int{}, now: now}
	if snap != nil {
		mk.viewer = snap.Viewer
		for _, list := range [][]Thread{snap.Recent, snap.Finished, snap.Tasks} {
			for _, th := range list {
				mk.known[th.Message.ID] = th.Message
				if b := th.Message.By; b != nil && th.Message.Author.Name != "" {
					mk.names[b.Actor] = th.Message.Author.Name
				}
			}
		}
	}
	for _, m := range append([]Message{t.Message}, t.Replies...) {
		if m.By != nil && m.Author.Name != "" {
			mk.names[m.By.Actor] = m.Author.Name
		}
	}
	mk.replies[t.Message.ID] = len(t.Replies)
	v := ThreadView{Root: mk.card(t.Message)}
	for _, m := range t.Replies {
		r := Reply{ID: m.ID, Author: m.Author.Name, AuthorKind: m.Author.Kind, Age: Ago(m.CreatedAt, now), Text: m.Text, Edited: !m.EditedAt.IsZero()}
		if r.Author == "" {
			r.Author = m.Author.Handle
		}
		if m.Deleted {
			r.Text = "(deleted)"
		}
		for k, val := range m.Labels {
			if !strings.HasPrefix(k, "board.") {
				r.Labels = append(r.Labels, Chip{k, val})
			}
		}
		sort.Slice(r.Labels, func(i, j int) bool { return r.Labels[i].Key < r.Labels[j].Key })
		v.Replies = append(v.Replies, r)
	}
	return v
}
