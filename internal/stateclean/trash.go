package stateclean

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	sysunix "golang.org/x/sys/unix"
)

// Trash is the folder of the state directory that holds moved topics, as <dir>/<name>, and their index.
const Trash = ".old-files"

const indexFile = "index.json"

// errBusy: another pass holds the trash.
var errBusy = errors.New("another cleanup of old files is running")

// beforeRename, set by tests, runs between a move's last check and its rename.
var beforeRename func(Topic)

// errChanged: the topic is not the one checked.
var errChanged = errors.New("changed meanwhile")

type held struct {
	Size    int64     `json:"size"`
	Changed time.Time `json:"changed"` // last change before the move
	Moved   time.Time `json:"moved"`
	Passes  int       `json:"passes"`
	Counted time.Time `json:"counted"` // the last pass that counted
	// After is the topic just after the move: a change from it means someone still uses it
	AfterSize    int64     `json:"after_size"`
	AfterChanged time.Time `json:"after_changed"`
	AfterIno     uint64    `json:"after_ino"`
	// Purging: its removal began, so it is never restored
	Purging bool `json:"purging,omitempty"`
}

func (h *held) same(t Topic) bool {
	return h.AfterSize == t.Size && h.AfterChanged.Equal(t.Changed) && h.AfterIno == t.ino
}

// ready: held for Hold and Passes, and unchanged for Keep and Hold before now.
func (h *held) ready(now time.Time) bool {
	return now.Sub(h.Moved) >= Hold && h.Passes >= Passes && now.Sub(h.Changed) > Keep+Hold
}

// bin is the locked trash with handles to the state directory and the trash, so a path swapped for a symlink later
// can't redirect a move.
type bin struct {
	state       string
	stateFd, fd int
	index       map[string]*held
}

// openBin opens and locks the trash, making it when it is missing; wait: wait for another pass, else errBusy.
func openBin(state string, wait bool) (_ *bin, err error) {
	b := &bin{state: state, stateFd: -1, fd: -1}
	defer func() {
		if err != nil {
			b.close()
		}
	}()
	if b.stateFd, err = sysunix.Open(state, sysunix.O_RDONLY|sysunix.O_DIRECTORY|sysunix.O_CLOEXEC, 0); err != nil {
		return nil, &fs.PathError{Op: "open", Path: state, Err: err}
	}
	if b.fd, err = sub(b.stateFd, Trash, true); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(state, Trash), err)
	}
	how := sysunix.LOCK_EX
	if !wait {
		how |= sysunix.LOCK_NB
	}
	if err = sysunix.Flock(b.fd, how); errors.Is(err, sysunix.EWOULDBLOCK) {
		return nil, errBusy
	} else if err != nil {
		return nil, err
	}
	if b.index, err = readIndex(state); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *bin) close() {
	for _, fd := range []int{b.fd, b.stateFd} {
		if fd >= 0 {
			_ = sysunix.Close(fd)
		}
	}
}

// sub opens folder name in dirFd, not through a symlink; create: make it when it is missing.
func sub(dirFd int, name string, create bool) (int, error) {
	const flags = sysunix.O_RDONLY | sysunix.O_DIRECTORY | sysunix.O_NOFOLLOW | sysunix.O_CLOEXEC
	fd, err := sysunix.Openat(dirFd, name, flags, 0)
	if create && errors.Is(err, sysunix.ENOENT) {
		if err = sysunix.Mkdirat(dirFd, name, 0o700); err == nil || errors.Is(err, sysunix.EEXIST) {
			fd, err = sysunix.Openat(dirFd, name, flags, 0)
		}
	}
	return fd, err
}

func readIndex(state string) (map[string]*held, error) {
	index := map[string]*held{}
	data, err := os.ReadFile(filepath.Join(state, Trash, indexFile))
	if errors.Is(err, fs.ErrNotExist) {
		return index, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &index)
	}
	return index, err
}

func (b *bin) save() error {
	data, err := json.MarshalIndent(b.index, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Join(b.state, Trash), indexFile+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(b.state, Trash, indexFile))
}

// entries are the names of the topics in the trash, as <dir>/<name>.
func (b *bin) entries() ([]string, error) {
	var names []string
	for _, dir := range dirs {
		list, err := os.ReadDir(filepath.Join(b.state, Trash, dir))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range list {
			if strings.HasPrefix(e.Name(), ".") { // .DS_Store and the like: no topic
				continue
			}
			names = append(names, dir+"/"+e.Name())
		}
	}
	return names, nil
}

// move moves topic t into the trash if it is still the one checked, its folder the inode dirIno (errChanged if not),
// and returns it as it is there.
func (b *bin) move(t Topic, dirIno uint64) (Topic, error) {
	dir, name, _ := strings.Cut(t.Name, "/")
	from, err := sub(b.stateFd, dir, false)
	if err != nil {
		return Topic{}, err
	}
	defer func() { _ = sysunix.Close(from) }()
	var st sysunix.Stat_t
	if err := sysunix.Fstat(from, &st); err != nil {
		return Topic{}, err
	}
	if st.Ino != dirIno {
		return Topic{}, errChanged
	}
	if err := sysunix.Fstatat(from, name, &st, sysunix.AT_SYMLINK_NOFOLLOW); errors.Is(err, sysunix.ENOENT) {
		return Topic{}, errChanged
	} else if err != nil {
		return Topic{}, err
	}
	if again, err := stat(b.state, t.Name); st.Ino != t.ino || errors.Is(err, fs.ErrNotExist) || err == nil && again != t {
		return Topic{}, errChanged
	} else if err != nil {
		return Topic{}, err
	}
	to, err := sub(b.fd, dir, true)
	if err != nil {
		return Topic{}, err
	}
	defer func() { _ = sysunix.Close(to) }()
	if beforeRename != nil {
		beforeRename(t)
	}
	if err := renameExcl(from, name, to, name); err != nil {
		return Topic{}, fmt.Errorf("move %s to %s: %w", t.Name, Trash, err)
	}
	// Changed between the check and the rename, or unreadable there: back. Content's time, as a rename sets the ctime
	after, err := stat(b.state, Trash+"/"+t.Name)
	if err == nil && after.ino == t.ino && after.Size == t.Size && after.modified.Equal(t.modified) {
		return after, nil
	}
	if back := renameExcl(to, name, from, name); back != nil {
		return Topic{}, fmt.Errorf("%s changed while it moved; it stays in %s and goes back next pass: %w", t.Name, Trash, back)
	}
	return Topic{}, errChanged
}

// restore moves topic name back from the trash, to <name>.restored-<date>-<time> when its place is taken, and
// returns where.
func (b *bin) restore(name string, now time.Time) (string, error) {
	dir, base, _ := strings.Cut(name, "/")
	from, err := sub(b.fd, dir, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = sysunix.Close(from) }()
	to, err := sub(b.stateFd, dir, true)
	if err != nil {
		return "", err
	}
	defer func() { _ = sysunix.Close(to) }()
	at := base
	err = renameExcl(from, base, to, at)
	if errors.Is(err, sysunix.EEXIST) {
		at = base + ".restored-" + now.Format("20060102-150405")
		err = renameExcl(from, base, to, at)
	}
	if err != nil {
		return "", fmt.Errorf("restore %s: %w", name, err)
	}
	delete(b.index, name)
	return dir + "/" + at, nil
}

// purge removes topic name from the trash for good, never outside it.
func (b *bin) purge(name string) error {
	root, err := os.OpenRoot(filepath.Join(b.state, Trash))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	var pinned, opened sysunix.Stat_t
	if err := sysunix.Fstat(b.fd, &pinned); err != nil {
		return err
	}
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	err = sysunix.Fstat(int(f.Fd()), &opened)
	_ = f.Close()
	if err != nil {
		return err
	}
	if pinned.Ino != opened.Ino || pinned.Dev != opened.Dev {
		return fmt.Errorf("%s: %w", Trash, errChanged)
	}
	if h := b.index[name]; !h.Purging {
		h.Purging = true
		if err := b.save(); err != nil {
			h.Purging = false
			return err
		}
	}
	if err := root.RemoveAll(name); err != nil {
		return fmt.Errorf("%s perhaps removed in part, again next pass: %w", name, err)
	}
	delete(b.index, name)
	return nil
}
