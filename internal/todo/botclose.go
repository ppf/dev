package todo

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/sidebar"
)

// MinBotReason is the shortest reason a bot gives for closing an item (dev bot todo done --reason).
const MinBotReason = 5

// CheckBotReason is reason cleaned, or why it isn't one: MinBotReason to MaxResult characters.
func CheckBotReason(reason string) (string, error) {
	reason = Clean(reason)
	switch n := utf8.RuneCountInString(reason); {
	case n < MinBotReason:
		return "", fmt.Errorf("--reason is %d characters, at least %d: say why the item is no longer needed", n, MinBotReason)
	case n > MaxResult:
		return "", fmt.Errorf("--reason is %d characters, at most %d", n, MaxResult)
	}
	return reason, nil
}

// BotCloseBlock is why open item sh, as read, is no bot's to close by its stored state: an ask, or work on it in
// progress (started, someone doing it, its PR open or not looked up); nil otherwise. Live workers are the caller's to check.
func BotCloseBlock(sh Shown) error {
	switch {
	case len(sh.Options) > 0:
		return fmt.Errorf("item %d is a question with options: only the user answers it", sh.ID)
	case sh.Started != nil:
		return fmt.Errorf("item %d is in progress: started for %s", sh.ID, sh.Started.To)
	case sh.Doing != nil:
		return fmt.Errorf("item %d is in progress: someone is doing it", sh.ID)
	case sh.PRState == PROpen:
		return fmt.Errorf("item %d is in progress: its PR is open", sh.ID)
	case sh.PR() != 0 && sh.PRState == "":
		return fmt.Errorf("item %d links a PR whose state dev hasn't looked up: it may be open", sh.ID)
	}
	return nil
}

// DoneBot ticks open item sh.ID as closed by bot by, reason its result, only while it still reads text and is as sh
// was read (added, on, link, session, doing, start) and BotCloseBlock passes; refused (Refused) otherwise. It tells no boss.
func (s Store) DoneBot(sh Shown, text string, by Origin, reason string, now time.Time) error {
	id := sh.ID
	return s.update(now, refusing(func(f *file) error {
		i := slices.IndexFunc(f.Items, func(it Item) bool { return it.ID == id && it.Done == 0 })
		if i < 0 {
			return fmt.Errorf("no open item %d", id)
		}
		p := &f.Items[i]
		switch {
		case p.Text != text:
			return fmt.Errorf("item %d is %q now, not %q: look at the list again", id, p.Text, text)
		case p.Added != sh.Added || p.On != sh.On || p.Link != sh.Link || !sameSession(p.Session, sh.Session) ||
			(p.Doing != nil) != (sh.Doing != nil) || (p.Started != nil) != (sh.Started != nil) || len(p.Options) != len(sh.Options):
			return fmt.Errorf("item %d changed while it was read: look at the list again", id)
		}
		if err := BotCloseBlock(Shown{ID: id, Link: p.Link, Options: p.Options, Started: p.Started, Doing: p.Doing, PRState: sh.PRState}); err != nil {
			return err
		}
		p.tick(now.Unix(), "bot:"+by.Name)
		p.Result, p.ClosedBy = reason, &by
		f.note(s, *p, TallyBotClosed, "", now)
		if p.Origin != nil {
			f.note(s, *p, TallyBotDone, "", now)
		}
		return nil
	}))
}

// Exists reports whether the list has a file: a bot never makes one by a typo.
func (s Store) Exists() (bool, error) {
	_, err := os.Stat(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// BotList is a list a bot may tidy (dev bot todo lists): a tmux boss's on this server (boss-<project>), or a desktop
// app session's (local_…); Name its boss's name or app session id.
type BotList struct {
	Name  string
	Kind  string
	Store Store
}

// BotLists are the lists of the bosses of the tmux server at socket, never the manager's, and of desktop app sessions,
// by file; a moved marker's too (its Read says so).
func BotLists(socket string) ([]BotList, error) {
	probe, err := open(config.ServerKey(socket) + "-x")
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(probe.path)
	prefix := strings.TrimSuffix(filepath.Base(probe.path), "x.json")
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	var out []BotList
	for _, path := range paths {
		base := strings.TrimSuffix(filepath.Base(path), ".json")
		switch {
		case strings.HasPrefix(base, desktopPrefix+"local_"):
			id := strings.TrimPrefix(base, desktopPrefix)
			out = append(out, BotList{Name: id, Kind: KindDesktop, Store: Store{path: path, name: id}})
		case strings.HasPrefix(base, prefix):
			key := strings.TrimPrefix(base, prefix)
			name := key
			if f, err := (Store{path: path}).read(); err == nil {
				name = cmp.Or(f.Boss, legacyBoss(key))
			}
			// As closedLists: only a project boss's list under its own name's key
			if !strings.HasPrefix(name, "boss-") || name == sidebar.Manager || sessionKey(name) != key {
				continue
			}
			out = append(out, BotList{Name: name, Kind: KindTmux, Store: Store{path: path, boss: name, name: name}})
		}
	}
	return out, nil
}
