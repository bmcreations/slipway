package jobs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/bmcreations/slipway/internal/builds"
)

// copyUntracked copies the files the project's .slipway.json lists under
// worktree.copy from the project directory into the worktree. The list is
// read from the project directory serve was given, not from the commit, so
// it holds for every ref, old ones included.
//
// Reads follow symlinks: the project directory is the caller's own
// checkout, and a secrets file linked in from elsewhere is ordinary. Writes
// go through an os.Root on the worktree, so a symlink committed at the ref
// cannot send a copy outside it. A file the commit already has is kept:
// what is committed wins.
func copyUntracked(project, wt, rel string, log io.Writer) error {
	cfg, err := builds.LoadRepoConfig(filepath.Join(project, builds.ConfigFile))
	if err != nil {
		return fmt.Errorf("read the project's %s for worktree.copy: %w", builds.ConfigFile, err)
	}
	if cfg.Worktree == nil || len(cfg.Worktree.Copy) == 0 {
		return nil
	}
	root, err := os.OpenRoot(wt)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, p := range cfg.Worktree.Copy {
		src := filepath.Join(project, p)
		fi, err := os.Stat(src)
		if errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(log, "==> worktree.copy: %s is not in %s; the build runs without it\n", p, project)
			continue
		}
		if err != nil {
			return fmt.Errorf("worktree.copy %s: %w", p, err)
		}
		fmt.Fprintf(log, "==> copy %s into the worktree\n", p)
		dst := filepath.Join(rel, p)
		if !fi.IsDir() {
			if err := copyFileInto(root, src, dst, fi, log, p); err != nil {
				return fmt.Errorf("worktree.copy %s: %w", p, err)
			}
			continue
		}
		err = filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			sub, err := filepath.Rel(src, path)
			if err != nil {
				return err
			}
			name := filepath.Join(p, sub)
			if d.IsDir() {
				if sub == ".git" || filepath.Base(path) == ".git" {
					return filepath.SkipDir
				}
				return root.MkdirAll(filepath.Join(dst, sub), 0o755)
			}
			if !d.Type().IsRegular() {
				fmt.Fprintf(log, "    %s: not a regular file; skipped\n", name)
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			return copyFileInto(root, path, filepath.Join(dst, sub), info, log, name)
		})
		if err != nil {
			return fmt.Errorf("worktree.copy %s: %w", p, err)
		}
	}
	return nil
}

// copyFileInto copies src to dst inside root, keeping src's permission
// bits. A dst that exists is left as it is.
func copyFileInto(root *os.Root, src, dst string, fi fs.FileInfo, log io.Writer, name string) error {
	if !fi.Mode().IsRegular() {
		return errors.New("not a regular file or directory")
	}
	if err := root.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := root.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm())
	if errors.Is(err, fs.ErrExist) {
		fmt.Fprintf(log, "    %s: the commit has it; kept the committed one\n", name)
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
