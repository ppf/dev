package webpush

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"
)

func TestAuthorization(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const aud, sub = "https://web.push.apple.com", "https://example.com/contact"
	exp := time.Unix(1800000000, 0)
	got, err := Authorization(key, aud, sub, exp)
	if err != nil {
		t.Fatal(err)
	}
	rest, ok := strings.CutPrefix(got, "vapid t=")
	if !ok || strings.Count(got, ", k=") != 1 {
		t.Fatalf("%q: want vapid t=<token>, k=<key>", got)
	}
	token, k, _ := strings.Cut(rest, ", k=")
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("the token has %d parts, want 3", len(parts))
	}
	if h := string(b64(t, parts[0])); h != `{"typ":"JWT","alg":"ES256"}` {
		t.Errorf("header %s", h)
	}
	var claims struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(b64(t, parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Aud != aud || claims.Exp != exp.Unix() || claims.Sub != sub {
		t.Errorf("claims %+v", claims)
	}
	sig := b64(t, parts[2])
	if len(sig) != 64 {
		t.Fatalf("a signature of %d bytes, want 64", len(sig))
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(&key.PublicKey, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("the signature doesn't verify")
	}
	if pub := b64(t, k); len(pub) != 65 || pub[0] != 4 {
		t.Errorf("k is %d bytes, want 65 that start with 4", len(pub))
	}

	if _, err := Authorization(key, "", sub, exp); err == nil {
		t.Error("an empty aud: no error")
	}
	if _, err := Authorization(key, aud, "push@example.com", exp); err == nil {
		t.Error("a sub that is no URL: no error")
	}
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Authorization(p384, aud, sub, exp); err == nil {
		t.Error("a P-384 key: no error")
	}
}
