package todo

import (
	"cmp"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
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

// maxBotBy is the longest signature a bot gives, in characters.
const maxBotBy = 40

// CheckBotBy is --by, the name a bot signs with, cleaned; refused when empty, over-long or with control characters. It
// names the bot in histories and opens nothing.
func CheckBotBy(raw string) (string, error) {
	if strings.ContainsFunc(raw, unicode.IsControl) {
		return "", errors.New("--by cannot contain control characters")
	}
	by := Clean(raw)
	switch n := utf8.RuneCountInString(by); {
	case n == 0:
		return "", errors.New("--by is required")
	case n > maxBotBy:
		return "", fmt.Errorf("--by is %d characters, at most %d", n, maxBotBy)
	}
	return by, nil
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

// GitHubPR is the number of the GitHub PR the item links to, which gh looks up; 0 for none or another link.
func (it Shown) GitHubPR() int { return lookedUp(it.Link) }

// BotClose is how a bot closes an item (DoneBot): the text it read, who it is, why, its GitHub PR's state as looked
// up just now (PROpen, PRMerged, PRClosed; "" for no GitHub PR), and Live, why a worker on the item may run (nil: none).
type BotClose struct {
	Text    string
	By      Origin
	Reason  string
	PRState string
	Live    func(Shown) error
}

// DoneBot ticks open item sh.ID as closed by bot c.By, c.Reason its result, only while it still reads c.Text and is as
// sh was read (added, on, link, session, doing, start), BotCloseBlock passes on c.PRState and c.Live finds no worker,
// both under the list's lock; refused (Refused) otherwise. It tells no boss.
func (s Store) DoneBot(sh Shown, c BotClose, now time.Time) error {
	id := sh.ID
	return s.update(now, refusing(func(f *file) error {
		i := slices.IndexFunc(f.Items, func(it Item) bool { return it.ID == id && it.Done == 0 })
		if i < 0 {
			return fmt.Errorf("no open item %d", id)
		}
		p := &f.Items[i]
		switch {
		case p.Text != c.Text:
			return fmt.Errorf("item %d is %q now, not %q: look at the list again", id, p.Text, c.Text)
		case p.Added != sh.Added || p.On != sh.On || p.Link != sh.Link || !sameSession(p.Session, sh.Session) ||
			(p.Doing != nil) != (sh.Doing != nil) || (p.Started != nil) != (sh.Started != nil) || len(p.Options) != len(sh.Options):
			return fmt.Errorf("item %d changed while it was read: look at the list again", id)
		}
		cur := Shown{ID: id, Text: p.Text, On: p.On, Session: p.Session, Link: p.Link, Options: p.Options, Started: p.Started, Doing: p.Doing, Added: p.Added, PRState: c.PRState}
		if err := BotCloseBlock(cur); err != nil {
			return err
		}
		if c.Live != nil {
			if err := c.Live(cur); err != nil {
				return err
			}
		}
		by := c.By
		p.tick(now.Unix(), "bot:"+by.Name)
		p.Result, p.ClosedBy = c.Reason, &by
		f.note(s, *p, TallyBotClosed, "", now)
		if p.Origin != nil {
			f.note(s, *p, TallyBotDone, "", now)
		}
		return nil
	}))
}

// BotList is a list a bot may tidy (dev bot todo lists): a tmux boss's on this server (boss-<project>), or a desktop
// app session's (local_…); Name its boss's name or app session id.
type BotList struct {
	Name  string
	Kind  string
	Store Store
	// doneOnly: only its finished file is left
	doneOnly bool
}

// BotLists are the lists of the bosses of the tmux server at socket, never the manager's, and of desktop app sessions,
// by file; a moved marker's too (its Read says so).
func BotLists(socket string) ([]BotList, error) {
	return botLists(socket, false)
}

// botLists are BotLists; with diskOnly read without a lock or repair, lists with only a finished file too (doneOnly).
func botLists(socket string, diskOnly bool) ([]BotList, error) {
	probe, err := open(config.ServerKey(socket) + "-x")
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(probe.path)
	prefix := strings.TrimSuffix(filepath.Base(probe.path), "x.json")
	paths, err := closedPaths(dir, "", diskOnly)
	if err != nil {
		return nil, err
	}
	listed := len(paths)
	if diskOnly {
		// A finished file may outlive its list.
		done, err := closedPaths(filepath.Join(dir, "done"), "", true)
		if err != nil {
			return nil, err
		}
		for _, path := range done {
			if path = filepath.Join(dir, filepath.Base(path)); !slices.Contains(paths, path) {
				paths = append(paths, path)
			}
		}
	}
	var out []BotList
	for i, path := range paths {
		base := strings.TrimSuffix(filepath.Base(path), ".json")
		switch {
		case strings.HasPrefix(base, desktopPrefix+"local_"):
			id := strings.TrimPrefix(base, desktopPrefix)
			out = append(out, BotList{Name: id, Kind: KindDesktop, doneOnly: i >= listed, Store: Store{path: path, name: id, diskOnly: diskOnly}})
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
			out = append(out, BotList{Name: name, Kind: KindTmux, doneOnly: i >= listed, Store: Store{path: path, boss: name, name: name, diskOnly: diskOnly}})
		}
	}
	return out, nil
}
