package managerhome

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"

	"github.com/ppf/dev/internal/config"
)

const settings = "cli_auth_credentials_store = \"keyring\"\n"
const hooks = `{
  "hooks": {
    "SessionStart": [{"matcher": "^(startup|resume|clear|compact)$", "hooks": [{"type": "command", "command": "dev state --codex idle", "additionalContextLimit": 16000}]}],
    "Stop": [{"hooks": [{"type": "command", "command": "dev state --codex idle"}]}],
    "UserPromptSubmit": [{"hooks": [{"type": "command", "command": "dev state --codex working"}]}]
  }
}
`

func Path() (string, error) {
	state, err := config.StateDir()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(state) || strings.ContainsAny(state, "\t\r\n") {
		return "", errors.New("manager needs an absolute, single-line state directory")
	}
	return filepath.Join(state, "codex-manager"), nil
}

func Prepare() (string, error) {
	home, err := Path()
	if err != nil {
		return "", err
	}
	if err = inspect(home, true); err != nil {
		return "", fmt.Errorf("cannot prepare Codex manager at %s: %w", home, err)
	}
	return home, nil
}

func Check(recorded string) error {
	if err := checkRecorded(recorded); err != nil {
		return err
	}
	if err := inspect(recorded, false); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if _, statErr := os.Lstat(recorded); errors.Is(statErr, fs.ErrNotExist) {
				return fmt.Errorf("missing Codex manager profile at %s; run dev manager prepare-profile", recorded)
			}
		}
		return fmt.Errorf("Codex manager at %s: %w; correct the permissions or restore the original profile files", recorded, err)
	}
	return nil
}

// ModelsPath is the closed model catalogue dev writes into the profile before each start.
func ModelsPath(home string) string { return filepath.Join(home, "dev-models.json") }

func WriteModels(home string, data []byte) error {
	f, err := os.CreateTemp(home, ".dev-models-")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err == nil {
		err = os.Rename(f.Name(), ModelsPath(home))
	}
	if err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	return nil
}

func checkRecorded(recorded string) error {
	home, err := Path()
	if err != nil {
		return err
	}
	if recorded != home {
		return fmt.Errorf("missing or different manager CODEX_HOME, expected %s; restore the recorded state directory", home)
	}
	return nil
}

// CheckNoGit verifies that dir and its existing ancestors (including resolved symlink targets) contain no .git entry.
func CheckNoGit(dir string) error {
	return checkNoGitPath(dir, true)
}

func checkNoGitPath(dir string, resolveLinks bool) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("directory %q must be absolute", dir)
	}
	cur := "/"
	for part := range strings.SplitSeq(strings.TrimPrefix(filepath.Clean(dir), "/"), "/") {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil {
			return fmt.Errorf("directory inside git repository %s", cur)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if resolveLinks && info.Mode()&os.ModeSymlink != 0 {
			real, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return fmt.Errorf("cannot resolve symlink %s: %w", cur, err)
			}
			if real != cur {
				if err := checkNoGitPath(real, false); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func checkDirectory(home string, prepare bool) error {
	dir := "/"
	for part := range strings.SplitSeq(strings.TrimPrefix(home, "/"), "/") {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s must be a directory, not a link", dir)
		}
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return fmt.Errorf("state directory inside project %s", dir)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if prepare {
		if err := os.MkdirAll(home, 0700); err != nil {
			return err
		}
	}
	info, err := os.Lstat(home)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return errors.New("expected a private directory owned by you with mode 0700")
	}
	return nil
}

func inspect(home string, prepare bool) error {
	if err := checkDirectory(home, prepare); err != nil {
		return err
	}
	if prepare {
		dir, err := os.Open(home)
		if err != nil {
			return err
		}
		defer func() { _ = dir.Close() }()
		if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		return err
	}
	hasData := false
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || entry.Name() == "auth.json" {
			return fmt.Errorf("unexpected link or sign-in file %s", entry.Name())
		}
		// Codex loads it into its environment, PATH included
		if strings.EqualFold(entry.Name(), ".env") {
			return fmt.Errorf("unexpected environment file %s", entry.Name())
		}
		if entry.Name() == "rules" || strings.HasSuffix(entry.Name(), ".rules") {
			return fmt.Errorf("unexpected execpolicy rules entry %s", entry.Name())
		}
		name, _, staged := strings.Cut(strings.TrimPrefix(entry.Name(), ".prepare-"), "-")
		if staged && strings.HasPrefix(entry.Name(), ".prepare-") && entry.Type().IsRegular() && (name == "config.toml" || name == "hooks.json") {
			if prepare {
				if err := recoverLink(home, name, entry); err != nil {
					return err
				}
			}
			continue
		}
		if entry.Name() != "config.toml" && entry.Name() != "hooks.json" {
			hasData = true
		}
	}
	missing := map[string]string{}
	for name, data := range map[string]string{"config.toml": settings, "hooks.json": hooks} {
		path := filepath.Join(home, name)
		info, err := os.Lstat(path)
		if prepare && errors.Is(err, fs.ErrNotExist) {
			if hasData {
				return fmt.Errorf("incomplete profile with existing data; inspect %s", home)
			}
			missing[path] = data
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 || info.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("unsafe profile file %s", path)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// Codex records the user's own review decisions in config.toml.
		if !prepare && name == "config.toml" {
			var cfg struct {
				Store string `toml:"cli_auth_credentials_store"`
			}
			if _, err := toml.Decode(string(raw), &cfg); err != nil || cfg.Store != "keyring" {
				return errors.New("config.toml must use keyring credentials")
			}
		} else if string(raw) != data {
			return fmt.Errorf("%s differs, left untouched", path)
		}
	}
	for path, data := range missing {
		if err := publish(path, data); err != nil {
			return err
		}
	}
	return nil
}

// A crash after Link can leave the staging name attached to the published file.
func recoverLink(home, name string, entry fs.DirEntry) error {
	info, err := entry.Info()
	if err != nil {
		return err
	}
	dst, err := os.Lstat(filepath.Join(home, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if os.SameFile(info, dst) {
		return os.Remove(filepath.Join(home, entry.Name()))
	}
	return nil
}

func publish(path, data string) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".prepare-"+filepath.Base(path)+"-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.Remove(f.Name())) }()
	_, err = f.WriteString(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Link(f.Name(), path)
}

// History keeps archived sessions readable independently of the current login and hooks.
func History(home, path string) (string, error) {
	if err := checkRecorded(home); err != nil {
		return "", err
	}
	if err := checkDirectory(home, false); err != nil {
		return "", err
	}
	return optionalRollout(home, path)
}

func LiveHistory(home, path string) (string, error) {
	if err := Check(home); err != nil {
		return "", err
	}
	return optionalRollout(home, path)
}

func optionalRollout(home, path string) (string, error) {
	if path == "" {
		return "", nil
	}
	if err := checkRollout(home, path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return path, nil
}

func CheckRollout(home, path string) error {
	if err := Check(home); err != nil {
		return err
	}
	return checkRollout(home, path)
}

func checkRollout(home, path string) error {
	rel, err := filepath.Rel(filepath.Join(home, "sessions"), path)
	if err != nil || !filepath.IsLocal(rel) || path != filepath.Clean(path) {
		return errors.New("manager rollout outside recorded CODEX_HOME")
	}
	dir := home
	for part := range strings.SplitSeq(filepath.Join("sessions", filepath.Dir(rel)), "/") {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errors.New("linked or invalid manager rollout directory")
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errors.New("expected a regular, unlinked manager rollout")
	}
	return nil
}
