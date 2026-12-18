package oversight

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// reportPath is where the round's only file goes: a new .md under dir, never over an existing one or through a link out
// of dir.
func reportPath(dir, path string) (string, error) {
	if filepath.Ext(path) != ".md" {
		return "", Fault("--out: the report is a .md file")
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", Fail("--out: find dev's design folder", err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", Fail("--out", err)
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", Fail("--out: find the report's folder", err)
	}
	if _, ok := below(root, parent); !ok {
		return "", Fault("--out: the report goes only under dev's design folder")
	}
	target := filepath.Join(parent, filepath.Base(abs))
	if _, err := os.Lstat(target); err == nil {
		return "", Fault("--out: the report already exists")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", Fail("--out: look for the report", err)
	}
	return target, nil
}

// below is path relative to root, both resolved; false when it isn't under root.
func below(root, path string) (string, bool) {
	rel, err := filepath.Rel(root, path)
	return rel, err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Label is how a role and the report name a rule or memory file: its kind and an id that stays the same from round to
// round. Its real name can hold what Filter keeps out.
func Label(kind, name string) string {
	return fmt.Sprintf("%s %.4x", kind, sha256.Sum256([]byte(name)))
}

// ReadBelow reads the file at path, or why f keeps it out: for its name or its link target's, both taken below root, as
// what lies above is the same for every file. A link out of root is not followed.
func ReadBelow(root, path string, f Filter) (data, why string, err error) {
	name, ok := below(root, path)
	if !ok {
		return "", byLink, nil
	}
	if why := f.Why(name); why != "" {
		return "", byName + why, nil
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", err
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", "", err
	}
	if name, ok = below(realRoot, real); !ok {
		return "", byLink, nil
	}
	if why := f.Why(name); why != "" {
		return "", byName + why, nil
	}
	text, err := os.ReadFile(real)
	return string(text), "", err
}

// WithReport runs write on a private file next to path and gives it the report's name only when write succeeded: a failed
// round leaves nothing behind and can be run again.
func WithReport(dir, path string, write func(io.Writer) error) error {
	target, err := reportPath(dir, path)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(target), ".oversight-*.md")
	if err != nil {
		return Fail("create the report", err)
	}
	if err := errors.Join(write(f), Fail("close the report", f.Close())); err != nil {
		return errors.Join(err, Fail("remove the unfinished report", os.Remove(f.Name())))
	}
	// A link, not a rename: that would replace a file made there during the round
	if err := os.Link(f.Name(), target); err != nil {
		return Fail("publish the report, it stays in its folder as "+filepath.Base(f.Name()), err)
	}
	return Fail("the report is published, but remove its temporary name "+filepath.Base(f.Name()), os.Remove(f.Name()))
}

// Fingerprint hashes the files at paths with their names, links followed as a reader of them does; a missing path counts
// as empty.
func Fingerprint(paths ...string) (string, error) {
	h := sha256.New()
	// Another session may remove a file while this reads
	gone := func(err error) bool {
		if !errors.Is(err, fs.ErrNotExist) {
			return false
		}
		fmt.Fprintln(h, "missing")
		return true
	}
	// above are the folders on the way to path, resolved: a link back to one of them ends there
	var add func(path string, above []string) error
	add = func(path string, above []string) error {
		fmt.Fprintf(h, "%q ", path)
		real, err := filepath.EvalSymlinks(path)
		var info fs.FileInfo
		if err == nil {
			info, err = os.Stat(real)
		}
		if gone(err) {
			return nil
		}
		if err != nil {
			// A link in circles leads to no file a reader could open: its own text is all there is
			if to, lerr := os.Readlink(path); lerr == nil {
				fmt.Fprintf(h, "-> %q\n", to)
				return nil
			}
			return err
		}
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(real)
			if gone(err) {
				return nil
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "%q %x\n", real, sha256.Sum256(data))
			return nil
		}
		fmt.Fprintf(h, "%q\n", real)
		if !info.IsDir() || slices.Contains(above, real) {
			return nil
		}
		entries, err := os.ReadDir(real)
		if gone(err) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := add(filepath.Join(path, e.Name()), append(slices.Clone(above), real)); err != nil {
				return err
			}
		}
		return nil
	}
	for _, p := range paths {
		if err := add(p, nil); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// State is what a round must leave as it was: a name and its fingerprint.
type State map[string]string

// Changed are the names whose fingerprint differs between before and after, sorted.
func Changed(before, after State) []string {
	var names []string
	for n, v := range before {
		if after[n] != v {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return names
}
