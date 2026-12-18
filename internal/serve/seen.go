package serve

import (
	"log"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"
)

const (
	seenFile = "seen.json"
	// AnswerSeenFor is how long after a device with the right to answer showed its cookie on a listener dev takes it to
	// reach that listener still (Answering).
	AnswerSeenFor = 24 * time.Hour
	// seenEvery is how often at most one device's sighting on one listener is written again.
	seenEvery = time.Minute
)

// sighting is when the pairing PairID last showed its cookie on the listener Addr.
type sighting struct {
	PairID string `json:"pair_id"`
	Addr   string `json:"addr"`
	At     int64  `json:"at"`
}

// saw records that sess, a pairing with the right to answer permission prompts, showed its cookie on the listener r
// came in on: no bearer token, which presses no button, and no LAN listener, which takes no answer. A failure is
// logged: the request goes on, and dev has the prompt asked as without a page.
func (a *Auth) saw(r *http.Request, sess session) {
	local, _ := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if local == nil || sess.PairID == "" || a.BindKind == LAN || !slices.Contains(sess.Scopes, ScopeAnswers) ||
		strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		return
	}
	ap := local.AddrPort()
	addr, now := netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()).String(), a.Now().Unix()
	fresh := func(seen []sighting) bool {
		return slices.ContainsFunc(seen, func(s sighting) bool {
			return s.PairID == sess.PairID && s.Addr == addr && now-s.At < int64(seenEvery.Seconds()) && s.At <= now
		})
	}
	// Without the lock first: writeFile replaces it by a rename
	if seen, err := readSeen(a.Dir); err == nil && fresh(seen) {
		return
	}
	unlock, err := lock(a.Dir)
	if err != nil {
		log.Printf("dev serve: sighting not recorded: %v", err)
		return
	}
	defer unlock()
	seen, err := readSeen(a.Dir)
	if err != nil {
		log.Printf("dev serve: sighting not recorded: %v", err)
		return
	}
	if fresh(seen) {
		return
	}
	seen = slices.DeleteFunc(seen, func(s sighting) bool {
		return s.PairID == sess.PairID && s.Addr == addr || now-s.At >= int64(AnswerSeenFor.Seconds()) || s.At > now
	})
	if err := writeFile(a.Dir, seenFile, append(seen, sighting{PairID: sess.PairID, Addr: addr, At: now})); err != nil {
		log.Printf("dev serve: sighting not recorded: %v", err)
	}
}

// readSeen is the sightings in dir; none for no file, or one no dev serve wrote whole.
func readSeen(dir string) ([]sighting, error) {
	var seen []sighting
	if err := readFile(dir, seenFile, &seen); err != nil && !unreadable(err) {
		return nil, err
	}
	return seen, nil
}

// Answering is the listeners ("ip:port") on which a paired device that has the right to answer permission prompts,
// its cookie not yet at the age a browser drops it, showed that cookie within AnswerSeenFor before now.
func Answering(dir string, now time.Time) ([]string, error) {
	sessions, err := readSessions(dir)
	if err != nil {
		return nil, err
	}
	seen, err := readSeen(dir)
	if err != nil {
		return nil, err
	}
	var addrs []string
	for _, s := range seen {
		at := time.Unix(s.At, 0)
		if s.PairID == "" || at.After(now) || now.Sub(at) >= AnswerSeenFor || slices.Contains(addrs, s.Addr) {
			continue
		}
		if slices.ContainsFunc(sessions, func(p session) bool {
			return p.PairID == s.PairID && slices.Contains(p.Scopes, ScopeAnswers) && now.Sub(time.Unix(p.Paired, 0)) < cookieAge
		}) {
			addrs = append(addrs, s.Addr)
		}
	}
	return addrs, nil
}
