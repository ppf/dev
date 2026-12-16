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
	home, err := Path()
	if err != nil {
		return err
	}
	if recorded != home {
		return fmt.Errorf("missing or different manager CODEX_HOME, expected %s; restore the recorded state directory", home)
	}
	if err := inspect(home, false); err != nil {
		return fmt.Errorf("Codex manager at %s: %w; inspect the files and run dev manager prepare-profile", home, err)
	}
	return nil
}

func inspect(home string, prepare bool) error {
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
	entries, err := os.ReadDir(home)
	if err != nil {
		return err
	}
	hasData := false
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || entry.Name() == "auth.json" {
			return fmt.Errorf("unexpected link or sign-in file %s", entry.Name())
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
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = f.WriteString(data)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

// A pane can have a thread before its first rollout exists.
func CheckHistory(home, path string) error {
	if path == "" {
		return Check(home)
	}
	return CheckRollout(home, path)
}

func CheckRollout(home, path string) error {
	if err := Check(home); err != nil {
		return err
	}
	rel, err := filepath.Rel(filepath.Join(home, "sessions"), path)
	if err != nil || !filepath.IsLocal(rel) {
		return errors.New("manager rollout outside recorded CODEX_HOME")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if real != path {
		return errors.New("linked manager rollout")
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
