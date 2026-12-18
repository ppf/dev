package opencode

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// ProjectID is the id OpenCode gives the project of dir, as its v2.6.3 makes it: the hash of the remote origin
// (so a linked worktree has its main checkout's), else the text of the file opencode in the git directory, else
// the first root commit of HEAD; without git the hash of dir. "" where dev can't tell: a repository with no commit.
func ProjectID(dir string) (string, error) {
	common, err := git(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if exited(err) {
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return "", err
		}
		return hash("directory:" + real), nil
	}
	if err != nil {
		return "", err
	}
	if origin, err := git(dir, "remote", "get-url", "origin"); err == nil {
		if name := remoteName(origin); name != "" {
			return hash("git-remote:" + name), nil
		}
	} else if !exited(err) {
		return "", err
	}
	if data, err := os.ReadFile(filepath.Join(common, "opencode")); err == nil {
		if id := strings.TrimSpace(string(data)); id != "" && !strings.ContainsFunc(id, unicode.IsControl) {
			return id, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	roots, err := git(dir, "rev-list", "--max-parents=0", "HEAD")
	if exited(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return slices.Min(strings.Fields(roots)), nil
}

var scpRemote = regexp.MustCompile(`^(?:[^@/:]+@)?([^/:]+):(.+)$`)

// remoteName is host/path of a remote's URL, "" for a local one.
func remoteName(remote string) string {
	var host, path string
	if u, err := url.Parse(remote); err == nil && u.Scheme != "" {
		if u.Scheme == "file" {
			return ""
		}
		host, path = u.Hostname(), u.EscapedPath()
	} else if m := scpRemote.FindStringSubmatch(remote); m != nil {
		host, path = m[1], m[2]
	}
	path = strings.TrimLeft(path, "/")
	path = strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
	path = strings.TrimRight(path, "/")
	if host == "" || path == "" {
		return ""
	}
	return strings.ToLower(host) + "/" + path
}

func hash(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func git(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	return strings.TrimSpace(string(out)), err
}

// exited reports that err is a command's own refusal, not a failure to run it.
func exited(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit)
}

// outputFolder is the folder OpenCode's server keeps the shell output of dir's project in, whose id the server
// gave as project. An error where dev's own ProjectID isn't that id, or the path could match more as a rule.
func outputFolder(dir, project string) (string, error) {
	id, err := ProjectID(dir)
	if err != nil {
		return "", err
	}
	if id == "" || id != project {
		return "", fmt.Errorf("dev makes the project id %q, OpenCode %q", id, project)
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		data = filepath.Join(home, ".local", "share")
	}
	shell := filepath.Join(data, "opencode", "shell")
	folder := filepath.Join(shell, id)
	if !plainPath(folder) || filepath.Base(folder) != id || filepath.Dir(folder) != shell {
		return "", fmt.Errorf("%q can't be named in a rule", folder)
	}
	return folder, nil
}
