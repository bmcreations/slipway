package notify

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/slipway/internal/builds"
)

// PushHosts are the push services serve sends to: a subscription's
// endpoint must be on one of these hosts or a subdomain of one. The
// endpoint comes from the browser, so without this list anyone holding
// the page key could have serve POST to any URL.
var PushHosts = []string{
	"push.apple.com",            // Safari and iOS home-screen web apps
	"fcm.googleapis.com",        // Chrome and other Chromium browsers
	"jmt17.google.com",          // Chrome Beta, Dev and Canary
	"android.googleapis.com",    // older Chrome subscriptions
	"push.services.mozilla.com", // Firefox
	"notify.windows.com",        // Edge on Windows
}

const (
	// maxSubscriptions bounds what serve keeps; past it the oldest go.
	maxSubscriptions = 32
	// maxEndpoint bounds an endpoint URL.
	maxEndpoint = 1024
	// pushTTL is how long a push service holds a message for a phone
	// that is off: a build result a day old is still worth seeing.
	pushTTL = 24 * time.Hour
)

// Subscription is what a browser's PushManager.subscribe answers, as its
// toJSON() writes it.
type Subscription struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
	Created time.Time `json:"created"`
}

// Push sends Web Push messages to the subscriptions it keeps.
type Push struct {
	dir     string
	subject func() string
	key     *vapidKey
	client  *http.Client
	logf    func(string, ...any)
	// allowed checks an endpoint before anything is sent to it; tests
	// swap it to reach an httptest server.
	allowed func(*url.URL) error
	now     func() time.Time

	mu   sync.Mutex
	subs []Subscription
}

// NewPush loads or makes the VAPID key pair and the subscriptions in dir.
// subject returns the current RFC 8292 contact when a push is sent.
func NewPush(dir string, subject func() string, logf func(string, ...any)) (*Push, error) {
	key, err := loadVAPID(filepath.Join(dir, "vapid.json"))
	if err != nil {
		return nil, err
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	p := &Push{
		dir: dir, subject: subject, key: key, logf: logf, allowed: allowedEndpoint, now: time.Now,
		client: &http.Client{
			Timeout: 30 * time.Second,
			// A push service answers; it does not send serve elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	raw, err := os.ReadFile(p.subsPath())
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(raw, &p.subs); err != nil {
			return nil, fmt.Errorf("%s: %w; remove it to start with no subscriptions", p.subsPath(), err)
		}
	}
	return p, nil
}

func (p *Push) subsPath() string { return filepath.Join(p.dir, "subscriptions.json") }

// PublicKey is the VAPID public key, base64url, for the page's
// applicationServerKey.
func (p *Push) PublicKey() string { return p.key.public }

// allowedEndpoint refuses an endpoint that is not https on port 443 of a
// known push service.
func allowedEndpoint(u *url.URL) error {
	if u.Scheme != "https" || u.User != nil || u.Opaque != "" {
		return errors.New("want an https URL")
	}
	if port := u.Port(); port != "" && port != "443" {
		return fmt.Errorf("port %s: push services answer on 443", port)
	}
	host := strings.ToLower(u.Hostname())
	if net.ParseIP(host) == nil {
		for _, h := range PushHosts {
			if host == h || strings.HasSuffix(host, "."+h) {
				return nil
			}
		}
	}
	return fmt.Errorf("host %s is not a push service serve sends to (%s)", host, strings.Join(PushHosts, ", "))
}

// check validates s as a browser would have made it.
func (p *Push) check(s Subscription) (*url.URL, []byte, []byte, error) {
	if len(s.Endpoint) > maxEndpoint {
		return nil, nil, nil, errors.New("endpoint: too long")
	}
	u, err := url.Parse(s.Endpoint)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("endpoint: %w", err)
	}
	if err := p.allowed(u); err != nil {
		return nil, nil, nil, fmt.Errorf("endpoint: %w", err)
	}
	ua, err := decodeB64(s.Keys.P256dh)
	if err == nil {
		_, err = ecdh.P256().NewPublicKey(ua)
	}
	if err != nil {
		return nil, nil, nil, errors.New("keys.p256dh: want the subscription's P-256 public key, base64url")
	}
	auth, err := decodeB64(s.Keys.Auth)
	if err != nil || len(auth) != 16 {
		return nil, nil, nil, errors.New("keys.auth: want the subscription's 16-byte secret, base64url")
	}
	return u, ua, auth, nil
}

// Subscribe keeps s, replacing any subscription with its endpoint.
func (p *Push) Subscribe(s Subscription) error {
	if _, _, _, err := p.check(s); err != nil {
		return err
	}
	s.Created = p.now().UTC()
	p.mu.Lock()
	defer p.mu.Unlock()
	subs := slices.DeleteFunc(slices.Clone(p.subs), func(o Subscription) bool { return o.Endpoint == s.Endpoint })
	subs = append(subs, s)
	if over := len(subs) - maxSubscriptions; over > 0 {
		subs = subs[over:]
	}
	return p.saveLocked(subs)
}

// Unsubscribe drops the subscription with endpoint. It answers whether
// there was one.
func (p *Push) Unsubscribe(endpoint string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	subs := slices.DeleteFunc(slices.Clone(p.subs), func(o Subscription) bool { return o.Endpoint == endpoint })
	if len(subs) == len(p.subs) {
		return false, nil
	}
	return true, p.saveLocked(subs)
}

// Clear drops every subscription.
func (p *Push) Clear() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.saveLocked(nil)
}

// Subscribed reports whether endpoint is kept.
func (p *Push) Subscribed(endpoint string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.ContainsFunc(p.subs, func(o Subscription) bool { return o.Endpoint == endpoint })
}

// Count is how many subscriptions are kept.
func (p *Push) Count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.subs)
}

func (p *Push) saveLocked(subs []Subscription) error {
	if subs == nil {
		subs = []Subscription{}
	}
	raw, err := json.MarshalIndent(subs, "", "  ")
	if err != nil {
		return err
	}
	if err := builds.WriteFileAtomic(p.subsPath(), append(raw, '\n')); err != nil {
		return err
	}
	p.subs = subs
	return nil
}

// pushPayload is what the service worker reads from a push.
type pushPayload struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	// URL is what a tap opens.
	URL string `json:"url"`
	// Tag groups a job's notifications, so a later one replaces it.
	Tag string `json:"tag,omitempty"`
}

// Send pushes m to every subscription, or only to endpoint when it is
// set. A subscription the push service says is gone (404 or 410) is
// dropped. It answers how many were sent and the first error.
func (p *Push) Send(ctx context.Context, m Message, endpoint string) (int, error) {
	payload, err := json.Marshal(pushPayload{Title: m.Title, Body: m.Body, URL: m.URL, Tag: m.Tag})
	if err != nil {
		return 0, err
	}
	p.mu.Lock()
	subs := slices.Clone(p.subs)
	p.mu.Unlock()
	if endpoint != "" {
		subs = slices.DeleteFunc(subs, func(o Subscription) bool { return o.Endpoint != endpoint })
		if len(subs) == 0 {
			return 0, errors.New("no such subscription")
		}
	}
	sent := 0
	var first error
	for _, s := range subs {
		status, err := p.send(ctx, s, payload, m.Urgent)
		switch {
		case status == http.StatusNotFound || status == http.StatusGone:
			p.logf("push: %s: gone (%d), dropped", hostOf(s.Endpoint), status)
			if _, err := p.Unsubscribe(s.Endpoint); err != nil {
				p.logf("push: drop subscription: %v", err)
			}
		case err != nil:
			p.logf("push: %s: %v", hostOf(s.Endpoint), err)
			if first == nil {
				first = err
			}
		default:
			sent++
		}
	}
	return sent, first
}

func hostOf(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil {
		return u.Host
	}
	return "?"
}

// send posts one encrypted message. It answers the push service's status
// and, for any answer but 2xx, an error that carries its body.
func (p *Push) send(ctx context.Context, s Subscription, payload []byte, urgent bool) (int, error) {
	u, ua, auth, err := p.check(s)
	if err != nil {
		return 0, err
	}
	as, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return 0, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return 0, err
	}
	body, err := encrypt(payload, ua, auth, as, salt)
	if err != nil {
		return 0, err
	}
	subject := p.subject()
	if !strings.HasPrefix(subject, "mailto:") && !strings.HasPrefix(subject, "https://") {
		return 0, fmt.Errorf("push subject %q: want a mailto: or https: URL", subject)
	}
	authz, err := p.key.authorization(u.Scheme+"://"+u.Host, subject, p.now())
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", authz)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", fmt.Sprint(int(pushTTL.Seconds())))
	urgency := "normal"
	if urgent {
		urgency = "high"
	}
	req.Header.Set("Urgency", urgency)
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return resp.StatusCode, nil
}
