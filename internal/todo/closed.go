package todo

import (
	"time"

	"github.com/ppf/dev/internal/tmux"
)

// AllFromDisk reads the named boss files for socket without looking up sessions or moving lists.
func AllFromDisk(socket string, now time.Time, keep func(string) bool, finished bool) ([]BossList, error) {
	lists, err := closedLists(socket, nil, now, keep, finished)
	for i := range lists {
		lists[i].Source = "disk"
	}
	return lists, err
}

// DiskStore finds the same files as AllFromDisk, including an empty list.
func DiskStore(socket, boss string) (s Store, ok bool, err error) {
	var readErr error
	key := sessionKey(boss)
	err = closedFiles(socket, nil, func(candidate Store, _ file, e error) {
		// When the file can't be read, closedFiles can only report its encoded key.
		if candidate.Boss() == boss || e != nil && candidate.Boss() == key {
			s, ok, readErr = candidate, true, e
		}
	})
	if err != nil {
		return Store{}, false, err
	}
	return s, ok, readErr
}

// Closed are the lists with open items of the bosses closed on c's server, and those not read (Err), as All reads them.
func Closed(c *tmux.Client, now time.Time) ([]BossList, error) {
	return All(c, now, func(string) bool { return false }, true, false)
}

// ClosedStore is the list of boss when it is a boss closed on c's server with open items, or, with finished, ticked or
// finished items only; ok false when it isn't.
func ClosedStore(c *tmux.Client, boss string, now time.Time, finished bool) (s Store, ok bool, err error) {
	lists, err := All(c, now, func(string) bool { return false }, true, finished)
	if err != nil {
		return Store{}, false, err
	}
	for _, l := range lists {
		if l.Boss == boss {
			return l.Store, true, l.Err
		}
	}
	return Store{}, false, nil
}
