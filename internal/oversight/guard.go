package oversight

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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

// Fingerprint hashes the regular files at paths with their names; a missing path counts as empty.
func Fingerprint(paths ...string) (string, error) {
	h := sha256.New()
	for _, p := range paths {
		err := filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) && path == p {
				fmt.Fprintf(h, "%s missing\n", p)
				return nil
			}
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "%s %x\n", path, sha256.Sum256(data))
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:8]), nil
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
