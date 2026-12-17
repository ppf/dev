// Package stateclean removes the old files agents leave in dev's state directory: briefs and reports (design), closed
// workers' files (results) and clear handoffs (handoff).
package stateclean

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	sysunix "golang.org/x/sys/unix"

	"github.com/ppf/dev/internal/config"
)

// Keep is how long a topic stays after the last change of anything in it.
const Keep = 30 * 24 * time.Hour

const results = "results"

var dirs = []string{"design", results, "handoff"}

// Topic is a top-level entry of one of dirs, a file or a folder with all it holds.
type Topic struct {
	Name    string // with its folder: design/2026-12-01-layout
	Size    int64
	Changed time.Time
}

// Due are the topics Prune would remove at now: unchanged for Keep, and named neither in a source (sources) nor in a
// topic that stays. An error, a source not read included, means none.
func Due(now time.Time) ([]Topic, error) {
	state, err := config.StateDir()
	if err != nil {
		return nil, err
	}
	kept, due, err := byAge(state, now)
	if err != nil || len(due.topics) == 0 {
		return nil, err
	}
	srcs, err := sources(state)
	if err != nil {
		return nil, err
	}
	for _, s := range srcs {
		if err := readTree(s.path, map[string]bool{}, func(data []byte) {
			kept = append(kept, due.take(data, s.sessions)...)
		}); err != nil {
			return nil, err
		}
	}
	// A topic a kept one names is kept too, so chains of names hold
	for ; len(kept) > 0 && len(due.topics) > 0; kept = kept[1:] {
		if err := readTopic(filepath.Join(state, kept[0]), func(data []byte) {
			kept = append(kept, due.take(data, true)...)
		}); err != nil {
			return nil, err
		}
	}
	return slices.SortedFunc(maps.Values(due.topics), func(a, b Topic) int { return strings.Compare(a.Name, b.Name) }), nil
}

// Prune removes the topics Due at now and returns them; one that changed meanwhile stays.
func Prune(now time.Time) (removed []Topic, err error) {
	due, err := Due(now)
	if err != nil {
		return nil, fmt.Errorf("old files stay: %w", err)
	}
	return remove(due)
}

func remove(due []Topic) (removed []Topic, err error) {
	if len(due) == 0 {
		return nil, nil
	}
	state, err := config.StateDir()
	if err != nil {
		return nil, err
	}
	// Refuses a path that a symlink takes out of state
	root, err := os.OpenRoot(state)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	var errs []error
	for _, t := range due {
		again, err := stat(state, t.Name)
		if errors.Is(err, fs.ErrNotExist) || err == nil && again != t {
			continue
		}
		if err == nil {
			if err = root.RemoveAll(t.Name); err != nil {
				err = fmt.Errorf("%s (%d bytes) perhaps removed in part: %w", t.Name, t.Size, err)
			}
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, t)
	}
	return removed, errors.Join(errs...)
}

// dueTopics are topics by name, words the topics by what a text may call them, kept when a topic is taken:
// the name without the folder, a file's also without its extension.
type dueTopics struct {
	topics map[string]Topic
	words  map[string][]string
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

// byAge parts the topics into those unchanged for Keep and the names of the others.
func byAge(state string, now time.Time) (kept []string, due dueTopics, err error) {
	due = dueTopics{topics: map[string]Topic{}, words: map[string][]string{}}
	for _, dir := range dirs {
		path := filepath.Join(state, dir)
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, due, err
		}
		if !info.IsDir() {
			return nil, due, fmt.Errorf("%s must be a real directory, not a symlink or a file", path)
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, due, err
		}
		for _, e := range entries {
			name := dir + "/" + e.Name()
			t, err := stat(state, name)
			if err != nil {
				return nil, due, err
			}
			if (e.IsDir() || e.Type().IsRegular()) && plain.MatchString(e.Name()) && now.Sub(t.Changed) > Keep {
				due.topics[name] = t
				due.words[e.Name()] = append(due.words[e.Name()], name)
				if word := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())); !e.IsDir() {
					due.words[word] = append(due.words[word], name)
				}
			} else {
				kept = append(kept, name)
			}
		}
	}
	return kept, due, nil
}

// stat reads topic name with everything in it, following no symlink. A change is of content or, as a move keeps the
// old time of that, of the inode.
func stat(state, name string) (Topic, error) {
	t := Topic{Name: name}
	err := filepath.WalkDir(filepath.Join(state, name), func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		var st sysunix.Stat_t
		if err := sysunix.Lstat(path, &st); err != nil {
			return &fs.PathError{Op: "lstat", Path: path, Err: err}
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

// readTopic hands read each file of the topic at path and where each symlink in it points, following none.
func readTopic(path string, read func([]byte)) error {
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
		}
		if err == nil {
			read(data)
		}
		return err
	})
}

// take removes from due the topics text names and returns their names. With sessions a results topic counts only with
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
			for _, name := range slices.Concat(due.words[string(w)], due.words[string(bytes.Trim(w, "._-"))]) {
				if sessions && strings.HasPrefix(name, results+"/") && !bytes.HasSuffix(before, []byte(results+"/")) && !bytes.HasSuffix(before, []byte("../")) {
					continue
				}
				if _, ok := due.topics[name]; ok {
					delete(due.topics, name)
					named = append(named, name)
				}
			}
		}
	}
	return named
}
