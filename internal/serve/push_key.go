package serve

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io/fs"
)

const pushKeyFile = "push-key.json"

type pushKey struct {
	Key string `json:"key"`
}

// PushKey gives the key dev signs its notifications with, made on the first call and kept in dir.
// Every subscribed device is tied to it, so a file that can't be read is an error and never replaced.
func PushKey(dir string) (*ecdsa.PrivateKey, error) {
	unlock, err := lock(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var stored pushKey
	switch err := readFile(dir, pushKeyFile, &stored); {
	case errors.Is(err, fs.ErrNotExist):
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		der, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			return nil, err
		}
		if err := writeFile(dir, pushKeyFile, pushKey{base64.StdEncoding.EncodeToString(der)}); err != nil {
			return nil, err
		}
		return key, nil
	case err != nil:
		return nil, err
	}
	// No error below quotes the file's text
	der, err := base64.StdEncoding.DecodeString(stored.Key)
	if err != nil {
		return nil, errors.New(pushKeyFile + ": the key is no base64")
	}
	key, err := x509.ParseECPrivateKey(der)
	if err != nil || key.Curve != elliptic.P256() {
		return nil, errors.New(pushKeyFile + ": no P-256 key")
	}
	return key, nil
}
