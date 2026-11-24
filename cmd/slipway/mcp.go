package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/server"
)

const mcpUsage = `usage: slipway mcp [-server url]

Serves slipway's tools to an MCP client over stdio: JSON-RPC on stdin and
stdout, logs on stderr. A client runs it as the command "slipway mcp".

flags:
  -server url  the slipway API (default: SLIPWAY_SERVER, then ` + builds.DefaultServer + `).
               The build tool passes it on; without it, each build reads the
               repository's .slipway.json first, as slipway build does
`

// mcpInstructions reach the model when a client connects.
const mcpInstructions = `slipway keeps development builds of iOS and Android apps on this Mac, served by slipway serve, and gives each one an install link a phone can open.

The build tool runs slipway build for an app repository in the background and answers at once with a job. Poll the job with build_status, which waits up to wait_seconds for it to finish, until its state is succeeded (result holds the build and its links), failed or canceled. build_cancel stops it.

slipway does not install anything on a device. To install a build on a device or simulator, use loupe, giving it the build's file link.

When slipway serve was started with -board-url, board_link answers the link a phone on the tailnet opens to read that Vercel Board. Anyone holding the link can read every channel on it, so give it only to the board's owner.`

// runMCP is `slipway mcp`: an MCP server on stdin and stdout. Nothing but
// JSON-RPC may reach stdout, so each build runs with its stdout captured
// and its stderr in a log file.
func runMCP(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, mcpUsage) }
	serverFlag := fs.String("server", "", "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError{err}
	}
	if fs.NArg() > 0 {
		return usagef("unexpected %s", strings.Join(fs.Args(), " "))
	}
	base, err := checkServer(resolveServer(*serverFlag, "", os.Getenv("SLIPWAY_SERVER")))
	if err != nil {
		return usageError{err}
	}
	jobs, err := newJobManager(*serverFlag)
	if err != nil {
		return err
	}

	// From here on, anything that prints to os.Stdout lands on stderr
	// rather than in the middle of a JSON-RPC message.
	out := stdout
	if stdout == os.Stdout {
		os.Stdout = os.Stderr
		defer func() { os.Stdout = out.(*os.File) }()
	}
	// SIGHUP too: a terminal that closes sends it to the client's group,
	// and slipway mcp is in it. The builds have groups of their own, so
	// they would outlive it.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	in := &eofReader{r: os.Stdin, eof: make(chan struct{})}
	t := &mcp.IOTransport{Reader: in, Writer: nopWriteCloser{out}}
	ran := make(chan error, 1)
	go func() { ran <- newMCPServer(newAPIClient(base), jobs).Run(ctx, t) }()

	// The session is over at stdin EOF or a signal, and no build outlives
	// it. Run waits for tool calls in flight, such as a build_status wait,
	// and a client that follows its SIGTERM with a SIGKILL would orphan the
	// builds, so they end first.
	select {
	case err = <-ran:
		jobs.shutdown()
	case <-ctx.Done():
		jobs.shutdown()
		select {
		case err = <-ran:
		case <-time.After(5 * time.Second):
			err = nil
		}
	case <-in.eof:
		jobs.shutdown()
		err = <-ran
	}
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// eofReader closes eof once a read fails: stdin is over.
type eofReader struct {
	r    io.ReadCloser
	once sync.Once
	eof  chan struct{}
}

func (e *eofReader) Close() error { return e.r.Close() }

func (e *eofReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil {
		e.once.Do(func() { close(e.eof) })
	}
	return n, err
}

func newMCPServer(api *apiClient, jobs *jobManager) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "slipway", Version: version}, &mcp.ServerOptions{
		Instructions: mcpInstructions,
	})
	addAPITools(s, api)
	addBuildTools(s, jobs)
	return s
}

// answer is a tool's success: out as indented JSON in the text, written
// without HTML escaping so every link reads as it is (json.Marshal writes
// an iOS install link's & as \u0026), and out again as the structured
// result.
func answer[T any](out T) (*mcp.CallToolResult, T, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		var zero T
		return nil, zero, err
	}
	text := strings.TrimSuffix(b.String(), "\n")
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, out, nil
}

// apiError says what to do about a server that isn't running.
func apiError(err error) error {
	if ue := (*unreachableError)(nil); errors.As(err, &ue) {
		return fmt.Errorf("%w. Start it with `slipway serve`, or point slipway mcp at another with -server or SLIPWAY_SERVER", err)
	}
	return err
}

// withDefaults is T's input schema with a default for each named
// property, so a client sees it and the SDK fills it in.
func withDefaults[T any](defaults map[string]any, tweak func(props map[string]*jsonschema.Schema)) *jsonschema.Schema {
	s, err := jsonschema.For[T](nil)
	if err != nil {
		panic(err)
	}
	for name, v := range defaults {
		p := s.Properties[name]
		if p == nil {
			panic("no property " + name)
		}
		raw, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		p.Default = raw
	}
	if tweak != nil {
		tweak(s.Properties)
	}
	return s
}

func readOnlyTool() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)}
}

func checkID(id string) error {
	if !builds.ValidID(id) {
		return fmt.Errorf("id %q is not a build id, such as 20261123-101500-android-k3x9q2; the builds tool lists them", id)
	}
	return nil
}

type buildsIn struct {
	Project  string `json:"project,omitempty" jsonschema:"only this project's builds: the name in .slipway.json"`
	Platform string `json:"platform,omitempty" jsonschema:"only this platform: ios or android"`
	Limit    int    `json:"limit,omitempty" jsonschema:"at most this many builds"`
}

type buildsOut struct {
	Builds []server.BuildInfo `json:"builds" jsonschema:"newest first"`
}

type buildIDIn struct {
	ID string `json:"id" jsonschema:"a build id, as the builds tool lists it"`
}

type pinIn struct {
	ID     string `json:"id" jsonschema:"a build id, as the builds tool lists it"`
	Pinned *bool  `json:"pinned,omitempty" jsonschema:"true pins the build, false unpins it"`
}

type rekeyIn struct {
	ID      string `json:"id,omitempty" jsonschema:"a build id: give a new key to this build's link"`
	Project string `json:"project,omitempty" jsonschema:"a project name: give a new key to this project's link"`
}

type rekeyOut struct {
	Build   *server.BuildInfo `json:"build,omitempty" jsonschema:"the build and its new links, when id was given"`
	Project string            `json:"project,omitempty" jsonschema:"the project, when project was given"`
	Link    string            `json:"link,omitempty" jsonschema:"the project's new link, when project was given"`
}

type deleteOut struct {
	ID      string `json:"id"`
	Deleted bool   `json:"deleted"`
}

func addAPITools(s *mcp.Server, c *apiClient) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "builds",
		Description: "List the builds slipway serve holds, newest first, each with its install links (page, install, file, and manifest for iOS).",
		Annotations: readOnlyTool(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in buildsIn) (*mcp.CallToolResult, buildsOut, error) {
		if in.Platform != "" && !builds.ValidPlatform(in.Platform) {
			return nil, buildsOut{}, fmt.Errorf("platform %q: want ios or android", in.Platform)
		}
		if in.Limit < 0 {
			return nil, buildsOut{}, errors.New("limit: a positive number")
		}
		q := url.Values{}
		if in.Project != "" {
			q.Set("project", in.Project)
		}
		if in.Platform != "" {
			q.Set("platform", in.Platform)
		}
		if in.Limit > 0 {
			q.Set("limit", strconv.Itoa(in.Limit))
		}
		path := "/api/builds"
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
		var list server.BuildListResponse
		if err := c.get(ctx, path, &list); err != nil {
			return nil, buildsOut{}, apiError(err)
		}
		return answer(buildsOut{Builds: list})
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "build_info",
		Description: "One build and its install links.",
		Annotations: readOnlyTool(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in buildIDIn) (*mcp.CallToolResult, server.BuildInfo, error) {
		if err := checkID(in.ID); err != nil {
			return nil, server.BuildInfo{}, err
		}
		var b server.BuildInfo
		if err := c.get(ctx, "/api/builds/"+in.ID, &b); err != nil {
			return nil, server.BuildInfo{}, apiError(err)
		}
		return answer(b)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "projects",
		Description: "List each project builds were uploaded under, with its newest build per platform and its project link, which always opens the project's newest builds.",
		Annotations: readOnlyTool(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, server.BuildProjectsResponse, error) {
		var p server.BuildProjectsResponse
		if err := c.get(ctx, "/api/builds/projects", &p); err != nil {
			return nil, server.BuildProjectsResponse{}, apiError(err)
		}
		return answer(p)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "status",
		Description: "The status panel's sources: what CI jobs, threads and other writers have reported, and any source that could not be read.",
		Annotations: readOnlyTool(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, server.StatusResponse, error) {
		var st server.StatusResponse
		if err := c.get(ctx, "/api/status", &st); err != nil {
			return nil, server.StatusResponse{}, apiError(err)
		}
		return answer(st)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "board_link",
		Description: "The board view's link: a page a phone on the tailnet opens to read the Vercel Board slipway serve shows. " +
			"Fails when slipway serve runs without -board-url. Anyone holding the link can read every channel on the board.",
		Annotations: readOnlyTool(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, server.BoardLinkResponse, error) {
		var l server.BoardLinkResponse
		if err := c.get(ctx, "/api/board/link", &l); err != nil {
			return nil, server.BoardLinkResponse{}, apiError(err)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: l.Link}}}, l, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "pin",
		Description: "Pin a build so an upload's pruning never removes it, or unpin it with pinned false. Answers the build.",
		InputSchema: withDefaults[pinIn](map[string]any{"pinned": true}, nil),
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(false), OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in pinIn) (*mcp.CallToolResult, server.BuildInfo, error) {
		if err := checkID(in.ID); err != nil {
			return nil, server.BuildInfo{}, err
		}
		method := http.MethodPost
		if in.Pinned != nil && !*in.Pinned {
			method = http.MethodDelete
		}
		var b server.BuildInfo
		if err := c.send(ctx, method, "/api/builds/"+in.ID+"/pin", &b); err != nil {
			return nil, server.BuildInfo{}, apiError(err)
		}
		return answer(b)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "rekey",
		Description: "Give a build's link, or a project's link, a new key: give id or project, not both. " +
			"The old link stops working at once, on every phone and in every message it was sent in. Answers the new link.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in rekeyIn) (*mcp.CallToolResult, rekeyOut, error) {
		switch {
		case in.ID != "" && in.Project != "":
			return nil, rekeyOut{}, errors.New("give id or project, not both")
		case in.ID != "":
			if err := checkID(in.ID); err != nil {
				return nil, rekeyOut{}, err
			}
			var b server.BuildInfo
			if err := c.send(ctx, http.MethodPost, "/api/builds/"+in.ID+"/rekey", &b); err != nil {
				return nil, rekeyOut{}, apiError(err)
			}
			return answer(rekeyOut{Build: &b})
		case in.Project != "":
			if !builds.ValidProjectName(in.Project) {
				return nil, rekeyOut{}, fmt.Errorf("project %q is not a project name; the projects tool lists them", in.Project)
			}
			var p server.ProjectRekeyResponse
			if err := c.send(ctx, http.MethodPost, "/api/builds/projects/"+in.Project+"/rekey", &p); err != nil {
				return nil, rekeyOut{}, apiError(err)
			}
			return answer(rekeyOut{Project: p.Project, Link: p.Link})
		default:
			return nil, rekeyOut{}, errors.New("give id (a build) or project")
		}
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "delete_build",
		Description: "Delete a build: its app, its log and its links. Pinned builds can be deleted too.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in buildIDIn) (*mcp.CallToolResult, deleteOut, error) {
		if err := checkID(in.ID); err != nil {
			return nil, deleteOut{}, err
		}
		if err := c.send(ctx, http.MethodDelete, "/api/builds/"+in.ID, nil); err != nil {
			return nil, deleteOut{}, apiError(err)
		}
		return answer(deleteOut{ID: in.ID, Deleted: true})
	})
}
