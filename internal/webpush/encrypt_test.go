package webpush

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"testing"
)

func b64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The values of RFC 8291 section 5.
const (
	rfcPlain   = "When I grow up, I want to be a watermelon"
	rfcAS      = "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"
	rfcUA      = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	rfcAuth    = "BTBZMqHH6r4Tts7J_aSIgg"
	rfcSalt    = "DGv6ra1nlYgDCS1FRnbzlw"
	rfcMessage = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
)

func rfcKey(t *testing.T) *ecdh.PrivateKey {
	t.Helper()
	as, err := ecdh.P256().NewPrivateKey(b64(t, rfcAS))
	if err != nil {
		t.Fatal(err)
	}
	return as
}

func TestEncryptRFC8291(t *testing.T) {
	got, err := Encrypt([]byte(rfcPlain), b64(t, rfcUA), b64(t, rfcAuth), rfcKey(t), b64(t, rfcSalt))
	if err != nil {
		t.Fatal(err)
	}
	if want := b64(t, rfcMessage); !bytes.Equal(got, want) {
		t.Errorf("got %s\nwant %s", base64.RawURLEncoding.EncodeToString(got), rfcMessage)
	}
}

func TestEncryptRefuses(t *testing.T) {
	ua, auth, salt := b64(t, rfcUA), b64(t, rfcAuth), b64(t, rfcSalt)
	for name, call := range map[string]func() ([]byte, error){
		"auth of 15 bytes":       func() ([]byte, error) { return Encrypt([]byte("x"), ua, auth[:15], rfcKey(t), salt) },
		"salt of 15 bytes":       func() ([]byte, error) { return Encrypt([]byte("x"), ua, auth, rfcKey(t), salt[:15]) },
		"device key of 64 bytes": func() ([]byte, error) { return Encrypt([]byte("x"), ua[:64], auth, rfcKey(t), salt) },
		"plain of 3001 bytes":    func() ([]byte, error) { return Encrypt(make([]byte, 3001), ua, auth, rfcKey(t), salt) },
	} {
		if _, err := call(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
