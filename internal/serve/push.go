package serve

import (
	"crypto/ecdh"
	"encoding/base64"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"github.com/ppf/dev/internal/webpush"
)

const (
	pushFile = "push.json"
	// pushOnFile is there once the user turned notifications on: they are off by default.
	pushOnFile = "push.on"
)

// ErrPushTaken refuses a push address that another device already holds.
var ErrPushTaken = errors.New("another device already holds this push address")

// ErrPushUnpaired refuses a subscription of a pairing that ended, or lost /manager, while its request was read.
var ErrPushUnpaired = errors.New("this device is no longer paired for /manager")

// PushSub is where one paired device takes its notifications: the push service's address and the device's two keys.
type PushSub struct {
	PairID   string `json:"pair_id"`
	Endpoint string `json:"endpoint"`
	P256dh   string `json:"p256dh"`
	Auth     string `json:"auth"`
	// Origin is the page's own address when the device subscribed: the server doesn't know its name
	Origin string `json:"origin"`
}

// PushSubs reads the subscriptions of dir; none when the file isn't there.
func PushSubs(dir string) ([]PushSub, error) {
	var subs []PushSub
	if err := readFile(dir, pushFile, &subs); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return subs, nil
}

// SetPushSub stores sub in place of any other of the same device; ErrPushTaken when another device has its address,
// ErrPushUnpaired when the device isn't paired for /manager now.
func SetPushSub(dir string, sub PushSub) error {
	if sub.PairID == "" {
		return errors.New("a push subscription needs its device")
	}
	unlock, err := lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	// Under the lock: a pairing dropped since the guard's check would leave an entry that holds the address for good
	sessions, err := readSessions(dir)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(sessions, func(s session) bool { return s.PairID == sub.PairID && sessionHasScope(s, ScopeManager) }) {
		return ErrPushUnpaired
	}
	subs, err := PushSubs(dir)
	if err != nil {
		return err
	}
	subs = slices.DeleteFunc(subs, func(s PushSub) bool { return s.PairID == sub.PairID })
	if slices.ContainsFunc(subs, func(s PushSub) bool { return s.Endpoint == sub.Endpoint }) {
		return ErrPushTaken
	}
	return writeFile(dir, pushFile, append(subs, sub))
}

// DropPushSub removes the subscription of the device pairID, if it has one.
func DropPushSub(dir, pairID string) error {
	return dropPushSubs(dir, func(s PushSub) bool { return s.PairID == pairID })
}

// DropPushGone removes sub as the push service refused it, unless its device subscribed anew since.
func DropPushGone(dir string, sub PushSub) error {
	return dropPushSubs(dir, func(s PushSub) bool { return s == sub })
}

func dropPushSubs(dir string, drop func(PushSub) bool) error {
	unlock, err := lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	return dropPushSubsLocked(dir, drop)
}

// dropPushSubsLocked removes the subscriptions drop names, under dir's lock, and writes only when there was one.
func dropPushSubsLocked(dir string, drop func(PushSub) bool) error {
	subs, err := PushSubs(dir)
	if err != nil {
		return err
	}
	kept := slices.DeleteFunc(slices.Clone(subs), drop)
	if len(kept) == len(subs) {
		return nil
	}
	return writeFile(dir, pushFile, kept)
}

// PushTarget is a subscription and the name of the paired device that holds it.
type PushTarget struct {
	PushSub
	Device string
}

// PushTargets is the subscriptions of the devices paired now: one whose pairing was replaced or dropped gets nothing.
func PushTargets(dir string) ([]PushTarget, error) {
	subs, err := PushSubs(dir)
	if err != nil {
		return nil, err
	}
	sessions, err := readSessions(dir)
	if err != nil {
		return nil, err
	}
	var out []PushTarget
	for _, sub := range subs {
		if i := slices.IndexFunc(sessions, func(s session) bool { return s.PairID == sub.PairID }); i >= 0 {
			out = append(out, PushTarget{PushSub: sub, Device: sessions[i].Device})
		}
	}
	return out, nil
}

// PushOn is whether the user turned phone notifications on.
func PushOn(dir string) (bool, error) {
	_, err := os.Stat(filepath.Join(dir, pushOnFile))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// PushSwitch turns phone notifications on or off; the subscriptions stay.
func PushSwitch(dir string, on bool) error {
	path := filepath.Join(dir, pushOnFile)
	if on {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		return os.WriteFile(path, nil, 0o600)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// pushDevice is the paired device of r and whether notifications are on; ok false: it answered. Only a read takes a test
// server's device, which is no one's phone.
func (cfg Config) pushDevice(w http.ResponseWriter, r *http.Request) (pairID string, on, ok bool) {
	device := pairedDevice(r)
	if device == nil || device.ID == "" || device.Test && r.Method != http.MethodGet {
		writeError(w, http.StatusForbidden, "only a paired device takes notifications")
		return "", false, false
	}
	on, err := PushOn(cfg.PushDir)
	if err != nil {
		pushFailed(w, err)
		return "", false, false
	}
	return device.ID, on, true
}

// pushFailed logs err, which names no address and no key, and answers without it.
func pushFailed(w http.ResponseWriter, err error) {
	log.Printf("dev serve: push: %v", err)
	writeError(w, http.StatusInternalServerError, "not done: see dev serve's output")
}

// pushOff answers a call that changes something while notifications are off as if the route didn't exist.
func pushOff(w http.ResponseWriter) { writeError(w, http.StatusNotFound, "not found") }

func (cfg Config) pushState(w http.ResponseWriter, r *http.Request) {
	pairID, on, ok := cfg.pushDevice(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !on {
		writeJSON(w, http.StatusOK, map[string]any{"on": false})
		return
	}
	key, err := PushKey(cfg.PushDir)
	if err != nil {
		pushFailed(w, err)
		return
	}
	pub, err := key.PublicKey.ECDH()
	if err != nil {
		pushFailed(w, err)
		return
	}
	subs, err := PushSubs(cfg.PushDir)
	if err != nil {
		pushFailed(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"on": true, "key": base64.RawURLEncoding.EncodeToString(pub.Bytes()),
		"subscribed": slices.ContainsFunc(subs, func(s PushSub) bool { return s.PairID == pairID })})
}

func (cfg Config) pushSubscribe(w http.ResponseWriter, r *http.Request) {
	pairID, on, ok := cfg.pushDevice(w, r)
	if !ok {
		return
	}
	if !on {
		pushOff(w)
		return
	}
	var req struct {
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256dh string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
	}
	// SameOrigin checked the Origin a browser sent; a call without one has no address for a tap to open
	origin := r.Header.Get("Origin")
	if !decode(w, r, &req, func() string {
		endpoint, err := webpush.Endpoint(req.Endpoint)
		if err != nil {
			return "notifications go only to Apple's push service"
		}
		req.Endpoint = endpoint
		p256dh, err := base64.RawURLEncoding.DecodeString(req.Keys.P256dh)
		if err == nil {
			_, err = ecdh.P256().NewPublicKey(p256dh)
		}
		if auth, aerr := base64.RawURLEncoding.DecodeString(req.Keys.Auth); err != nil || len(p256dh) != 65 || aerr != nil || len(auth) != 16 {
			return "the subscription's keys aren't a browser's"
		}
		if origin == "" {
			return "subscribe from the page"
		}
		return ""
	}) {
		return
	}
	err := SetPushSub(cfg.PushDir, PushSub{PairID: pairID, Endpoint: req.Endpoint, P256dh: req.Keys.P256dh, Auth: req.Keys.Auth, Origin: origin})
	switch {
	case errors.Is(err, ErrPushTaken):
		err = Refused{Code: http.StatusConflict, Err: err}
	case errors.Is(err, ErrPushUnpaired):
		err = Refused{Code: http.StatusForbidden, Err: err}
	}
	act(w, err)
}

func (cfg Config) pushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	pairID, on, ok := cfg.pushDevice(w, r)
	if !ok {
		return
	}
	if !on {
		pushOff(w)
		return
	}
	act(w, DropPushSub(cfg.PushDir, pairID))
}
