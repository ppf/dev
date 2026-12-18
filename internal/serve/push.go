package serve

import (
	"errors"
	"io/fs"
	"slices"
)

const pushFile = "push.json"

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

// SetPushSub stores sub in place of any other of the same device.
func SetPushSub(dir string, sub PushSub) error {
	if sub.PairID == "" {
		return errors.New("a push subscription needs its device")
	}
	unlock, err := lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	subs, err := PushSubs(dir)
	if err != nil {
		return err
	}
	subs = slices.DeleteFunc(subs, func(s PushSub) bool { return s.PairID == sub.PairID })
	return writeFile(dir, pushFile, append(subs, sub))
}

// DropPushSub removes the subscription of the device pairID, if it has one.
func DropPushSub(dir, pairID string) error {
	unlock, err := lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	subs, err := PushSubs(dir)
	if err != nil {
		return err
	}
	kept := slices.DeleteFunc(slices.Clone(subs), func(s PushSub) bool { return s.PairID == pairID })
	if len(kept) == len(subs) {
		return nil
	}
	return writeFile(dir, pushFile, kept)
}
