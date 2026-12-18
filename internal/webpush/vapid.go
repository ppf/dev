package webpush

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Authorization gives the VAPID header value (RFC 8292) that lets key send to the push service aud until exp.
// sub is the sender's contact, which the push service sees: a mailto: or https: URL.
func Authorization(key *ecdsa.PrivateKey, aud, sub string, exp time.Time) (string, error) {
	if key.Curve != elliptic.P256() {
		return "", errors.New("webpush: the VAPID key must be on P-256")
	}
	if aud == "" || !strings.HasPrefix(sub, "mailto:") && !strings.HasPrefix(sub, "https://") {
		return "", errors.New("webpush: VAPID needs an audience and a mailto: or https:// contact")
	}
	claims, err := json.Marshal(struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}{aud, exp.Unix(), sub})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signed := enc.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signed))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return "", err
	}
	// ES256 wants R and S as 32 bytes each, not ASN.1
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	pub, err := key.PublicKey.ECDH()
	if err != nil {
		return "", err
	}
	return "vapid t=" + signed + "." + enc.EncodeToString(sig) + ", k=" + enc.EncodeToString(pub.Bytes()), nil
}
