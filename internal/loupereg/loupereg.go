// Package loupereg keeps slipway registered as a loupe extension, so loupe
// passes /api/ext/slipway/... through to slipway's loopback API and lists
// its page. loupe drops a registration after 90 seconds, so it is sent
// again every 30.
package loupereg

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// DefaultInterval is how often registration is renewed.
const DefaultInterval = 30 * time.Second

// Extension is the body of POST /api/extensions. Older loupe builds ignore
// fields they don't know, so Page is always sent.
type Extension struct {
	Name  string `json:"name"`
	URL   string `json:"url"`
	Label string `json:"label"`
	Page  string `json:"page"`
}

// Registrar renews one extension's registration with one loupe.
type Registrar struct {
	// Loupe is loupe's origin, such as https://localhost:18456.
	Loupe string
	// Ext is what is registered.
	Ext Extension
	// Token returns loupe's token. It is called on every attempt, so a
	// rotated token is picked up.
	Token func() (string, error)
	// Interval between attempts. Zero means DefaultInterval.
	Interval time.Duration
	// Client sends the requests. Nil means a client that skips certificate
	// checks for a loopback loupe only, whose certificate is often
	// self-signed or names another host.
	Client *http.Client
	// Logf writes a log line. Nil means log.Printf.
	Logf func(format string, args ...any)

	last string
}

// TokenSource reads loupe's token: LOUPE_TOKEN when it is set and file was
// not chosen explicitly, otherwise file.
func TokenSource(file string, explicit bool) func() (string, error) {
	return func() (string, error) {
		if !explicit {
			if t := strings.TrimSpace(os.Getenv("LOUPE_TOKEN")); t != "" {
				return t, nil
			}
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("loupe token: %w (set LOUPE_TOKEN or --loupe-token-file)", err)
		}
		t := strings.TrimSpace(string(raw))
		if t == "" {
			return "", fmt.Errorf("loupe token: %s is empty", file)
		}
		return t, nil
	}
}

// Run registers now and then every interval until ctx ends. It does not
// unregister; call Unregister after it returns.
func (r *Registrar) Run(ctx context.Context) {
	interval := r.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		err := r.Register(ctx)
		if ctx.Err() != nil {
			// Shutting down: an attempt cut off by that is not a failure.
			return
		}
		r.report(err)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// report logs the outcome when it differs from the last one, so a loupe
// that is down for an hour logs once, not every interval.
func (r *Registrar) report(err error) {
	state := "ok"
	if err != nil {
		state = err.Error()
	}
	if state == r.last {
		return
	}
	first := r.last == ""
	r.last = state
	switch {
	case err != nil:
		r.logf("loupe: registration failed: %v", err)
	case first:
		r.logf("loupe: registered %s at %s", r.Ext.Name, r.Loupe)
	default:
		r.logf("loupe: registered %s at %s again", r.Ext.Name, r.Loupe)
	}
}

// Register sends one registration.
func (r *Registrar) Register(ctx context.Context) error {
	body, err := json.Marshal(r.Ext)
	if err != nil {
		return err
	}
	return r.send(ctx, http.MethodPost, "/api/extensions", body)
}

// Unregister removes the registration, so loupe stops listing a page that
// no longer answers.
func (r *Registrar) Unregister(ctx context.Context) error {
	return r.send(ctx, http.MethodDelete, "/api/extensions?name="+url.QueryEscape(r.Ext.Name), nil)
}

func (r *Registrar) send(ctx context.Context, method, path string, body []byte) error {
	token, err := r.Token()
	if err != nil {
		return err
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(r.Loupe, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: HTTP %d", method, path, resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return nil
}

func (r *Registrar) client() *http.Client {
	if r.Client == nil {
		r.Client = DefaultClient(r.Loupe)
	}
	return r.Client
}

func (r *Registrar) logf(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// DefaultClient is the client for loupe at origin: certificate checks off
// for a loopback loupe only.
func DefaultClient(origin string) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if u, err := url.Parse(origin); err == nil && isLoopback(u.Hostname()) {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &http.Client{Transport: tr, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// CheckOrigin checks origin is an http or https origin loupe can be
// reached at.
func CheckOrigin(origin string) error {
	u, err := url.Parse(origin)
	if err != nil {
		return err
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.Trim(u.Path, "/") != "" {
		return errors.New("want an origin such as https://localhost:18456")
	}
	return nil
}
