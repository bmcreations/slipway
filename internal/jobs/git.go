package jobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// gitOut runs git in dir and answers its stdout, trimmed. A failure
// answers git's stderr.
func (r *Runner) gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, r.git, append([]string{"-C", dir}, args...)...)
	cmd.Env = childEnv()
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", errors.New(msg)
		}
		return "", err
	}
	return strings.TrimSpace(stdout.String()), nil
}

// gitTop is the top of the work tree project is in.
func (r *Runner) gitTop(ctx context.Context, project string) (string, error) {
	top, err := r.gitOut(ctx, project, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(top)
}

// resolve is the full commit ref names in project's repository. ref has
// passed refRE, and --end-of-options keeps git from reading it as a flag
// anyway.
func (r *Runner) resolve(ctx context.Context, project, ref string) (string, error) {
	commit, err := r.gitOut(ctx, project, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if err != nil || commit == "" {
		return "", errors.New("no such commit in the project's repository")
	}
	return commit, nil
}

// checkout adds a worktree at j's commit, detached, and answers it, the
// project's place in it, and a func that removes it. The caller's
// working tree is never touched. The worktree holds what is committed,
// plus what the project's worktree.copy lists (copy.go): other untracked
// files, such as local.properties, are not in it.
func (r *Runner) checkout(ctx context.Context, j *job, log io.Writer) (wt, rel string, cleanup func(), err error) {
	top, err := r.gitTop(ctx, j.project)
	if err != nil {
		return "", "", nil, fmt.Errorf("find the repository of %s: %w", j.project, err)
	}
	rel, err = filepath.Rel(top, j.project)
	if err != nil {
		return "", "", nil, err
	}
	wt = filepath.Join(r.wtDir, j.id)
	fmt.Fprintf(log, "==> check out %s (%s) in %s\n", j.ref, short(j.commit), wt)
	cmd := exec.CommandContext(ctx, r.git, "-C", top, "worktree", "add", "--detach", "--end-of-options", wt, j.commit)
	cmd.Env = childEnv()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Run(); err != nil {
		os.RemoveAll(wt)
		return "", "", nil, fmt.Errorf("git worktree add: %w", err)
	}
	cleanup = func() {
		// The job's context may be over: removal gets its own.
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := r.gitOut(ctx, top, "worktree", "remove", "--force", wt); err != nil {
			r.logf("jobs: %s: git worktree remove %s: %v", j.id, wt, err)
		}
		os.RemoveAll(wt)
		_, _ = r.gitOut(ctx, top, "worktree", "prune")
	}
	if err := copyUntracked(j.project, wt, rel, log); err != nil {
		cleanup()
		return "", "", nil, err
	}
	return wt, rel, cleanup, nil
}

func short(commit string) string {
	if len(commit) > 12 {
		return commit[:12]
	}
	return commit
}
