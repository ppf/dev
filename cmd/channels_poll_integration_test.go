//go:build integration

package cmd

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/tmux"
)

// Reproduces the replacement-before-mark race on a private tmux server: if session $1 is renamed (or killed) and a
// detached replacement $2 takes the original session name before markChannelBoss runs, $2 must never inherit either
// @dev_channel_boss or @dev_started_by.
func TestMarkChannelBossNeverMarksReplacementSession(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	sock := fmt.Sprintf("dev-test-chmark-%d", time.Now().UnixNano())
	c := tmux.NewIsolated(sock, "/dev/null")
	t.Cleanup(func() { _, _ = c.Run("kill-server") })

	// Create original session $1 under name "boss-app" and capture its immutable identity atomically.
	out, err := c.Run("new-session", "-d", "-s", "boss-app", "-PF", "#{session_id}\t#{session_created}", "sleep", "600")
	if err != nil {
		t.Fatalf("new-session boss-app: %v", err)
	}
	parts := strings.Split(strings.TrimSpace(out), "\t")
	if len(parts) != 2 {
		t.Fatalf("unexpected identity output %q", out)
	}
	ident := herd.SessionIdentity{ID: parts[0], Created: parts[1]}

	// Rename $1 away and create a same-name detached replacement $2 ("boss-app").
	if _, err := c.Run("rename-session", "-t", ident.ID, "other"); err != nil {
		t.Fatalf("rename-session: %v", err)
	}
	if _, err := c.Run("new-session", "-d", "-s", "boss-app", "sleep", "600"); err != nil {
		t.Fatalf("new-session replacement boss-app: %v", err)
	}

	// Mark without manager: $1 gets @dev_channel_boss, replacement "boss-app" ($2) stays completely unmarked.
	if err := markChannelBoss(c, ident); err != nil {
		t.Fatalf("markChannelBoss: %v", err)
	}
	gotOrig, err := c.Run("show-option", "-qv", "-t", ident.ID, control.OptChannelBoss)
	if err != nil || strings.TrimSpace(gotOrig) != ident.ID+"-"+ident.Created {
		t.Fatalf("original session mark = %q (%v), want %q", strings.TrimSpace(gotOrig), err, ident.ID+"-"+ident.Created)
	}
	gotRepl, err := c.Run("show-option", "-qv", "-t", "=boss-app:", control.OptChannelBoss)
	if err != nil || strings.TrimSpace(gotRepl) != "" {
		t.Fatalf("replacement session inherited @dev_channel_boss = %q (%v)", strings.TrimSpace(gotRepl), err)
	}

	// Mark with a live manager: $1 gets @dev_started_by=manager, replacement "boss-app" ($2) stays unmarked.
	if _, err := c.Run("set-option", "-g", "base-index", "1"); err != nil {
		t.Fatal(err)
	}
	mgrPane, err := c.Run("new-session", "-d", "-s", herd.Manager, "-PF", "#{pane_id}", "sleep", "600")
	if err != nil {
		t.Fatalf("new-session manager: %v", err)
	}
	mgrPane = strings.TrimSpace(mgrPane)
	if _, err := c.Run("set-option", "-t", "=manager:", herd.OptHerd, "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Run("set-option", "-p", "-t", mgrPane, "@dev_boss_pane", "coordinator"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Run("set-option", "-p", "-t", mgrPane, "@agent_session", "m0"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Run("set-option", "-p", "-t", mgrPane, "@agent_state", "idle"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Run("set-option", "-p", "-t", mgrPane, "@agent_cmd", "sleep"); err != nil {
		t.Fatal(err)
	}
	if err := markChannelBoss(c, ident); err != nil {
		t.Fatalf("markChannelBoss (manager live): %v", err)
	}
	gotOrigBy, err := c.Run("show-option", "-qv", "-t", ident.ID, herd.OptStartedBy)
	if err != nil || strings.TrimSpace(gotOrigBy) != herd.Manager {
		t.Fatalf("original session @dev_started_by = %q (%v), want %q", strings.TrimSpace(gotOrigBy), err, herd.Manager)
	}
	gotReplBy, err := c.Run("show-option", "-qv", "-t", "=boss-app:", herd.OptStartedBy)
	if err != nil || strings.TrimSpace(gotReplBy) != "" {
		t.Fatalf("replacement session inherited @dev_started_by = %q (%v)", strings.TrimSpace(gotReplBy), err)
	}

	// Kill $1 while replacement "boss-app" ($2) still exists: markChannelBoss must fail and leave $2 unmarked.
	if _, err := c.Run("kill-session", "-t", ident.ID); err != nil {
		t.Fatalf("kill-session: %v", err)
	}
	if err := markChannelBoss(c, ident); err == nil {
		t.Fatal("markChannelBoss succeeded after original session was killed")
	}
	gotRepl, err = c.Run("show-option", "-qv", "-t", "=boss-app:", control.OptChannelBoss)
	if err != nil || strings.TrimSpace(gotRepl) != "" {
		t.Fatalf("replacement session inherited @dev_channel_boss after kill = %q (%v)", strings.TrimSpace(gotRepl), err)
	}
	gotStartedBy, err := c.Run("show-option", "-qv", "-t", "=boss-app:", herd.OptStartedBy)
	if err != nil || strings.TrimSpace(gotStartedBy) != "" {
		t.Fatalf("replacement session inherited @dev_started_by after kill = %q (%v)", strings.TrimSpace(gotStartedBy), err)
	}
}
