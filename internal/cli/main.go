// Package cli keeps development builds of iOS and Android apps on a Mac
// and gives each one an install link a phone can open.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"sort"
	"strings"
)

// version is set at link time (-ldflags "-X github.com/bmcreations/slipway/internal/cli.version=...").
var version = "dev"

type command struct {
	summary string
	run     func(ctx context.Context, args []string, stdout, stderr io.Writer) error
}

// commands is every subcommand. Adding one is one entry.
var commands map[string]command

func init() {
	commands = map[string]command{
		"projects": {"manage the repositories Loupe may build", runProjects},
		"serve":    {"serve the build API on loopback and install links over TLS", runServe},
		"build":    {"build this repository's app, upload it and check its link", runBuild},
		"mcp":      {"serve slipway's tools to an MCP client over stdio", runMCP},
		"remote":   {"print or replace the remote build page's link", runRemote},
		"version":  {"print the version", runVersion},
		"help":     {"show this help", runHelp},
	}
}

func Main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	name := args[0]
	switch name {
	case "-h", "-help", "--help":
		name = "help"
	case "-version", "--version":
		name = "version"
	}
	cmd, ok := commands[name]
	commandArgs := args[1:]
	flagName, _, _ := strings.Cut(name, "=")
	switch flagName {
	case "-loupe", "-addr", "-src", "-data-dir":
		name = "managed"
		cmd.run, ok = runManaged, true
		commandArgs = args
	}
	if !ok {
		fmt.Fprintf(stderr, "slipway: unknown command %q\n\n", args[0])
		usage(stderr)
		return 2
	}
	err := cmd.run(ctx, commandArgs, stdout, stderr)
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, new(usageError)):
		fmt.Fprintf(stderr, "slipway %s: %v\n", name, err)
		return 2
	default:
		fmt.Fprintf(stderr, "slipway %s: %v\n", name, err)
		return 1
	}
}

// usageError is a mistake in how a command was called: exit status 2.
type usageError struct{ error }

func usagef(format string, args ...any) error { return usageError{fmt.Errorf(format, args...)} }

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: slipway <command> [flags]")
	fmt.Fprintln(w)
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "  %-8s %s\n", n, commands[n].summary)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Run slipway <command> -h for a command's flags.")
}

func runHelp(_ context.Context, _ []string, stdout, _ io.Writer) error {
	usage(stdout)
	return nil
}

func runVersion(_ context.Context, _ []string, stdout, _ io.Writer) error {
	v := version
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 7 {
				v += " " + s.Value[:7]
			}
		}
	}
	fmt.Fprintln(stdout, "slipway", v)
	return nil
}
