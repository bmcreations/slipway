package jobs

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/bmcreations/slipway/internal/builds"
)

func TestRefs(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	origin := t.TempDir()
	git(t, origin, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(origin, builds.ConfigFile), []byte(`{"version": 1, "name": "example", "android": {"steps": [["true"]], "apk": "app.apk"}}`), 0o644)
	git(t, origin, "add", ".")
	git(t, origin, "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "one", "--date=2026-01-01T00:00:00Z")

	repo := filepath.Join(t.TempDir(), "clone")
	if out, err := exec.Command("git", "clone", "-q", origin, repo).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	repo, _ = filepath.EvalSymlinks(repo)
	git(t, repo, "switch", "-q", "-c", "feat/new")
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "two")
	// A branch whose name a request could not send back is left out.
	git(t, repo, "branch", "fix/a,b")
	git(t, origin, "branch", "feat/upstream")

	r := newRunner(t, newFake(), 0, repo)
	refs, err := r.Refs(context.Background(), repo, false)
	if err != nil {
		t.Fatal(err)
	}
	if refs.Head != "feat/new" {
		t.Errorf("head %q", refs.Head)
	}
	var names []string
	for _, ref := range refs.Refs {
		names = append(names, ref.Name)
		if ref.Remote || len(ref.Commit) != 40 || ref.Date.IsZero() {
			t.Errorf("ref %+v", ref)
		}
	}
	if len(names) != 2 || names[0] != "feat/new" || names[1] != "main" {
		t.Errorf("local refs %v, want feat/new then main", names)
	}

	// The remote's new branch shows only after a fetch, and only when
	// remote branches are asked for.
	if err := r.Fetch(context.Background(), repo); err != nil {
		t.Fatal(err)
	}
	refs, _ = r.Refs(context.Background(), repo, true)
	found := false
	for _, ref := range refs.Refs {
		if ref.Name == "origin/HEAD" {
			t.Error("origin/HEAD listed")
		}
		if ref.Name == "origin/feat/upstream" && ref.Remote {
			found = true
		}
	}
	if !found {
		t.Errorf("origin/feat/upstream missing from %+v", refs.Refs)
	}

	// Only projects the runner builds.
	other := project(t)
	var je *Error
	if _, err := r.Refs(context.Background(), other, false); !errors.As(err, &je) || je.Status != 403 {
		t.Errorf("another project's refs: %v", err)
	}
	if err := r.Fetch(context.Background(), other); !errors.As(err, &je) || je.Status != 403 {
		t.Errorf("another project's fetch: %v", err)
	}
	if _, ok := r.Project(repo + "/."); !ok {
		t.Error("Project refused another spelling of the project")
	}
	if _, ok := r.Project(other); ok {
		t.Error("Project accepted a project the runner does not build")
	}
}
