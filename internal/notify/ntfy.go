package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Ntfy publishes to one ntfy topic (https://ntfy.sh or a server of one's
// own) by its HTTP API: a POST to the topic URL whose body is the message
// and whose headers carry the rest.
type Ntfy struct {
	topic  string
	token  string
	client *http.Client
}

// NewNtfy checks topic is an http(s) URL with a topic in its path. token,
// if set, is sent as a bearer token.
func NewNtfy(topic, token string) (*Ntfy, error) {
	u, err := url.Parse(topic)
	if err != nil {
		return nil, fmt.Errorf("ntfy URL %q: %w", topic, err)
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || strings.Trim(u.Path, "/") == "" {
		return nil, fmt.Errorf("ntfy URL %q: want the topic's URL, such as https://ntfy.sh/<topic>", topic)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("ntfy URL %q: want no credentials, query or fragment in it; give a token with -ntfy-token-file", topic)
	}
	if strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("ntfy token: more than one line")
	}
	return &Ntfy{topic: topic, token: token, client: &http.Client{Timeout: 30 * time.Second}}, nil
}

// header encodes v for a header: as it is when ASCII, else as an RFC 2047
// encoded word, which ntfy decodes.
func header(v string) string { return mime.BEncoding.Encode("UTF-8", v) }

// Send publishes m.
func (n *Ntfy) Send(ctx context.Context, m Message) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.topic, strings.NewReader(m.Body))
	if err != nil {
		return err
	}
	h := req.Header
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Title", header(m.Title))
	priority, tag := "default", "white_check_mark"
	if m.Urgent {
		priority = "high"
	}
	if m.Failed {
		tag = "x"
	}
	h.Set("Priority", priority)
	h.Set("Tags", tag)
	if m.URL != "" {
		h.Set("Click", m.URL)
	}
	if m.Install != "" {
		h.Set("Actions", "view, Install, "+m.Install)
	}
	if n.token != "" {
		h.Set("Authorization", "Bearer "+n.token)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("ntfy: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}
