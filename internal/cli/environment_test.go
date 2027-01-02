package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/slipway/internal/jobs"
)

func TestJobEnvironment(t *testing.T) {
	t.Setenv("ANDROID_HOME", fakeSDK(t))
	t.Setenv("LOUPE_TOKEN", "test")
	t.Setenv("LOUPE_OTHER", "test")
	t.Setenv("SLIPWAY_NTFY_TOKEN", "test")
	t.Setenv("KEEP_ME", "test")
	dir := t.TempDir()
	t.Setenv("REPORT_DIR", dir)
	const names = `env | cut -d= -f1 | grep -E '^(KEEP_ME$|LOUPE_|SLIPWAY_NTFY_TOKEN$)' > "$REPORT_DIR"/`
	step, _ := json.Marshal([]string{"sh", "-c", names + "recipe"})
	repo := buildRepo(t, `["mkdir","-p","build"]`, string(step))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	git("init", "-q")
	git("config", "core.hooksPath", dir)
	git("add", "-f", ".")
	git("commit", "-qm", "fixture")
	if err := os.WriteFile(filepath.Join(dir, "post-checkout"), []byte("#!/bin/sh\n"+names+"hook\n"), 0700); err != nil {
		t.Fatal(err)
	}
	r, err := jobs.New(jobs.Config{Projects: []string{repo}, LogDir: filepath.Join(dir, "jobs"), WorktreeDir: filepath.Join(dir, "worktrees"), Builder: &jobs.ExecBuilder{Exe: slipwayBinary(t), Server: startStack(t).apiURL()}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Shutdown()
	j, err := r.Submit(jobs.Request{Project: repo, Ref: "HEAD", Verify: new(false)})
	if err != nil {
		t.Fatal(err)
	}
	r.Wait(t.Context(), j.ID, 30*time.Second)
	if info, _ := r.Get(j.ID); info.State != jobs.Succeeded {
		t.Fatalf("job: %+v", info)
	}
	for _, file := range []string{"recipe", "hook"} {
		t.Run(file, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join(dir, file))
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(b)) != "KEEP_ME" {
				t.Errorf("environment names: %s", strings.Fields(string(b)))
			}
		})
	}
}
