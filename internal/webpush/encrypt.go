// Package webpush makes and sends one Web Push message: RFC 8291 encryption, the RFC 8292 (VAPID) header, the request.
package webpush

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"errors"
)

// maxPlain keeps a message under the 4096 bytes a push service takes.
const maxPlain = 3000

// Encrypt gives the aes128gcm body of plain for the device that subscribed with uaPublic and auth (RFC 8291).
// as and salt are the sender's, fresh for each message.
func Encrypt(plain, uaPublic, auth []byte, as *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(auth) != 16 || len(salt) != 16 {
		return nil, errors.New("webpush: the auth secret and the salt are 16 bytes each")
	}
	if len(plain) > maxPlain {
		return nil, errors.New("webpush: the message is too long")
	}
	ua, err := ecdh.P256().NewPublicKey(uaPublic)
	if err != nil {
		return nil, err
	}
	secret, err := as.ECDH(ua)
	if err != nil {
		return nil, err
	}
	asPublic := as.PublicKey().Bytes()
	prkKey, err := hkdf.Extract(sha256.New, secret, auth)
	if err != nil {
		return nil, err
	}
	info := append(append([]byte("WebPush: info\x00"), uaPublic...), asPublic...)
	ikm, err := hkdf.Expand(sha256.New, prkKey, string(info), 32)
	if err != nil {
		return nil, err
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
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
	// One record: the header, then the text with the last-record delimiter
	out := binary.BigEndian.AppendUint32(append([]byte{}, salt...), 4096)
	out = append(append(out, byte(len(asPublic))), asPublic...)
	padded := append(append(make([]byte, 0, len(plain)+1), plain...), 2)
	return gcm.Seal(out, nonce, padded, nil), nil
}
