package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/notify"
)

func managedDirs() (string, string) {
	if dir := os.Getenv("SLIPWAY_DATA"); dir != "" {
		return dir, filepath.Join(dir, "worktrees")
	}
	return defaultDataDir(), defaultWorktreeDir()
}

type managedConfig struct {
	Projects      []string `json:"projects"`
	PublicPort    *int     `json:"publicPort,omitempty"`
	Keep          int      `json:"keep"`
	RemoteFetch   bool     `json:"remoteFetch"`
	Ntfy          string   `json:"ntfy"`
	NtfyTokenFile string   `json:"ntfyTokenFile"`
}

func (c managedConfig) save(path string) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return builds.WriteFileAtomic(path, append(b, '\n'))
}

func canonicalProject(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(filepath.Join(abs, builds.ConfigFile)); err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s: missing %s", dir, builds.ConfigFile)
	}
	return abs, nil
}

const defaultPublicPort = 18471

// Listing and removing entries must work after a repository disappears.
func parseConfig(path string) (managedConfig, error) {
	c := managedConfig{Projects: []string{}, Keep: builds.DefaultKeep}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		c.PublicPort = new(defaultPublicPort)
		return c, c.save(path)
	}
	if err != nil {
		return c, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		return c, err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return c, err
	}
	if d.Decode(new(any)) != io.EOF || bytes.Equal(bytes.TrimSpace(b), []byte("null")) || c.Projects == nil {
		return c, errors.New("expected one JSON object with a projects array")
	}
	if c.PublicPort != nil && (*c.PublicPort < 1 || *c.PublicPort > 65535) || c.Keep < 1 {
		return c, errors.New("want publicPort 1–65535 and keep at least 1")
	}
	return c, nil
}

func readConfig(path string) (managedConfig, error) {
	c, err := parseConfig(path)
	if err != nil {
		// Never use a port from a partially decoded config.
		return managedConfig{}, err
	}
	for i, p := range c.Projects {
		if !filepath.IsAbs(p) {
			return c, fmt.Errorf("project %q: want an absolute path", p)
		}
		if c.Projects[i], err = canonicalProject(p); err != nil {
			return c, err
		}
	}
	if c.NtfyTokenFile != "" && c.Ntfy == "" {
		return c, errors.New("ntfyTokenFile needs ntfy")
	}
	if c.Ntfy != "" {
		if _, err := notify.NewNtfy(c.Ntfy, ""); err != nil {
			return c, errors.New("invalid ntfy topic URL")
		}
		if _, err := ntfyToken(c.NtfyTokenFile); err != nil {
			return c, err
		}
	}
	return c, nil
}

func runProjects(_ context.Context, args []string, out, _ io.Writer) error {
	const usage = "usage: slipway projects add <dir> | remove <dir> | list"
	if len(args) == 1 && args[0] == "-h" {
		fmt.Fprintln(out, usage)
		return nil
	}
	list := len(args) == 1 && args[0] == "list"
	if !list && (len(args) != 2 || (args[0] != "add" && args[0] != "remove")) {
		return usagef(usage)
	}
	dir, _ := managedDirs()
	path := filepath.Join(dir, "config.json")
	load := parseConfig
	if args[0] == "add" {
		load = readConfig
	}
	c, err := load(path)
	if err != nil {
		return fmt.Errorf("config.json: %w", err)
	}
	if list {
		for _, p := range c.Projects {
			fmt.Fprintln(out, p)
		}
		return nil
	}
	var p string
	if args[0] == "add" {
		p, err = canonicalProject(args[1])
	} else {
		p, err = filepath.Abs(args[1])
		if err == nil && !slices.Contains(c.Projects, p) {
			if resolved, resolveErr := filepath.EvalSymlinks(p); resolveErr == nil {
				p = resolved
			}
		}
	}
	if err != nil {
		return err
	}
	c.Projects = slices.DeleteFunc(c.Projects, func(s string) bool { return s == p })
	if args[0] == "add" {
		c.Projects = append(c.Projects, p)
	}
	if err := c.save(path); err != nil {
		return err
	}
	fmt.Fprintln(out, "Restart Slipway to apply the change:\nloupe ext add slipway")
	return nil
}

// The descriptor owns the lock. Keep the file in place across restarts.
func lockData(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "serve.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			var pid int
			fmt.Fscan(f, &pid)
			err = fmt.Errorf("Another slipway is using this data directory (pid %d)", pid)
		}
		f.Close()
		return nil, err
	}
	n, err := fmt.Fprintln(f, os.Getpid())
	if err == nil {
		err = f.Truncate(int64(n))
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
