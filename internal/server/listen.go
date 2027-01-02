package server

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"
)

// HTTPServer is the http.Server both listeners run h on. It sets only a
// header timeout: an upload or an IPA download runs to hundreds of MB, and
// a read or write timeout would cut it off. It also turns off the server's
// own answer to OPTIONS *, so every request reaches h.
func HTTPServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:                      h,
		ReadHeaderTimeout:            10 * time.Second,
		DisableGeneralOptionsHandler: true,
	}
}

// CertFiles serves a certificate and key read in place from two files. It
// reads them again when either file changes, so a renewed certificate is
// picked up without a restart.
type CertFiles struct {
	certPath, keyPath string
	logf              func(string, ...any)

	mu        sync.Mutex
	cert      *tls.Certificate
	certMod   time.Time
	keyMod    time.Time
	lastCheck time.Time
}

// LoadCertFiles reads the pair once, so a bad file fails at startup.
func LoadCertFiles(certPath, keyPath string, logf func(string, ...any)) (*CertFiles, error) {
	c := &CertFiles{certPath: certPath, keyPath: keyPath, logf: logf}
	if err := c.load(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *CertFiles) load() error {
	cs, err := os.Stat(c.certPath)
	if err != nil {
		return fmt.Errorf("--cert: %w", err)
	}
	ks, err := os.Stat(c.keyPath)
	if err != nil {
		return fmt.Errorf("--key: %w", err)
	}
	pair, err := tls.LoadX509KeyPair(c.certPath, c.keyPath)
	if err != nil {
		return fmt.Errorf("--cert and --key: %w", err)
	}
	if pair.Leaf == nil {
		pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			return err
		}
	}
	c.cert, c.certMod, c.keyMod = &pair, cs.ModTime(), ks.ModTime()
	return nil
}

// GetCertificate is for tls.Config. It checks the files at most every few
// seconds and keeps the old pair if a new one fails to load.
func (c *CertFiles) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.lastCheck) < 5*time.Second {
		return c.cert, nil
	}
	c.lastCheck = time.Now()
	cs, cerr := os.Stat(c.certPath)
	ks, kerr := os.Stat(c.keyPath)
	if cerr != nil || kerr != nil || (cs.ModTime().Equal(c.certMod) && ks.ModTime().Equal(c.keyMod)) {
		return c.cert, nil
	}
	if err := c.load(); err != nil {
		// Half-written files, most likely. Retry when they change again.
		c.certMod, c.keyMod = cs.ModTime(), ks.ModTime()
		if c.logf != nil {
			c.logf("tls: keeping the old certificate: %v", err)
		}
	} else if c.logf != nil {
		c.logf("tls: certificate reloaded from %s", c.certPath)
	}
	return c.cert, nil
}

// TLSConfig is the public listener's TLS config.
func (c *CertFiles) TLSConfig() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: c.GetCertificate}
}
