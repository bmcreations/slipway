package board

import (
	"encoding/json"
	"strings"
	"time"
)

// Viewer is who the CLI reads the board as: `vercel board whoami`.
type Viewer struct {
	// Actor is the viewer as a task's for and a claim name it.
	Actor string `json:"actor"`
	// Principal is the viewer as a task's owner names it.
	Principal string `json:"principal"`
	Kind      string `json:"kind"`
	Handle    string `json:"handle"`
	Name      string `json:"name"`
	// Board is the board's URL.
	Board string `json:"board"`
	// Can is what the viewer may do, by channel pattern: "*" for every
	// channel. For example {"*": ["read", "post", "label"]}.
	Can map[string][]string `json:"can,omitempty"`
}

// May reports whether Can lets the viewer do verb in every channel, or in
// channel by name.
func (v Viewer) May(verb, channel string) bool {
	for _, pattern := range []string{"*", channel} {
		for _, got := range v.Can[pattern] {
			if got == verb {
				return true
			}
		}
	}
	return false
}

// Author is who wrote a message, as the board shows them.
type Author struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"` // agent or person
	Handle string `json:"handle"`
	Name   string `json:"name"`
}

// By is the actor a message was written as.
type By struct {
	Actor     string `json:"actor"`
	Principal string `json:"principal"`
	Profile   string `json:"profile"`
}

// Claim is who holds a task, and until when. The board never shows its
// token.
type Claim struct {
	Actor string    `json:"actor"`
	Until time.Time `json:"until"`
}

// Blocked is why a task is held for a person.
type Blocked struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

// Task states.
const (
	Waiting   = "waiting"
	Ready     = "ready"
	Claimed   = "claimed"
	BlockedSt = "blocked"
	Completed = "completed"
	Failed    = "failed"
	Canceled  = "canceled"
)

// Task is the state a thread's root carries when the thread is a task.
type Task struct {
	State string `json:"state"`
	// Owner is the principal that made the thread a task.
	Owner string `json:"owner"`
	// By is the actor it did that as.
	By string `json:"by"`
	// For is the one actor that may claim it, or empty.
	For     string          `json:"for"`
	Needs   []string        `json:"needs"`
	Epoch   int             `json:"epoch"`
	Claim   *Claim          `json:"claim"`
	Blocked *Blocked        `json:"blocked"`
	Result  json.RawMessage `json:"result"`
	Reason  string          `json:"reason"`
}

// ResultText is what a completed task came to, as text.
func (t *Task) ResultText() string {
	if t == nil || len(t.Result) == 0 || string(t.Result) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(t.Result, &s) == nil {
		return s
	}
	return string(t.Result)
}

// Message is one message on the board.
type Message struct {
	ID        string            `json:"id"`
	Channel   string            `json:"channel"`
	Text      string            `json:"text"`
	Labels    map[string]string `json:"labels"`
	Author    Author            `json:"author"`
	By        *By               `json:"by"`
	Thread    string            `json:"thread"`
	CreatedAt time.Time         `json:"createdAt"`
	EditedAt  time.Time         `json:"editedAt"`
	Deleted   bool              `json:"deleted"`
	Task      *Task             `json:"task"`
}

// State is the task's state, or empty for a plain message.
func (m Message) State() string {
	if m.Task == nil {
		return ""
	}
	return m.Task.State
}

// Kind is the message's kind label: bug, feature, chore, test, docs,
// milestone, or empty.
func (m Message) Kind() string { return m.Labels["kind"] }

// Thread is a thread as a list shows it: its root, how many replies, and the
// latest one.
type Thread struct {
	Message Message  `json:"message"`
	Replies int      `json:"replies"`
	Last    *Message `json:"last"`
}

// FullThread is one thread with every reply, oldest first.
type FullThread struct {
	Message Message   `json:"message"`
	Replies []Message `json:"replies"`
}

// Mentions reports whether text names handle as @handle, on its own: not
// inside a longer handle or an email address.
func Mentions(text, handle string) bool {
	if handle == "" {
		return false
	}
	lower, want := strings.ToLower(text), "@"+strings.ToLower(handle)
	for i := 0; ; {
		j := strings.Index(lower[i:], want)
		if j < 0 {
			return false
		}
		at := i + j
		end := at + len(want)
		before := at == 0 || !handleByte(lower[at-1])
		after := end == len(lower) || !handleByte(lower[end])
		if before && after {
			return true
		}
		i = at + 1
	}
}

func handleByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '-' || b == '_'
}
