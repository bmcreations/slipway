package notify

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// unspace drops the whitespace RFC 8291 wraps its base64url values with.
func unspace(s string) string { return strings.Join(strings.Fields(s), "") }

func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := decodeB64(unspace(s))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// decrypt is the browser's side of RFC 8291, for checking what encrypt
// and send produce.
func decrypt(body []byte, ua *ecdh.PrivateKey, auth []byte) ([]byte, error) {
	if len(body) < 21 {
		return nil, errors.New("short body")
	}
	salt, rs, idlen := body[:16], binary.BigEndian.Uint32(body[16:20]), int(body[20])
	if rs != recordSize || len(body) < 21+idlen {
		return nil, errors.New("bad header")
	}
	asPub, err := ecdh.P256().NewPublicKey(body[21 : 21+idlen])
	if err != nil {
		return nil, err
	}
	secret, err := ua.ECDH(asPub)
	if err != nil {
		return nil, err
	}
	keyInfo := "WebPush: info\x00" + string(ua.PublicKey().Bytes()) + string(asPub.Bytes())
	ikm, _ := hkdf.Key(sha256.New, secret, auth, keyInfo, 32)
	cek, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, nonce, body[21+idlen:], nil)
	if err != nil {
		return nil, err
	}
	plain = bytes.TrimRight(plain, "\x00")
	if len(plain) == 0 || plain[len(plain)-1] != 0x02 {
		return nil, errors.New("no last-record delimiter")
	}
	return plain[:len(plain)-1], nil
}

// The example in RFC 8291 section 5 and appendix A, copied from the RFC.
func TestEncryptMatchesRFC8291(t *testing.T) {
	plaintext := mustB64(t, "V2hlbiBJIGdyb3cgdXAsIEkgd2FudCB0byBiZSBhIHdhdGVybWVsb24")
	asPriv := mustB64(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw")
	asPub := mustB64(t, `BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIg
		Dll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8`)
	uaPub := mustB64(t, `BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-
		JvLexhqUzORcx aOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4`)
	uaPriv := mustB64(t, "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94")
	salt := mustB64(t, "DGv6ra1nlYgDCS1FRnbzlw")
	auth := mustB64(t, "BTBZMqHH6r4Tts7J_aSIgg")
	want := mustB64(t, `DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml
		mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT
		pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN`)

	as, err := ecdh.P256().NewPrivateKey(asPriv)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(as.PublicKey().Bytes(), asPub) {
		t.Fatal("the RFC's sender keys don't match")
	}
	got, err := encrypt(plaintext, uaPub, auth, as, salt)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("encrypt:\n got %s\nwant %s", b64.EncodeToString(got), b64.EncodeToString(want))
	}
	// The RFC's request says Content-Length: 145, but its body is 144
	// octets: an 86-octet header, 41 of plaintext, the delimiter and a
	// 16-octet tag.
	if len(got) != 86+41+1+16 {
		t.Errorf("length %d, want 144", len(got))
	}
	ua, err := ecdh.P256().NewPrivateKey(uaPriv)
	if err != nil {
		t.Fatal(err)
	}
	back, err := decrypt(got, ua, auth)
	if err != nil || string(back) != "When I grow up, I want to be a watermelon" {
		t.Errorf("decrypt: %q %v", back, err)
	}
}

func TestEncryptRefusesWhatPushCannotCarry(t *testing.T) {
	ua, _ := ecdh.P256().GenerateKey(nil)
	as, _ := ecdh.P256().GenerateKey(nil)
	auth := make([]byte, 16)
	salt := make([]byte, 16)
	if _, err := encrypt(make([]byte, maxPayload), ua.PublicKey().Bytes(), auth, as, salt); err != nil {
		t.Errorf("a message of maxPayload: %v", err)
	}
	if _, err := encrypt(make([]byte, maxPayload+1), ua.PublicKey().Bytes(), auth, as, salt); err == nil {
		t.Error("a message past maxPayload was encrypted")
	}
	if _, err := encrypt([]byte("x"), []byte("not a point"), auth, as, salt); err == nil {
		t.Error("a bad subscription key was used")
	}
	if _, err := encrypt([]byte("x"), ua.PublicKey().Bytes(), auth[:8], as, salt); err == nil {
		t.Error("a short auth secret was used")
	}
	// One record of maxPayload fills a push service's 4096-octet limit.
	body, _ := encrypt(make([]byte, maxPayload), ua.PublicKey().Bytes(), auth, as, salt)
	if len(body) != 4096 {
		t.Errorf("a full message is %d octets, want 4096", len(body))
	}
}

// checkVAPID checks an Authorization header as a push service would and
// answers its claims.
func checkVAPID(t *testing.T, header string) (claims struct {
	Aud string `json:"aud"`
	Exp int64  `json:"exp"`
	Sub string `json:"sub"`
}, key []byte) {
	t.Helper()
	rest, ok := strings.CutPrefix(header, "vapid ")
	if !ok {
		t.Fatalf("Authorization %q: want the vapid scheme", header)
	}
	var tok, k string
	for _, p := range strings.Split(rest, ",") {
		name, val, _ := strings.Cut(strings.TrimSpace(p), "=")
		switch name {
		case "t":
			tok = val
		case "k":
			k = val
		}
	}
	key, err := decodeB64(k)
	if err != nil || len(key) != 65 {
		t.Fatalf("k=%q: want an uncompressed P-256 point", k)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("t=%q: not a JWT", tok)
	}
	head, _ := decodeB64(parts[0])
	var h struct{ Typ, Alg string }
	if json.Unmarshal(head, &h) != nil || h.Alg != "ES256" || h.Typ != "JWT" {
		t.Errorf("JWT header %s", head)
	}
	sig, _ := decodeB64(parts[2])
	if len(sig) != 64 {
		t.Fatalf("signature of %d bytes: ES256 in a JWT is raw r||s, 64 bytes, not DER", len(sig))
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), key)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(pub, digest[:], r, s) {
		t.Fatal("the JWT's signature does not verify against k=")
	}
	body, _ := decodeB64(parts[1])
	if err := json.Unmarshal(body, &claims); err != nil {
		t.Fatal(err)
	}
	return claims, key
}

func TestVAPIDToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push", "vapid.json")
	k, err := loadVAPID(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	h, err := k.authorization("https://web.push.apple.com", "mailto:builds@example.com", now)
	if err != nil {
		t.Fatal(err)
	}
	claims, key := checkVAPID(t, h)
	if claims.Aud != "https://web.push.apple.com" || claims.Sub != "mailto:builds@example.com" {
		t.Errorf("claims %+v", claims)
	}
	if d := time.Unix(claims.Exp, 0).Sub(now); d <= 0 || d > 24*time.Hour {
		t.Errorf("exp is %v from now; RFC 8292 allows at most 24h", d)
	}
	if b64.EncodeToString(key) != k.public {
		t.Error("k= is not the public key")
	}

	// The key pair is kept: a new one would end every subscription.
	again, err := loadVAPID(path)
	if err != nil || again.public != k.public {
		t.Errorf("reloaded key %v %v", again, err)
	}
}
