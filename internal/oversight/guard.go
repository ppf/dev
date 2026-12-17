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

// CreateReport creates the round's only file: a new .md under dir, never over an existing one or through a link out of dir.
func CreateReport(dir, path string) (*os.File, error) {
	if filepath.Ext(path) != ".md" {
		return nil, fmt.Errorf("%s: the report is a .md file", path)
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(root, parent)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("%s: the report goes only under %s", path, dir)
	}
	return os.OpenFile(filepath.Join(parent, filepath.Base(abs)), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

// WithReport runs write on the round's new report file and leaves no file behind when write or closing it fails, so the
// round can be run again.
func WithReport(dir, path string, write func(io.Writer) error) (err error) {
	f, err := CreateReport(dir, path)
	if err != nil {
		return err
	}
	if err = errors.Join(write(f), f.Close()); err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	return nil
}

// Fingerprint hashes the files at paths with their names, links followed as a reader of them does; a missing path counts
// as empty.
func Fingerprint(paths ...string) (string, error) {
	h := sha256.New()
	// above are the folders on the way to path, resolved: a link back to one of them ends there
	var add func(path string, above []string) error
	add = func(path string, above []string) error {
		real, err := filepath.EvalSymlinks(path)
		if errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(h, "%q missing\n", path)
			return nil
		}
		if err != nil {
			return err
		}
		info, err := os.Stat(real)
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(real)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "%q %q %x\n", path, real, sha256.Sum256(data))
			return nil
		}
		fmt.Fprintf(h, "%q %q\n", path, real)
		if !info.IsDir() || slices.Contains(above, real) {
			return nil
		}
		entries, err := os.ReadDir(real)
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
