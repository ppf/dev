package todo

import (
	"cmp"
	"path/filepath"
	"slices"
	"time"

	"github.com/ppf/dev/internal/config"
)

// AskOpen reports ask id, put on a list of boss by sent, as still for the user to answer, at now. It reads the files
// boss's name has for any tmux server, as a server that ended leaves no socket to ask for; known is false without one.
func AskOpen(boss string, id int, sent, now time.Time) (open, known bool, err error) {
	dir, err := config.StateDir()
	if err != nil {
		return false, false, err
	}
	paths, err := filepath.Glob(filepath.Join(dir, "todo", "*-"+sessionKey(boss)+".json"))
	if err != nil {
		return false, false, err
	}
	for _, path := range paths {
		s := Store{path: path, boss: boss, diskOnly: true}
		f, err := s.read()
		if err != nil {
			return false, false, err
		}
		if f.Boss != "" && f.Boss != boss {
			continue // a longer name ending alike
		}
		if f.MovedTo != "" {
			return false, false, nil // taken over: its asks may be open there, under other numbers
		}
		l, err := s.Read(now)
		if err != nil {
			return false, false, err
		}
		known = true
		if slices.ContainsFunc(l.Items, func(it Shown) bool {
			return it.ID == id && it.OpenAsk(boss) && cmp.Or(it.Created, it.Added) <= sent.Unix()
		}) {
			return true, true, nil
		}
	}
	return false, known, nil
}
