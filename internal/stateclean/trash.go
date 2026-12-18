package stateclean

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	sysunix "golang.org/x/sys/unix"
)

// Trash is the folder of the state directory that holds moved topics, as <dir>/<name>. dev never empties it.
const Trash = ".old-files"

// errBusy: another pass holds the trash.
var errBusy = errors.New("another cleanup of old files is running")

// beforeRename, set by tests, runs between a move's last check and its rename.
var beforeRename func(Topic)

// errChanged: the topic is not the one checked.
var errChanged = errors.New("changed meanwhile")

// bin is the locked trash with handles to the state directory and the trash, so a path swapped for a symlink later
// can't redirect a move.
type bin struct {
	state       string
	stateFd, fd int
}

// openBin opens and locks the trash, making it when it is missing; wait: wait for another pass, else errBusy.
func openBin(state string, wait bool) (_ *bin, err error) {
	b := &bin{state: state, stateFd: -1, fd: -1}
	defer func() {
		if err != nil {
			b.close()
		}
	}()
	if b.stateFd, err = openState(state); err != nil {
		return nil, err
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
	}
	return b, err
}

// openState opens the state directory, its last part not through a symlink, and checks its path leads there too, so
// what a pass reads by path is what it moves.
func openState(state string) (int, error) {
	parent, err := sysunix.Open(filepath.Dir(state), sysunix.O_RDONLY|sysunix.O_DIRECTORY|sysunix.O_CLOEXEC, 0)
	if err != nil {
		return -1, &fs.PathError{Op: "open", Path: filepath.Dir(state), Err: err}
	}
	defer func() { _ = sysunix.Close(parent) }()
	fd, err := sub(parent, filepath.Base(state), false)
	if err != nil {
		return -1, fmt.Errorf("%s must be a real directory: %w", state, err)
	}
	var opened, at sysunix.Stat_t
	err = sysunix.Fstat(fd, &opened)
	if err == nil {
		err = sysunix.Lstat(state, &at)
	}
	if err == nil && (opened.Ino != at.Ino || opened.Dev != at.Dev) {
		err = errChanged
	}
	if err != nil {
		_ = sysunix.Close(fd)
		return -1, &fs.PathError{Op: "open", Path: state, Err: err}
	}
	return fd, nil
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

// stamp is the time a name taken in the trash or the state directory gets after it.
const stamp = "20060102-150405"

// renameFree renames from in fromFd to to in toFd or, when that is taken, to <to>.<what>-<time>[-<n>]; it returns
// the name it got.
func renameFree(fromFd int, from string, toFd int, to, what string, now time.Time) (string, error) {
	at := to
	err := renameExcl(fromFd, from, toFd, at)
	for n := 1; errors.Is(err, sysunix.EEXIST) && n < 100; n++ {
		at = to + "." + what + "-" + now.Format(stamp)
		if n > 1 {
			at += fmt.Sprintf("-%d", n)
		}
		err = renameExcl(fromFd, from, toFd, at)
	}
	return at, err
}

// move moves topic t into the trash if it is still the one checked, its folder the inode dirIno (errChanged if not),
// and returns it as it is there, Name its path in the trash: <dir>/<name>, or <name>.moved-<time> when one of its
// name is there already.
func (b *bin) move(t Topic, dirIno uint64, now time.Time) (Topic, error) {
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
	at, err := renameFree(from, name, to, name, "moved", now)
	if err != nil {
		return Topic{}, fmt.Errorf("move %s to %s: %w", t.Name, Trash, err)
	}
	// Changed between the check and the rename, or unreadable there: back. Content's time, as a rename sets the ctime
	after, err := stat(b.state, Trash+"/"+dir+"/"+at)
	if err == nil && after.ino == t.ino && after.Size == t.Size && after.modified.Equal(t.modified) {
		after.Name = dir + "/" + at
		return after, nil
	}
	if back := renameExcl(to, at, from, name); back != nil {
		return Topic{}, fmt.Errorf("%s changed while it moved; it is in %s as %s/%s: %w", t.Name, Trash, dir, at, back)
	}
	return Topic{}, errChanged
}

// movedSuffix is what move adds to a name taken in the trash; a live topic named so stays, so a restore takes off
// only what move added.
var movedSuffix = regexp.MustCompile(`\.moved-\d{8}-\d{6}(-\d+)?$`)

// restore moves trash entry name (<dir>/<name>) back to its first name, to <name>.restored-<time> when that is
// taken, and returns where.
func (b *bin) restore(name string, now time.Time) (string, error) {
	dir, base, _ := strings.Cut(name, "/")
	from, err := sub(b.fd, dir, false)
	if err != nil {
		return "", fmt.Errorf("restore %s: %w", name, err)
	}
	defer func() { _ = sysunix.Close(from) }()
	to, err := sub(b.stateFd, dir, true)
	if err != nil {
		return "", fmt.Errorf("restore %s: %w", name, err)
	}
	defer func() { _ = sysunix.Close(to) }()
	at, err := renameFree(from, base, to, movedSuffix.ReplaceAllString(base, ""), "restored", now)
	if err != nil {
		return "", fmt.Errorf("restore %s: %w", name, err)
	}
	return dir + "/" + at, nil
}
