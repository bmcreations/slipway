package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bmcreations/slipway/internal/loupereg"
	"github.com/bmcreations/slipway/internal/server"
)

const (
	off          = "Install links are off: "
	noTLS        = off + "loupe is running without TLS. Start it with a Tailscale certificate."
	wrongDNS     = off + "loupe's certificate isn't for a ts.net name. iOS won't install from it."
	relativePath = off + "loupe was started with a relative certificate path. Use an absolute one."
	noAddress    = off + "this Mac has no Tailscale address."
)

// A failed read gives no new configuration. An invalid response or an
// explicit TLS change must instead take the old listener down.
type transientRead struct{ error }

func loupePaths(ctx context.Context, client *http.Client, origin, token string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(origin, "/")+"/api/config", nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := client.Do(req)
	if err != nil {
		return "", "", transientRead{err}
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", "", transientRead{fmt.Errorf("loupe config HTTP %d", res.StatusCode)}
	}
	var config struct {
		Fields []struct {
			Name  string
			Value json.RawMessage
		}
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", "", transientRead{err}
	}
	if err := json.Unmarshal(body, &config); err != nil {
		return "", "", err
	}
	var cert, key string
	for _, f := range config.Fields {
		var dest *string
		switch f.Name {
		case "tlsCert":
			dest = &cert
		case "tlsKey":
			dest = &key
		default:
			continue
		}
		if err := json.Unmarshal(f.Value, dest); err != nil {
			return "", "", fmt.Errorf("invalid %s: %w", f.Name, err)
		}
	}
	return cert, key, nil
}

var tsName = regexp.MustCompile(`^([a-z0-9][a-z0-9-]*\.)+ts\.net$`)

func tailnetName(leaf *x509.Certificate, path string) (string, error) {
	now := time.Now()
	if now.Before(leaf.NotBefore) {
		return "", fmt.Errorf("%s%s: certificate is not yet valid", off, path)
	}
	if !now.Before(leaf.NotAfter) {
		return "", fmt.Errorf("%s%s: certificate expired", off, path)
	}
	for _, name := range leaf.DNSNames {
		name = strings.ToLower(strings.TrimSuffix(name, "."))
		if tsName.MatchString(name) {
			return name, nil
		}
	}
	return "", errors.New(wrongDNS)
}

func publicCert(cert, key string) (string, *tls.Config, error) {
	if cert == "" || key == "" {
		return "", nil, errors.New(noTLS)
	}
	if !filepath.IsAbs(cert) || !filepath.IsAbs(key) {
		return "", nil, errors.New(relativePath)
	}
	files, err := server.LoadCertFiles(cert, key, nil)
	if err != nil {
		err = fmt.Errorf("%s%s and %s: %w", off, cert, key, err)
		// Renewal may replace the two readable files in separate steps.
		if !errors.As(err, new(*os.PathError)) {
			err = transientRead{err}
		}
		return "", nil, err
	}
	pair, _ := files.GetCertificate(nil)
	name, err := tailnetName(pair.Leaf, cert)
	if err != nil {
		return "", nil, err
	}
	cfg := files.TLSConfig()
	cfg.GetCertificate = func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		pair, err := files.GetCertificate(hello)
		if err != nil {
			return nil, err
		}
		got, err := tailnetName(pair.Leaf, cert)
		if err != nil {
			return nil, err
		}
		if got != name {
			return nil, errors.New("certificate name changed")
		}
		return pair, nil
	}
	return name, cfg, nil
}

func localTailnet(addrs []net.Addr) (string, error) {
	v4 := netip.MustParsePrefix("100.64.0.0/10")
	v6 := netip.MustParsePrefix("fd7a:115c:a1e0::/48")
	var fallback string
	for _, addr := range addrs {
		p, err := netip.ParsePrefix(addr.String())
		if err != nil {
			continue
		}
		ip := p.Addr()
		if v4.Contains(ip) {
			return ip.String(), nil
		}
		if v6.Contains(ip) {
			fallback = ip.String()
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", errors.New(noAddress)
}

func bindError(port int, err error) error {
	if errors.Is(err, syscall.EADDRINUSE) {
		return fmt.Errorf("%sport %d is in use. Set `publicPort` in config.json.", off, port)
	}
	return fmt.Errorf("%s%w", off, err)
}

type publicListener struct {
	srv                   *server.Server
	http                  *http.Server
	addr, cert, key, base string
	stopped               chan error
	addrs                 func() ([]net.Addr, error)
}

func (p *publicListener) close() {
	if p.http != nil {
		p.http.Close()
		p.http = nil
		p.stopped = nil
	}
}

func (p *publicListener) refresh(ctx context.Context, client *http.Client, origin, token string, port int) error {
	cert, key, err := loupePaths(ctx, client, origin, token)
	var name string
	var cfg *tls.Config
	if err != nil {
		err = fmt.Errorf("%sread loupe config: %w", off, err)
	} else {
		name, cfg, err = publicCert(cert, key)
		if err != nil && (cert != p.cert || key != p.key) {
			return err
		}
	}
	if err != nil && (p.http == nil || !errors.As(err, new(transientRead))) {
		return err
	}
	addrs, addrErr := p.addrs()
	if addrErr != nil {
		return errors.New(noAddress)
	}
	host, addrErr := localTailnet(addrs)
	if addrErr != nil {
		return addrErr
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	if err != nil {
		if p.addr != addr {
			return err
		}
		// Ask the live loader. It checks the served leaf's dates and name
		// even if the latest on-disk pair hasn't loaded yet.
		_, liveErr := p.http.TLSConfig.GetCertificate(nil)
		return liveErr
	}
	base := "https://" + net.JoinHostPort(name, strconv.Itoa(port))
	if p.http != nil && p.addr == addr && p.cert == cert && p.key == key && p.base == base {
		return nil
	}
	p.close()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return bindError(port, err)
	}
	h := server.HTTPServer(p.srv.OpenHandler())
	h.TLSConfig = cfg
	stopped := make(chan error, 1)
	p.http, p.stopped, p.addr, p.cert, p.key, p.base = h, stopped, addr, cert, key, base
	go func() { stopped <- h.ServeTLS(ln, "", "") }()
	p.srv.SetPublic(base, "")
	return nil
}

func runPublic(ctx context.Context, s *server.Server, origin, token string, port int) {
	client := loupereg.DefaultClient(origin)
	defer client.CloseIdleConnections()
	p := publicListener{srv: s, addrs: net.InterfaceAddrs}
	defer p.close()
	for {
		if err := p.refresh(ctx, client, origin, token, port); err != nil && ctx.Err() == nil {
			p.close()
			s.SetPublic("", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryInterval):
		case err := <-p.stopped:
			p.close()
			s.SetPublic("", off+err.Error())
		}
	}
}
