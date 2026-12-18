// Package stateclean moves the old files agents leave in dev's state directory, briefs and reports (design), closed
// workers' files (results) and clear handoffs (handoff), to a trash there that only the user empties.
package stateclean

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	sysunix "golang.org/x/sys/unix"

	"github.com/ppf/dev/internal/config"
)

// Keep is how long a topic stays after the last change of anything in it; then a pass moves it to Trash.
const Keep = 30 * 24 * time.Hour

const results = "results"

var dirs = []string{"design", results, "handoff"}

// Topic is a top-level entry of one of dirs, a file or a folder with all it holds.
type Topic struct {
	Name     string // with its folder: design/2026-12-01-layout
	Size     int64
	Changed  time.Time
	ino      uint64
	dir      bool
	modified time.Time // newest content change, without the inodes'
}

// Due are the topics a pass would move to Trash at now: unchanged for Keep, and named neither in a source (sources)
// nor in a topic that stays. An error, a source not read included, means none.
func Due(now time.Time) ([]Topic, error) {
	state, err := config.StateDir()
	if err != nil {
		return nil, err
	}
	fd, err := openState(state)
	if errors.Is(err, sysunix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_ = sysunix.Close(fd)
	p, err := check(state, now)
	return p.due.live(), err
}

// Pass is what one pass did: Moved are the topics it moved, Restored where those named meanwhile went back to.
type Pass struct {
	Moved, Restored []Topic
}

// Prune runs a pass at now: it moves the topics Due to Trash and at once back those a source names by then. It never
// removes a file. Another pass running: Prune does nothing.
func Prune(now time.Time) (pass Pass, err error) {
	state, err := config.StateDir()
	if err != nil {
		return pass, err
	}
	if _, err := os.Lstat(state); errors.Is(err, fs.ErrNotExist) {
		return pass, nil
	}
	b, err := openBin(state, false)
	if errors.Is(err, errBusy) {
		return pass, nil
	}
	if err != nil {
		return pass, fmt.Errorf("old files stay: %w", err)
	}
	defer b.close()
	p, err := check(state, now)
	if err != nil {
		return pass, fmt.Errorf("old files stay: %w", err)
	}
	var errs []error
	again := dueTopics{topics: map[string]Topic{}, words: map[string][]string{}}
	first := map[string]string{} // the live name of each moved key
	for _, t := range p.due.live() {
		dir, _, _ := strings.Cut(t.Name, "/")
		after, err := b.move(t, p.dirIno[dir], now)
		if err != nil {
			if !errors.Is(err, errChanged) {
				errs = append(errs, err)
			}
			continue
		}
		key := Trash + "/" + after.Name
		after.Name, first[key] = t.Name, t.Name // as texts name it
		again.add(key, after)
		pass.Moved = append(pass.Moved, t)
	}
	if len(again.topics) == 0 {
		return pass, errors.Join(errs...)
	}

	// Named while it moved, by one that failed to move or by one made meanwhile: back at once
	kept, live, _, err := byAge(state, now)
	var taken []string
	if err == nil {
		kept = append(kept, slices.Sorted(maps.Keys(live.topics))...)
		var srcs []source
		if srcs, err = sources(state); err == nil {
			taken, _, err = again.keep(state, srcs, kept)
		}
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("moved old files go back: %w", err))
		taken = slices.Sorted(maps.Keys(first))
	}
	back := map[string]bool{}
	for _, key := range taken {
		at, err := b.restore(strings.TrimPrefix(key, Trash+"/"), now)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		back[first[key]] = true
		pass.Restored = append(pass.Restored, Topic{Name: at})
	}
	pass.Moved = slices.DeleteFunc(pass.Moved, func(t Topic) bool { return back[t.Name] })
	return pass, errors.Join(errs...)
}

// Restore moves trash entry name (as <dir>/<name>) back and returns where it went: to <name>.restored-<time> when
// its place is taken.
func Restore(name string, now time.Time) (string, error) {
	state, err := config.StateDir()
	if err != nil {
		return "", err
	}
	dir, base, ok := strings.Cut(name, "/")
	if !ok || !slices.Contains(dirs, dir) || base == "" || strings.Contains(base, "/") || base == "." || base == ".." {
		return "", fmt.Errorf("%s is no entry of %s: <%s>/<name>", name, filepath.Join(state, Trash), strings.Join(dirs, "|"))
	}
	b, err := openBin(state, true)
	if err != nil {
		return "", err
	}
	defer b.close()
	return b.restore(name, now)
}

// Entry is a topic in Trash, Name as there; Moved is when it got there.
type Entry struct {
	Topic
	Moved time.Time
}

// Held are the topics in Trash.
func Held() ([]Entry, error) {
	state, err := config.StateDir()
	if err != nil {
		return nil, err
	}
	var held []Entry
	for _, dir := range dirs {
		list, err := os.ReadDir(filepath.Join(state, Trash, dir))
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
			name := dir + "/" + e.Name()
			t, err := stat(state, Trash+"/"+name)
			if err != nil {
				return nil, err
			}
			var st sysunix.Stat_t
			if err := sysunix.Lstat(filepath.Join(state, Trash, name), &st); err != nil {
				return nil, err
			}
			t.Name = name
			held = append(held, Entry{t, time.Unix(st.Ctim.Unix())}) // a move sets the ctime
		}
	}
	return held, nil
}

// plan: due are the live topics that nothing names, kept every topic that stays; dirIno the inode of each of dirs.
type plan struct {
	due    dueTopics
	kept   []string
	dirIno map[string]uint64
}

func check(state string, now time.Time) (p plan, err error) {
	p.kept, p.due, p.dirIno, err = byAge(state, now)
	if err != nil || len(p.due.topics) == 0 {
		return p, err
	}
	srcs, err := sources(state)
	if err != nil {
		return p, err
	}
	_, p.kept, err = p.due.keep(state, srcs, p.kept)
	return p, err
}

// dueTopics are topics by key, their path in state, words the keys by what a text may call them, kept when a topic
// is taken: the name without the folder, a file's also without its extension.
type dueTopics struct {
	topics map[string]Topic
	words  map[string][]string
}

func (due dueTopics) add(key string, t Topic) {
	due.topics[key] = t
	word := path.Base(t.Name)
	due.words[word] = append(due.words[word], key)
	if !t.dir {
		word = strings.TrimSuffix(word, path.Ext(word))
		due.words[word] = append(due.words[word], key)
	}
}

func (due dueTopics) live() (live []Topic) {
	for key, t := range due.topics {
		if !strings.HasPrefix(key, Trash+"/") {
			live = append(live, t)
		}
	}
	slices.SortFunc(live, func(a, b Topic) int { return strings.Compare(a.Name, b.Name) })
	return live
}

// keep takes from due what the sources name, through a symlink too, and the topics that stay, kept and those taken,
// name; it returns the keys it took and all that stay.
func (due dueTopics) keep(state string, srcs []source, kept []string) (taken, all []string, err error) {
	real, err := filepath.EvalSymlinks(state)
	if err != nil {
		return nil, nil, err
	}
	take := func(keys []string) {
		kept = append(kept, keys...)
		taken = append(taken, keys...)
	}
	for _, s := range srcs {
		seen := map[string]bool{}
		if err := readTree(s.path, seen, func(data []byte) { take(due.take(data, s.sessions)) }); err != nil {
			return nil, nil, err
		}
		// A source that links into a topic keeps it: an installed skill may be a design folder
		own := topicKey(state, s.path)
		for at := range seen {
			if key := topicKey(real, at); key != own {
				if _, ok := due.topics[key]; ok {
					delete(due.topics, key)
					take([]string{key})
				}
			}
		}
	}
	// A topic a kept one names is kept too, so chains of names hold
	for i := 0; i < len(kept) && len(due.topics) > 0; i++ {
		at := filepath.Join(state, kept[i])
		if _, err := os.Lstat(at); errors.Is(err, fs.ErrNotExist) { // gone meanwhile: nothing it says holds
			continue
		}
		if err := readTopic(state, at, func(data []byte) { take(due.take(data, true)) }); err != nil {
			return nil, nil, err
		}
	}
	return taken, kept, nil
}

// topicKey is the key of the topic at or above path in state, "" for none.
func topicKey(state, at string) string {
	rel, err := filepath.Rel(state, at)
	if err != nil {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	prefix := ""
	if parts[0] == Trash {
		parts, prefix = parts[1:], Trash+"/"
	}
	if len(parts) < 2 || !slices.Contains(dirs, parts[0]) {
		return ""
	}
	return prefix + parts[0] + "/" + parts[1]
}

// plain is a name that every text writes the same way; a topic named otherwise stays, as a mention of it could be missed.
var plain = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// nameByte are the bytes of a plain name.
var nameByte = func() (is [256]bool) {
	for b := range is {
		is[b] = b < 0x80 && plain.MatchString(string(rune(b)))
	}
	return is
}()

// byAge parts the topics into those unchanged for Keep and the names of the others; dirIno is each folder's inode.
func byAge(state string, now time.Time) (kept []string, due dueTopics, dirIno map[string]uint64, err error) {
	due = dueTopics{topics: map[string]Topic{}, words: map[string][]string{}}
	dirIno = map[string]uint64{}
	for _, dir := range dirs {
		path := filepath.Join(state, dir)
		var st sysunix.Stat_t
		if err := sysunix.Lstat(path, &st); errors.Is(err, sysunix.ENOENT) {
			continue
		} else if err != nil {
			return nil, due, nil, &fs.PathError{Op: "lstat", Path: path, Err: err}
		}
		if st.Mode&sysunix.S_IFMT != sysunix.S_IFDIR {
			return nil, due, nil, fmt.Errorf("%s must be a real directory, not a symlink or a file", path)
		}
		dirIno[dir] = st.Ino
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, due, nil, err
		}
		for _, e := range entries {
			name := dir + "/" + e.Name()
			t, err := stat(state, name)
			if err != nil {
				return nil, due, nil, err
			}
			if (e.IsDir() || e.Type().IsRegular()) && plain.MatchString(e.Name()) && !strings.HasPrefix(e.Name(), ".") && !movedSuffix.MatchString(e.Name()) && now.Sub(t.Changed) > Keep {
				due.add(name, t)
			} else {
				kept = append(kept, name)
			}
		}
	}
	return kept, due, dirIno, nil
}

// stat reads topic name with everything in it, following no symlink. A change is of content or, as a move keeps the
// old time of that, of the inode.
func stat(state, name string) (Topic, error) {
	t := Topic{Name: name}
	root := filepath.Join(state, name)
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		var st sysunix.Stat_t
		if err := sysunix.Lstat(path, &st); err != nil {
			return &fs.PathError{Op: "lstat", Path: path, Err: err}
		}
		if path == root {
			t.ino, t.dir = st.Ino, st.Mode&sysunix.S_IFMT == sysunix.S_IFDIR
		}
		if at := time.Unix(st.Mtim.Unix()); at.After(t.modified) {
			t.modified = at
		}
		for _, ts := range []sysunix.Timespec{st.Mtim, st.Ctim} {
			if at := time.Unix(ts.Unix()); at.After(t.Changed) {
				t.Changed = at
			}
		}
		if st.Mode&sysunix.S_IFMT == sysunix.S_IFREG {
			t.Size += st.Size
		}
		return nil
	})
	return t, err
}

// source is a file or folder whose texts keep the topics they name.
type source struct {
	path string
	// sessions: its texts name sessions, as a results topic is named after its worker's: only results/<name> counts there
	sessions bool
}

// sources are the to-do lists, notes, contracts, clears' status files, memory, last-session files and skills.
func sources(state string) ([]source, error) {
	memory, err := config.MemoryDir()
	if err != nil {
		return nil, err
	}
	manager, err := config.ManagerDir()
	if err != nil {
		return nil, err
	}
	claude, err := config.ClaudeConfigDir()
	if err != nil {
		return nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	var srcs []source
	for _, path := range []string{
		filepath.Join(state, "todo"), filepath.Join(state, "manager-notes"),
		memory, filepath.Join(manager, "bosses"), filepath.Join(claude, "skills"), filepath.Join(home, ".agents", "skills"),
		filepath.Join(cmp.Or(os.Getenv("CODEX_HOME"), filepath.Join(home, ".codex")), "skills"),
	} {
		srcs = append(srcs, source{path, false})
	}
	inbox := filepath.Join(state, "inbox")
	srcs = append(srcs, source{filepath.Join(inbox, "notes"), true})
	for _, in := range []struct{ dir, pattern, file string }{
		{inbox, "*.json", ""},
		{state, "*contract*", ""}, // the contracts folder and loose ones
		{filepath.Join(state, "handoff"), "*", "status.json"},
		{filepath.Join(claude, "projects"), "*", "memory"},
	} {
		// Not filepath.Glob: it passes over a folder it can't read
		entries, err := os.ReadDir(in.dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		for _, e := range entries {
			if ok, err := filepath.Match(in.pattern, e.Name()); err != nil {
				return nil, err
			} else if ok {
				srcs = append(srcs, source{filepath.Join(in.dir, e.Name(), in.file), in.dir == inbox})
			}
		}
	}
	return srcs, nil
}

// readTree hands read each file under path, through symlinks too (a skill is often one); seen are the real paths it
// read. No path: nothing to read.
func readTree(path string, seen map[string]bool, read func([]byte)) error {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) || errors.Is(err, sysunix.ENOTDIR) {
		return nil
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	if seen[real] {
		return nil
	}
	seen[real] = true
	info, err := os.Stat(real)
	if err != nil {
		return err
	}
	if info.Mode().IsRegular() {
		data, err := os.ReadFile(real)
		if err == nil {
			read(data)
		}
		return err
	}
	if !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(real)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := readTree(filepath.Join(real, e.Name()), seen, read); err != nil {
			return err
		}
	}
	return nil
}

// readTopic hands read each file of the topic at path and where each symlink in it points, also as a path in state,
// following none.
func readTopic(state, path string, read func([]byte)) error {
	return filepath.WalkDir(path, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		var data []byte
		switch {
		case e.Type().IsRegular():
			data, err = os.ReadFile(path)
		case e.Type()&fs.ModeSymlink != 0:
			var to string
			to, err = os.Readlink(path)
			data = []byte(to)
			if !filepath.IsAbs(to) {
				to = filepath.Join(filepath.Dir(path), to)
			}
			if rel, err := filepath.Rel(state, to); err == nil {
				data = append(data, "\n"+filepath.ToSlash(rel)...)
			}
		}
		if err == nil {
			read(data)
		}
		return err
	})
}

// take removes from due the topics text names and returns their keys. With sessions a results topic counts only with
// its folder before it: results/<name> or ../<name>.
func (due dueTopics) take(text []byte, sessions bool) (named []string) {
	for i := 0; i < len(text); i++ {
		start := i
		for i < len(text) && nameByte[text[i]] {
			i++
		}
		if i == start {
			continue
		}
		word, before := text[start:i], text[:start]
		forms := [][]byte{word}
		if bytes.HasSuffix(before, []byte(`\`)) { // a JSON \n or \u2014 runs into the name
			forms = append(forms, word[1:])
			if word[0] == 'u' && len(word) > 5 {
				forms = append(forms, word[5:])
			}
		}
		for _, w := range forms {
			for _, key := range slices.Concat(due.words[string(w)], due.words[string(bytes.Trim(w, "._-"))]) {
				t, ok := due.topics[key]
				if !ok || sessions && strings.HasPrefix(t.Name, results+"/") && !bytes.HasSuffix(before, []byte(results+"/")) && !bytes.HasSuffix(before, []byte("../")) {
					continue
				}
				delete(due.topics, key)
				named = append(named, key)
			}
		}
	}
	return named
}
