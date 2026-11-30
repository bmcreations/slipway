package notify

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/bmcreations/slipway/internal/builds"
)

// Web Push, written against the RFCs rather than taken from a library:
// RFC 8291 encrypts the message for the browser (aes128gcm, RFC 8188), and
// RFC 8292 (VAPID) signs a JWT that tells the push service which server is
// sending. Both are small, fixed computations on crypto/ecdh, crypto/ecdsa,
// crypto/hkdf and crypto/aes, so there is no dependency to keep current.

// recordSize is the aes128gcm record size the header announces. A push
// message is one record, so it bounds the message too.
const recordSize = 4096

// maxPayload bounds a message's plaintext: one record (4096 octets) less
// the 86-octet header, the padding delimiter and the 16-octet GCM tag
// leaves 3993, and push services take at most 4096 octets of body.
const maxPayload = recordSize - 86 - 1 - 16

var b64 = base64.RawURLEncoding

// decodeB64 reads base64url with or without padding, as browsers and
// push libraries write it either way.
func decodeB64(s string) ([]byte, error) {
	return b64.DecodeString(strings.TrimRight(s, "="))
}

// encrypt is RFC 8291's encoding of plaintext for a browser whose
// subscription has public key uaPublic and secret auth. as is the
// sender's one-time key and salt 16 random octets: both are arguments so
// the RFC's example can be checked; send makes fresh ones every time.
func encrypt(plaintext, uaPublic, auth []byte, as *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(plaintext) > maxPayload {
		return nil, fmt.Errorf("message of %d bytes: push takes at most %d", len(plaintext), maxPayload)
	}
	if len(auth) != 16 {
		return nil, fmt.Errorf("auth secret of %d bytes, want 16", len(auth))
	}
	if len(salt) != 16 {
		return nil, fmt.Errorf("salt of %d bytes, want 16", len(salt))
	}
	ua, err := ecdh.P256().NewPublicKey(uaPublic)
	if err != nil {
		return nil, fmt.Errorf("subscription key: %w", err)
	}
	secret, err := as.ECDH(ua)
	if err != nil {
		return nil, err
	}
	asPublic := as.PublicKey().Bytes()
	// RFC 8291 section 3.4: "WebPush: info" || 0x00 || ua_public || as_public.
	keyInfo := "WebPush: info\x00" + string(uaPublic) + string(asPublic)
	ikm, err := hkdf.Key(sha256.New, secret, auth, keyInfo, 32)
	if err != nil {
		return nil, err
	}
	// RFC 8188 section 2.2 and 2.3.
	cek, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	// One record, so it is the last: the delimiter is 0x02 and no padding
	// follows.
	record := append(append([]byte{}, plaintext...), 0x02)
	var out bytes.Buffer
	out.Write(salt)
	_ = binary.Write(&out, binary.BigEndian, uint32(recordSize))
	out.WriteByte(byte(len(asPublic)))
	out.Write(asPublic)
	out.Write(gcm.Seal(nil, nonce, record, nil))
	return out.Bytes(), nil
}

// vapidKey is the server's VAPID key pair, made on first start and kept.
type vapidKey struct {
	priv *ecdsa.PrivateKey
	// public is the uncompressed point, base64url: the page subscribes
	// with it as applicationServerKey, and k= in each request carries it.
	public string
}

// vapidFile is how a vapidKey is kept on disk.
type vapidFile struct {
	PublicKey  string `json:"publicKey"`
	PrivateKey string `json:"privateKey"`
}

// loadVAPID reads the key pair at path, making and keeping one if there
// is none. A browser's subscription is bound to the public key, so a new
// key pair ends every subscription.
func loadVAPID(path string) (*vapidKey, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		pub, err := priv.PublicKey.Bytes()
		if err != nil {
			return nil, err
		}
		d, err := priv.Bytes()
		if err != nil {
			return nil, err
		}
		f := vapidFile{PublicKey: b64.EncodeToString(pub), PrivateKey: b64.EncodeToString(d)}
		out, _ := json.MarshalIndent(f, "", "  ")
		if err := builds.WriteFileAtomic(path, append(out, '\n')); err != nil {
			return nil, err
		}
		return &vapidKey{priv: priv, public: f.PublicKey}, nil
	}
	if err != nil {
		return nil, err
	}
	var f vapidFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("%s: %w; remove it and slipway makes a new key pair, which ends every push subscription", path, err)
	}
	d, err := decodeB64(f.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("%s: private key: %w", path, err)
	}
	priv, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), d)
	if err != nil {
		return nil, fmt.Errorf("%s: private key: %w", path, err)
	}
	pub, err := priv.PublicKey.Bytes()
	if err != nil {
		return nil, err
	}
	return &vapidKey{priv: priv, public: b64.EncodeToString(pub)}, nil
}

// vapidTTL is how long one VAPID token is good for. RFC 8292 allows up to
// 24 hours; a token is made per message, so this only needs to outlast
// the request.
const vapidTTL = 12 * time.Hour

// token is RFC 8292's JWT for a push service at audience (its origin):
// ES256, signed with the VAPID key, the signature as raw r||s.
func (k *vapidKey) token(audience, subject string, now time.Time) (string, error) {
	header := b64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`))
	claims, err := json.Marshal(struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}{audience, now.Add(vapidTTL).Unix(), subject})
	if err != nil {
		return "", err
	}
	input := header + "." + b64.EncodeToString(claims)
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, k.priv, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + b64.EncodeToString(sig), nil
}

// authorization is the Authorization header for a push service at
// audience.
func (k *vapidKey) authorization(audience, subject string, now time.Time) (string, error) {
	t, err := k.token(audience, subject, now)
	if err != nil {
		return "", err
	}
	return "vapid t=" + t + ", k=" + k.public, nil
}
