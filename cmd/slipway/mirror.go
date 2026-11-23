package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/bmcreations/slipway/internal/board"
	"github.com/bmcreations/slipway/internal/mirror"
)

const mirrorUsage = `usage: slipway board mirror [-C dir | -config path] [-board-url url] [-json] [-plan out.json]
       slipway board mirror -apply plan.json [-C dir | -config path] [-board-url url] [-json]

Copies the repository's board channel to GitHub issues, one way, as the
board block of its .slipway.json says. Without -apply it changes nothing:
it prints each task it would open or close, and each one linked, skipped
or held, with why.

  -C dir         look for .slipway.json from dir up (default: the current directory)
  -config path   the .slipway.json to read
  -board-url url the board (default: the one slipway serve reads, from its API)
  -server url    the slipway API, for -board-url's default
  -plan path     also write the opens and closes to path, for -apply
  -apply path    read the board again and act on the plan at path: only on
                 entries whose task is unchanged since the plan was made
  -json          print JSON
  -vercel path   the vercel CLI (default: vercel)
  -gh path       the gh CLI (default: gh)
`

type mirrorOptions struct {
	dir, configPath, boardURL, server string
	plan, apply                       string
	json                              bool
	vercel, gh                        string
}

func parseMirrorFlags(args []string, stderr io.Writer) (mirrorOptions, error) {
	var o mirrorOptions
	fs := flag.NewFlagSet("board mirror", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, mirrorUsage) }
	fs.StringVar(&o.dir, "C", "", "")
	fs.StringVar(&o.configPath, "config", "", "")
	fs.StringVar(&o.boardURL, "board-url", "", "")
	fs.StringVar(&o.server, "server", "", "")
	fs.StringVar(&o.plan, "plan", "", "")
	fs.StringVar(&o.apply, "apply", "", "")
	fs.BoolVar(&o.json, "json", false, "")
	fs.StringVar(&o.vercel, "vercel", "vercel", "")
	fs.StringVar(&o.gh, "gh", "gh", "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return o, err
		}
		return o, usageError{err}
	}
	if fs.NArg() > 0 {
		return o, usagef("unexpected argument %q", fs.Arg(0))
	}
	if o.dir != "" && o.configPath != "" {
		return o, usagef("-C and -config: give one; -config names the file, -C where to look for it")
	}
	if o.plan != "" && o.apply != "" {
		return o, usagef("-plan and -apply: -plan writes a plan, -apply acts on one")
	}
	return o, nil
}

// runMirror is `slipway board mirror`.
func runMirror(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	o, err := parseMirrorFlags(args, stderr)
	if err != nil {
		return err
	}
	path, repoCfg, err := findConfig(buildOptions{dir: o.dir, configPath: o.configPath})
	if err != nil {
		return err
	}
	if _, ok := mirror.FromRepoConfig(repoCfg, ""); !ok {
		if o.json {
			return json.NewEncoder(stdout).Encode(mirrorReport{Counts: map[string]int{}, Tasks: []mirror.Outcome{}})
		}
		fmt.Fprintf(stdout, "%s has no board mirror block: nothing to copy\n", path)
		return nil
	}
	boardURL := o.boardURL
	if boardURL == "" {
		if boardURL, err = serveBoardURL(ctx, o.server, repoCfg.Server); err != nil {
			return err
		}
	}
	cfg, _ := mirror.FromRepoConfig(repoCfg, boardURL)
	if err := board.CheckURL(cfg.BoardURL); err != nil {
		return usagef("-board-url: %v", err)
	}
	vercel, err := lookPath(o.vercel)
	if err != nil {
		return fmt.Errorf("-vercel %q: %w; the mirror reads the board through the vercel CLI", o.vercel, err)
	}
	client := &board.Client{Bin: vercel, URL: cfg.BoardURL}
	var plan mirror.Plan
	if o.apply != "" {
		// Read the plan before anything else, so a bad one fails first.
		f, err := os.Open(o.apply)
		if err != nil {
			return err
		}
		plan, err = mirror.ReadPlan(f)
		f.Close()
		if err != nil {
			return err
		}
	}
	gh, err := lookPath(o.gh)
	ghErr := err
	in, err := mirror.Gather(ctx, client, cfg)
	if err != nil {
		return err
	}
	out := mirror.Classify(cfg, in)
	needGH := o.apply != ""
	for _, x := range out {
		needGH = needGH || x.Action == mirror.Close
	}
	if needGH && ghErr != nil {
		return fmt.Errorf("-gh %q: %w; the mirror reads and writes GitHub issues through the gh CLI", o.gh, ghErr)
	}
	github := &mirror.GH{Bin: gh}
	if o.apply != "" {
		// Apply asks GitHub for each close's state itself.
		return applyMirror(ctx, cfg, plan, out, client, github, o.json, stdout, stderr)
	}
	if err := mirror.CheckIssues(ctx, github, cfg.Repo, out); err != nil {
		return err
	}
	if o.plan != "" {
		if err := writePlan(o.plan, mirror.MakePlan(cfg, out)); err != nil {
			return err
		}
	}
	return printMirror(cfg, in, out, o, stdout)
}

// serveBoardURL is the board slipway serve reads, from GET /api/board. Only
// the URL is taken; the mirror reads the board itself.
func serveBoardURL(ctx context.Context, flagServer, fileServer string) (string, error) {
	base, err := checkServer(resolveServer(flagServer, fileServer, os.Getenv("SLIPWAY_SERVER")))
	if err != nil {
		return "", usageError{err}
	}
	var st board.Status
	if err := newAPIClient(base).get(ctx, "/api/board", &st); err != nil {
		return "", fmt.Errorf("no -board-url, and slipway serve gave no board: %w", err)
	}
	if st.Snapshot == nil || st.Snapshot.Viewer.Board == "" {
		return "", errors.New("no -board-url, and slipway serve hasn't read its board yet; give -board-url")
	}
	return st.Snapshot.Viewer.Board, nil
}

func writePlan(path string, p mirror.Plan) error {
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o600)
}

// mirrorReport is the dry run as -json prints it.
type mirrorReport struct {
	Repo    string `json:"repo"`
	Channel string `json:"channel"`
	// Truncated says the board had more open tasks than slipway reads.
	Truncated bool             `json:"truncated"`
	Counts    map[string]int   `json:"counts"`
	Tasks     []mirror.Outcome `json:"tasks"`
}

var mirrorOrder = []mirror.Action{mirror.Open, mirror.Close, mirror.Linked, mirror.Skipped, mirror.Held}

func printMirror(cfg mirror.Config, in mirror.Input, out []mirror.Outcome, o mirrorOptions, w io.Writer) error {
	counts := map[string]int{}
	for _, a := range mirrorOrder {
		counts[string(a)] = 0
	}
	for _, x := range out {
		counts[string(x.Action)]++
	}
	if o.json {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(mirrorReport{Repo: cfg.Repo, Channel: cfg.Channel, Truncated: in.OpenTruncated, Counts: counts, Tasks: out})
	}
	fmt.Fprintf(w, "channel %s -> github %s (dry run: nothing changed)\n", cfg.Channel, cfg.Repo)
	if in.OpenTruncated {
		fmt.Fprintln(w, "the board has more open tasks than slipway reads; the newest are not here")
	}
	for _, a := range mirrorOrder {
		for _, x := range out {
			if x.Action != a {
				continue
			}
			fmt.Fprintf(w, "\n%-7s %s  %s\n", x.Action, x.ID, mirrorDetail(x))
			if x.Action == mirror.Open {
				fmt.Fprintf(w, "  title: %s\n", x.Title)
				for _, l := range strings.Split(x.Body, "\n") {
					fmt.Fprintf(w, "  | %s\n", l)
				}
			}
		}
	}
	var parts []string
	for _, a := range mirrorOrder {
		parts = append(parts, fmt.Sprintf("%d %s", counts[string(a)], a))
	}
	fmt.Fprintf(w, "\n%s\n", strings.Join(parts, ", "))
	if o.plan != "" {
		fmt.Fprintf(w, "plan: %s (%d to open, %d to close); run slipway board mirror -apply %s\n", o.plan, counts["open"], counts["close"], o.plan)
	}
	return nil
}

func mirrorDetail(x mirror.Outcome) string {
	switch x.Action {
	case mirror.Open:
		return fmt.Sprintf("%s, label %s", x.Kind, x.Label)
	case mirror.Close:
		return fmt.Sprintf("issue %d (%s)", x.Issue, x.Reason)
	case mirror.Linked:
		return fmt.Sprintf("issue %d (%s)", x.Issue, x.Reason)
	}
	return x.Reason
}

func applyMirror(ctx context.Context, cfg mirror.Config, plan mirror.Plan, fresh []mirror.Outcome, client *board.Client, gh mirror.GitHub, asJSON bool, stdout, stderr io.Writer) error {
	canLabel := false
	for _, e := range plan.Entries {
		if e.Action != mirror.Open {
			continue
		}
		v, err := client.Whoami(ctx)
		if err != nil {
			return err
		}
		canLabel = v.May("label", cfg.Channel)
		break
	}
	a := &mirror.Applier{
		Config:   cfg,
		GitHub:   gh,
		Board:    &board.Writer{Bin: client.Bin, URL: client.URL},
		CanLabel: canLabel,
	}
	results, err := a.Apply(ctx, plan, fresh)
	if results == nil && err != nil {
		return err
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if jerr := enc.Encode(map[string]any{"repo": cfg.Repo, "channel": cfg.Channel, "results": results}); jerr != nil {
			return jerr
		}
	} else {
		for _, r := range results {
			line := fmt.Sprintf("%-5s %s  %s", r.Action, r.ID, r.Status)
			if r.URL != "" {
				line += "  " + r.URL
			} else if r.Issue > 0 {
				line += fmt.Sprintf("  issue %d", r.Issue)
			}
			if r.Reason != "" {
				line += ": " + r.Reason
			}
			fmt.Fprintln(stdout, line)
		}
		if len(results) == 0 {
			fmt.Fprintln(stdout, "the plan has nothing to open or close")
		}
	}
	for _, r := range results {
		if r.SetByHand != "" {
			fmt.Fprintf(stderr, "slipway: %s exists; set %s on task %s by hand\n", r.URL, r.SetByHand, r.ID)
		}
	}
	return err
}
