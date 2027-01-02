// Package notify tells the phone a build job ended: by Web Push to the
// remote build page when it was added to the Home Screen, and by ntfy
// when serve has a topic. Both fire for every job that ran, whoever
// started it: the build page, the loopback API or MCP.
package notify

import (
	"context"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/jobs"
)

// Message is one notification, whichever way it goes.
type Message struct {
	Title string
	Body  string
	// URL is what a tap opens: the job on the remote build page.
	URL string
	// Install is the build's install page, when there is a build.
	Install string
	// Tag is the job's id.
	Tag    string
	Failed bool
	Urgent bool
}

// Config is what a Notifier sends with. Push and Ntfy may each be nil.
type Config struct {
	// Base is the public origin the page and install links are on.
	Base string
	// PageKey answers the remote build page's key.
	PageKey func() (string, error)
	Push    *Push
	Ntfy    *Ntfy
	Logf    func(format string, args ...any)
}

// Notifier sends a Message for each finished job.
type Notifier struct{ cfg Config }

// New returns a Notifier for cfg.
func New(cfg Config) *Notifier {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	return &Notifier{cfg: cfg}
}

// sendTimeout bounds one job's notifications.
const sendTimeout = time.Minute

// JobFinished sends info's notification. A canceled job sends none: who
// canceled it already knows. It is meant to be jobs.Config.OnFinish.
func (n *Notifier) JobFinished(info jobs.Info) {
	if n.cfg.Push == nil && n.cfg.Ntfy == nil {
		return
	}
	m, ok := n.Message(info)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	n.Send(ctx, m)
}

// Send sends m every way serve was set up for.
func (n *Notifier) Send(ctx context.Context, m Message) {
	if n.cfg.Base != "" && n.cfg.Push != nil && n.cfg.Push.Count() > 0 {
		if sent, err := n.cfg.Push.Send(ctx, m, ""); err != nil || sent > 0 {
			n.cfg.Logf("notify: %s: push sent to %d (%v)", m.Tag, sent, err)
		}
	}
	if n.cfg.Ntfy != nil {
		if err := n.cfg.Ntfy.Send(ctx, m); err != nil {
			n.cfg.Logf("notify: %s: ntfy: %v", m.Tag, err)
		} else {
			n.cfg.Logf("notify: %s: ntfy sent", m.Tag)
		}
	}
}

// jobResult is the part of a job's result, the build's upload answer, a
// notification names.
type jobResult struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	BuildNumber string `json:"buildNumber"`
	Branch      string `json:"branch"`
	Key         string `json:"key"`
	Links       struct {
		Page string `json:"page"`
	} `json:"links"`
}

// AppName is what a project's notifications call it: the label or name
// in its .slipway.json, else its directory's name.
func AppName(project string) string {
	cfg, err := builds.LoadRepoConfig(filepath.Join(project, builds.ConfigFile))
	switch {
	case err == nil && cfg.Label != "":
		return cfg.Label
	case err == nil && cfg.Name != "":
		return cfg.Name
	}
	return filepath.Base(project)
}

// PlatformName is how a platform reads in a sentence.
func PlatformName(p string) string {
	switch p {
	case builds.IOS:
		return "iOS"
	case builds.Android:
		return "Android"
	}
	return p
}

// JobURL is the job's page: the remote build page opened on it. build,
// the build's key when there is one, lets the page link the install page
// after serve restarts and forgets the job.
func JobURL(base, pageKey, id, build string) string {
	q := url.Values{"job": {id}}
	if builds.ValidKey(build) {
		q.Set("build", build)
	}
	return base + "/c/" + pageKey + "/?" + q.Encode()
}

// Message is info's notification, or false for a job that sends none.
func (n *Notifier) Message(info jobs.Info) (Message, bool) {
	if info.State != jobs.Succeeded && info.State != jobs.Failed {
		return Message{}, false
	}
	var res jobResult
	if len(info.Result) > 0 {
		_ = json.Unmarshal(info.Result, &res)
	}
	app := res.Name
	if app == "" {
		app = AppName(info.Project)
	}
	ref := info.Ref
	if ref == "" {
		ref = res.Branch
	}
	m := Message{Tag: info.ID, Urgent: true}
	var parts []string
	if info.State == jobs.Succeeded {
		m.Title = app + " is ready to install"
		v := res.Version
		if res.BuildNumber != "" {
			v = strings.TrimSpace(v + " (" + res.BuildNumber + ")")
		}
		parts = append(parts, v, ref, PlatformName(info.Platform))
		if n.cfg.Base != "" {
			m.Install = res.Links.Page
		}
	} else {
		m.Title = app + " build failed"
		m.Failed = true
		first, _, _ := strings.Cut(info.Error, "\n")
		parts = append(parts, ref, PlatformName(info.Platform), first)
	}
	m.Body = clip(join(parts), 240)
	if n.cfg.Base != "" && n.cfg.PageKey != nil {
		if key, err := n.cfg.PageKey(); err == nil {
			m.URL = JobURL(n.cfg.Base, key, info.ID, res.Key)
		} else {
			n.cfg.Logf("notify: page key: %v", err)
		}
	}
	if m.URL == "" {
		m.URL = m.Install
	}
	return m, true
}

func join(parts []string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " · ")
}

// clip cuts s to at most n bytes, on a rune boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "…"
}
