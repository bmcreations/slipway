package board

import (
	"context"
	"fmt"
	"regexp"
	"time"
)

// GitHubLabel is the label `slipway board mirror -apply` sets on a task it
// copied to a GitHub issue: github=owner/name#N.
const GitHubLabel = "github"

// issueRef is a label value Writer sets: owner/name#N.
var issueRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}#[1-9][0-9]{0,9}$`)

// Writer is slipway's one way to write to a board, apart from the read-only
// Client. It runs one verb, label, and sets one label, github=, on a task
// that has none, so a second mirror run cannot open a duplicate issue.
type Writer struct {
	// Bin is the vercel CLI.
	Bin string
	// URL is the board.
	URL string
	// Timeout bounds one call. Zero means DefaultTimeout.
	Timeout time.Duration
}

// LinkIssue sets github=<repo>#<n> on the task id, only while it has no
// github label: `vercel board label <id> github=<repo>#<n> --if-unset
// github`.
func (w *Writer) LinkIssue(ctx context.Context, id, repo string, n int) error {
	if !ValidID(id) {
		return fmt.Errorf("id %q: not a message ID", id)
	}
	ref := fmt.Sprintf("%s#%d", repo, n)
	if !issueRef.MatchString(ref) {
		return fmt.Errorf("issue %q: want owner/name#N", ref)
	}
	_, err := call(ctx, w.Bin, w.URL, w.Timeout, "label", []string{id, GitHubLabel + "=" + ref, "--if-unset", GitHubLabel})
	return err
}
