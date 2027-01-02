package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/jobs"
	"github.com/bmcreations/slipway/internal/server"
)

const (
	jobQueued    = jobs.Queued
	jobRunning   = jobs.Running
	jobSucceeded = jobs.Succeeded
	jobFailed    = jobs.Failed
	jobCanceled  = jobs.Canceled

	// maxWaitSeconds keeps build_status under the 60 s some clients give a
	// tool call. It is also the most serve's ?wait= takes.
	maxWaitSeconds = server.MaxJobWaitSeconds
	// cancelWaitSeconds covers serve's SIGTERM-to-SIGKILL grace, so
	// build_cancel answers the canceled job.
	cancelWaitSeconds = 12
	// waitSlack is how much longer than its ?wait= a job request may take.
	waitSlack = 15 * time.Second
)

// buildTools are build, build_status and build_cancel: callers of slipway
// serve's job API. The build runs in serve, not in this process, so it
// outlives the session; ending the session only ends the calls in flight.
type buildTools struct {
	api *apiClient
	// earlyWait is how long build waits for an early failure.
	earlyWait time.Duration
	// ended is canceled when the session ends, so a build_status wait
	// returns instead of holding the session open.
	ended context.Context
}

func newBuildTools(api *apiClient, ended context.Context) *buildTools {
	// The job calls wait up to maxWaitSeconds, past apiClient's timeout;
	// each one is bounded by its context instead.
	return &buildTools{
		api:       &apiClient{base: api.base, http: &http.Client{}},
		earlyWait: 3 * time.Second,
		ended:     ended,
	}
}

type buildIn struct {
	Dir           string `json:"dir" jsonschema:"the app repository, an absolute path: its .slipway.json is found from here, as slipway build -C does, and its directory must be one slipway serve was started with -project for"`
	Ref           string `json:"ref,omitempty" jsonschema:"a branch, tag or commit to build in a temporary worktree; empty builds the working tree as it is"`
	Platform      string `json:"platform,omitempty" jsonschema:"ios or android; may be left out when .slipway.json has one recipe"`
	Configuration string `json:"configuration,omitempty" jsonschema:"iOS only: build this Xcode configuration instead of the recipe's, such as Release"`
	Verify        *bool  `json:"verify,omitempty" jsonschema:"after the upload, fetch the install link with no credential, as a phone does"`
}

type jobIn struct {
	Job string `json:"job" jsonschema:"the job the build tool answered"`
}

type jobStatusIn struct {
	Job         string `json:"job" jsonschema:"the job the build tool answered"`
	WaitSeconds *int   `json:"wait_seconds,omitempty" jsonschema:"wait up to this many seconds (0 to 50) for the job to finish"`
}

// jobOut is a job as build, build_status and build_cancel answer it.
type jobOut struct {
	Job            string       `json:"job"`
	State          string       `json:"state" jsonschema:"queued, running, succeeded, failed or canceled"`
	Project        string       `json:"project" jsonschema:"the directory holding the app's .slipway.json"`
	Ref            string       `json:"ref,omitempty"`
	Commit         string       `json:"commit,omitempty" jsonschema:"the commit ref named when the job was made"`
	Platform       string       `json:"platform,omitempty" jsonschema:"the platform asked for; empty when .slipway.json picks it"`
	Started        string       `json:"started,omitempty" jsonschema:"when the build started, RFC 3339; empty while queued"`
	ElapsedSeconds float64      `json:"elapsed_seconds"`
	LogTail        string       `json:"log_tail" jsonschema:"the end of the build's output"`
	Result         *buildResult `json:"result,omitempty" jsonschema:"on success: the uploaded build, its links and the project's link"`
	Error          string       `json:"error,omitempty" jsonschema:"on failure: how the build ended and the log's last lines"`
}

func addBuildTools(s *mcp.Server, b *buildTools) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "build",
		Description: "Build an app repository's iOS or Android app from its .slipway.json as a job in slipway serve, and answer at once with the job; poll it with build_status. " +
			"slipway serve runs slipway build on its Mac, with its own environment, and only for the repositories it was started with -project for. " +
			"A second build of one repository waits in the queue for the first. An upload removes the project's oldest unpinned builds past the server's keep count. " +
			"An early failure (no .slipway.json, a refused repository, a missing recipe) comes back in this call.",
		InputSchema: withDefaults[buildIn](map[string]any{"verify": true}, func(p map[string]*jsonschema.Schema) {
			p["platform"].Enum = []any{builds.IOS, builds.Android}
		}),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in buildIn) (*mcp.CallToolResult, jobOut, error) {
		project, err := projectDir(in.Dir)
		if err != nil {
			return nil, jobOut{}, err
		}
		ctx, cancel := b.session(ctx)
		defer cancel()
		verify := in.Verify == nil || *in.Verify
		var info jobs.Info
		err = b.call(ctx, http.MethodPost, "/api/jobs", jobs.Request{
			Project: project, Ref: in.Ref, Platform: in.Platform,
			Configuration: in.Configuration, Verify: &verify,
		}, &info)
		if err != nil {
			return nil, jobOut{}, jobAPIError(err)
		}
		info, err = b.wait(ctx, http.MethodGet, info.ID, b.earlyWait)
		if err != nil {
			return nil, jobOut{}, err
		}
		res, out, err := answer(toJobOut(info))
		if err == nil && out.State == jobFailed {
			res.IsError = true
		}
		return res, out, err
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "build_status",
		Description: "A build job's state: queued, running, succeeded (result holds the build and its links), failed (error says why) or canceled. " +
			"While the job is queued or running, this waits up to wait_seconds for it to finish before answering.",
		InputSchema: withDefaults[jobStatusIn](map[string]any{"wait_seconds": 30}, func(p map[string]*jsonschema.Schema) {
			p["wait_seconds"].Minimum = new(0.0)
			p["wait_seconds"].Maximum = new(float64(maxWaitSeconds))
		}),
		Annotations: readOnlyTool(),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in jobStatusIn) (*mcp.CallToolResult, jobOut, error) {
		wait := 30
		if in.WaitSeconds != nil {
			wait = min(max(*in.WaitSeconds, 0), maxWaitSeconds)
		}
		ctx, cancel := b.session(ctx)
		defer cancel()
		info, err := b.wait(ctx, http.MethodGet, in.Job, time.Duration(wait)*time.Second)
		if err != nil {
			return nil, jobOut{}, err
		}
		return answer(toJobOut(info))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "build_cancel",
		Description: "Stop a queued or running build job and everything it started, then answer the job. A job that already finished is left as it is.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: new(true), OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in jobIn) (*mcp.CallToolResult, jobOut, error) {
		ctx, cancel := b.session(ctx)
		defer cancel()
		info, err := b.wait(ctx, http.MethodDelete, in.Job, cancelWaitSeconds*time.Second)
		if err != nil {
			return nil, jobOut{}, err
		}
		return answer(toJobOut(info))
	})
}

// projectDir is the directory holding the .slipway.json a build from dir
// reads: the project serve's -project names. serve compares it after
// resolving symlinks, so it is sent as found.
func projectDir(dir string) (string, error) {
	if dir == "" || !filepath.IsAbs(dir) {
		return "", fmt.Errorf("dir %q: want an absolute path to the app repository", dir)
	}
	dir = filepath.Clean(dir)
	if fi, err := os.Stat(dir); err != nil {
		return "", fmt.Errorf("dir %s: %w", dir, err)
	} else if !fi.IsDir() {
		return "", fmt.Errorf("dir %s: not a directory", dir)
	}
	cfg, err := builds.FindRepoConfig(dir)
	if err != nil {
		return "", fmt.Errorf("dir %s: %w", dir, err)
	}
	return filepath.Dir(cfg), nil
}

// session is ctx, also canceled when the session ends.
func (b *buildTools) session(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(b.ended, cancel)
	return ctx, func() { stop(); cancel() }
}

// wait sends method to /api/jobs/{id}, which answers the job once it
// finishes or d passes.
func (b *buildTools) wait(ctx context.Context, method, id string, d time.Duration) (jobs.Info, error) {
	if id == "" {
		return jobs.Info{}, errors.New("job: required, the job the build tool answered")
	}
	path := "/api/jobs/" + url.PathEscape(id) + "?wait=" + strconv.Itoa(int(d/time.Second))
	var info jobs.Info
	err := b.call(ctx, method, path, nil, &info)
	if err != nil && ctx.Err() != nil {
		return info, errors.New("the session ended; the job goes on in slipway serve")
	}
	return info, err
}

func (b *buildTools) call(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, maxWaitSeconds*time.Second+waitSlack)
	defer cancel()
	return apiError(b.api.sendJSON(ctx, method, path, in, out))
}

// jobAPIError explains a 404 from POST /api/jobs: the server answering is
// a slipway serve from before the job API.
func jobAPIError(err error) error {
	var se *statusError
	if errors.As(err, &se) && se.status == http.StatusNotFound {
		return fmt.Errorf("%w\nThis slipway serve has no job API: it predates it. Restart it from this slipway, with -project for each repository it may build", err)
	}
	return err
}

func toJobOut(info jobs.Info) jobOut {
	out := jobOut{
		Job: info.ID, State: info.State, Project: info.Project, Ref: info.Ref, Commit: info.Commit,
		Platform: info.Platform, ElapsedSeconds: info.ElapsedSeconds,
		LogTail: info.LogTail, Error: info.Error,
	}
	if info.Started != nil {
		out.Started = info.Started.Format(time.RFC3339)
	}
	if len(info.Result) > 0 {
		var r buildResult
		if err := json.Unmarshal(info.Result, &r); err == nil {
			out.Result = &r
		} else if out.Error == "" {
			out.Error = "the build's answer did not parse: " + err.Error()
		}
	}
	return out
}
