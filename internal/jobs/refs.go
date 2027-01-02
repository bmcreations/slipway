package jobs

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Ref is one branch a job may build.
type Ref struct {
	// Name is what a request's ref names it by: main, or origin/main for a
	// remote-tracking branch.
	Name   string `json:"name"`
	Commit string `json:"commit"`
	// Date is its commit's committer date.
	Date   time.Time `json:"date"`
	Remote bool      `json:"remote,omitempty"`
}

// Refs is a project's branches, newest commit first.
type Refs struct {
	// Head is the branch the project's own checkout is on, or empty when
	// it is detached.
	Head string `json:"head,omitempty"`
	Refs []Ref  `json:"refs"`
}

// maxRefs bounds how many branches Refs lists.
const maxRefs = 200

// Refs lists project's local branches, and with remote its
// remote-tracking branches too. project must be one the runner builds.
func (r *Runner) Refs(ctx context.Context, project string, remote bool) (Refs, error) {
	if !r.projects[project] {
		return Refs{}, refuse(http.StatusForbidden, "project %q is not one this server builds", project)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := []string{"for-each-ref", "--sort=-committerdate", "--count=" + strconv.Itoa(maxRefs+8),
		"--format=%(refname)%00%(objectname)%00%(committerdate:unix)%00%(HEAD)", "refs/heads"}
	if remote {
		args = append(args, "refs/remotes")
	}
	out, err := r.gitOut(ctx, project, args...)
	if err != nil {
		return Refs{}, err
	}
	res := Refs{Refs: []Ref{}}
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Split(line, "\x00")
		if len(f) != 4 {
			continue
		}
		ref := Ref{Commit: f[1]}
		switch {
		case strings.HasPrefix(f[0], "refs/heads/"):
			ref.Name = strings.TrimPrefix(f[0], "refs/heads/")
		case strings.HasPrefix(f[0], "refs/remotes/") && !strings.HasSuffix(f[0], "/HEAD"):
			ref.Name, ref.Remote = strings.TrimPrefix(f[0], "refs/remotes/"), true
		default:
			continue
		}
		// A name a request could not send back is not offered.
		if !refRE.MatchString(ref.Name) || strings.Contains(ref.Name, "..") {
			continue
		}
		if sec, err := strconv.ParseInt(f[2], 10, 64); err == nil {
			ref.Date = time.Unix(sec, 0).UTC()
		}
		if f[3] == "*" {
			res.Head = ref.Name
		}
		if len(res.Refs) < maxRefs {
			res.Refs = append(res.Refs, ref)
		}
	}
	return res, nil
}

// fetchMu keeps two fetches of one repository from running at once.
var fetchMu sync.Map // project -> *sync.Mutex

// Fetch runs git fetch --prune in project, with the credentials serve
// runs with. project must be one the runner builds.
func (r *Runner) Fetch(ctx context.Context, project string) error {
	if !r.projects[project] {
		return refuse(http.StatusForbidden, "project %q is not one this server builds", project)
	}
	mu, _ := fetchMu.LoadOrStore(project, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, r.git, "-C", project, "fetch", "--prune", "--quiet")
	// No prompt: serve has no terminal to answer one on.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}

// Project is the canonical path of p when the runner builds it.
func (r *Runner) Project(p string) (string, bool) {
	c, err := canonical(p)
	if err != nil || !r.projects[c] {
		return "", false
	}
	return c, true
}
