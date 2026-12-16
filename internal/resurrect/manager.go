package resurrect

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/tmux"
)

type managerPreflight func(c *tmux.Client, dir, home string) error

func hasCodexManager(bosses []bossEntry) bool {
	for _, b := range bosses {
		if b.Session == herd.Manager && b.Agent == agent.Codex {
			return true
		}
	}
	return false
}

func restoreManager(c *tmux.Client, bosses []bossEntry, entries []entry, start agent.Start, shell string, check managerPreflight) error {
	if check == nil {
		return errors.New("Codex manager restore is disabled")
	}
	var b bossEntry
	for _, candidate := range bosses {
		if candidate.Session != herd.Manager {
			continue
		}
		if b.Session != "" {
			return errors.New("ambiguous manager snapshot")
		}
		b = candidate
	}
	dir, err := config.ManagerDir()
	if err != nil {
		return err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if b.CodexHome == nil || b.CodexPath != dir || b.Coordinator == "" || b.Previews == "" || b.Coordinator == b.Previews {
		return errors.New("missing or inconsistent manager snapshot")
	}
	home := *b.CodexHome
	var sidebar string
	for _, e := range entries {
		if e.Session == herd.Manager {
			sidebar = e.Pos
		}
	}
	before, err := managerShells(c, b, shell, sidebar)
	if err != nil {
		return err
	}
	if err := check(c, dir, home); err != nil {
		return fmt.Errorf("Codex manager preflight: %w", err)
	}
	if err := verifyManagerThread(b, home); err != nil {
		return err
	}
	lock, err := lockSnapshots()
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	after, err := managerShells(c, b, shell, sidebar)
	if err != nil {
		return err
	}
	if after != before {
		return errors.New("manager shells changed during preflight")
	}
	if err := herd.AdoptCodexManager(c, herd.ManagerResume{
		Session: before.session, Coordinator: before.coordinator.id, Previews: before.previews.id,
		Dir: dir, Home: home, Thread: b.CodexThread,
		Saved: strconv.Quote(codexFields(b.CodexThread, b.CodexFile, dir, home)), Start: start,
	}); err != nil {
		return err
	}
	return restoreSession(c, entry{Session: before.session, Pos: sidebar}, shell, before.sidebar)
}

type shellIdentity struct{ id, pid string }

type managerLayout struct {
	session                        string
	coordinator, previews, sidebar shellIdentity
}

func managerShells(c *tmux.Client, b bossEntry, shell, sidebar string) (managerLayout, error) {
	panes, err := tmux.Query[struct {
		Session string `tmux:"session_id"`
		Window  string `tmux:"window_index"`
		Index   string `tmux:"pane_index"`
		PID     string `tmux:"pane_pid"`
		Pane    string `tmux:"pane_id"`
		Command string `tmux:"pane_current_command"`
		Path    string `tmux:"pane_current_path"`
		Role    string `tmux:"@dev_boss_pane"`
		Agent   string `tmux:"@dev_boss_agent"`
		Herd    string `tmux:"@dev_herd"`
		Project string `tmux:"@project"`
		Linked  bool   `tmux:"window_linked"`
	}](c, "list-panes", "-s", "-t", tmux.SessionTarget(herd.Manager))
	if err != nil {
		return managerLayout{}, err
	}
	var layout managerLayout
	for _, p := range panes {
		if p.Herd != "" || p.Agent != "" || p.Role != "" || p.Project != "" {
			return managerLayout{}, errors.New("manager session already claimed")
		}
		pos := p.Window + "." + p.Index
		if pos != b.Coordinator && pos != b.Previews && pos != sidebar {
			continue
		}
		if p.Session == "" || p.Pane == "" || p.PID == "" || layout.session != "" && layout.session != p.Session {
			return managerLayout{}, errors.New("cannot identify manager shells")
		}
		if p.Command != shell || p.Linked || pos != sidebar && p.Path != b.CodexPath {
			return managerLayout{}, errors.New("expected unlinked manager shells in the saved directory")
		}
		layout.session = p.Session
		identity := shellIdentity{p.Pane, p.PID}
		switch pos {
		case b.Coordinator:
			layout.coordinator = identity
		case b.Previews:
			layout.previews = identity
		case sidebar:
			layout.sidebar = identity
		}
	}
	if layout.coordinator.id == "" || layout.previews.id == "" || layout.coordinator.id == layout.previews.id || sidebar != "" && layout.sidebar.id == "" {
		return managerLayout{}, errors.New("missing manager shell")
	}
	return layout, nil
}

var threadID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func verifyManagerThread(b bossEntry, home string) error {
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		home = filepath.Join(user, ".codex")
	}
	file := b.CodexFile
	if !filepath.IsAbs(home) || !threadID.MatchString(b.CodexThread) || !strings.HasSuffix(file, "-"+b.CodexThread+".jsonl") {
		return errors.New("invalid Codex manager thread or home")
	}
	sessions := filepath.Join(home, "sessions")
	rel, err := filepath.Rel(sessions, file)
	if err != nil || !filepath.IsLocal(rel) {
		return errors.New("manager thread outside saved Codex home")
	}
	root, err := os.OpenRoot(sessions)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Stat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("manager rollout missing or not a regular file")
	}
	f, err := root.Open(rel)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	var row struct {
		Type    string
		Payload struct{ ID, Cwd string }
	}
	scan := bufio.NewScanner(f)
	scan.Buffer(nil, 1<<20)
	if !scan.Scan() || json.Unmarshal(scan.Bytes(), &row) != nil || row.Type != "session_meta" || row.Payload.ID != b.CodexThread || row.Payload.Cwd != b.CodexPath {
		return errors.New("cannot verify manager rollout identity and directory")
	}
	return nil
}
