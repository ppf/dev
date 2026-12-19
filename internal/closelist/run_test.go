package closelist

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
)

func TestTwoServersOneObservationAndNoClose(t *testing.T) {
	dir := isolate(t)
	wt := checkout(t)
	boss, w := sessionFields("boss-test", "1", ""), sessionFields("w", "2", "boss-test")
	boss["@dev_herd"], w["pane_current_path"] = "1", wt
	c := server(t, boss, w)
	link(t, c, "%1", "w", true, "")
	path := filepath.Join(dir, "close-list.json")
	before := git(t, wt, "worktree", "list", "--porcelain")
	preview := func(at time.Time, want string) {
		t.Helper()
		rows, err := List(c, at)
		if err != nil || len(rows) != 2 || rows[1].Verdict != want {
			t.Fatalf("rows %+v, %v, want %s", rows, err, want)
		}
	}
	preview(now, later)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("preview advanced history")
	}
	tick := func(at time.Time) {
		t.Helper()
		if err := Tick(c, at); err != nil {
			t.Fatal(err)
		}
	}
	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- Tick(c, now) }()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	tick(now.Add(Interval - time.Second))
	first, err := read(path)
	if err != nil || !first.At.Equal(now) || first.Sessions["w"].Confirmed {
		t.Fatalf("first: %+v %v", first, err)
	}
	tick(now.Add(Interval))
	preview(now.Add(Interval+time.Minute), would)
	tick(now.Add(2 * Interval))
	data, err := os.ReadFile(path + "l")
	if err != nil || strings.Count(string(data), "\n") != 3 {
		t.Fatalf("want two initial rows and one change: %s %v", data, err)
	}
	tick(now.Add(12 * time.Hour))
	preview(now.Add(12*time.Hour), later)
	if after := git(t, wt, "worktree", "list", "--porcelain"); before != after {
		t.Fatalf("worktrees changed: %s", after)
	}
	if _, err := os.Stat(filepath.Join(dir, "inbox")); !os.IsNotExist(err) {
		t.Fatal("unexpected inbox write")
	}
}

func TestRefusalNotes(t *testing.T) {
	dir := isolate(t)
	m, b := sessionFields("manager", "1", ""), sessionFields("boss-test", "2", "manager")
	m["@dev_herd"], b["@dev_herd"], b["@agent_background"] = "1", "1", "1"
	// background, the same, typed text, has workers (a normal wait), background again: each reason once
	child := sessionFields("child", "3", "")
	c := server(t, m, b, child)
	for i := range 5 {
		b["@agent_background"], b["capture"], child["@dev_started_by"] = "1", blank, ""
		switch i {
		case 2:
			b["@agent_background"], b["capture"] = "0", rule+"❯ draft\n"+rule
		case 3:
			child["@dev_started_by"] = "boss-test"
		}
		if err := Tick(c, now.Add(time.Duration(i)*Interval)); err != nil {
			t.Fatal(err)
		}
	}
	// In the running manager's own inbox, where its watch delivers it while it rests
	box, err := inbox.Open(socket, "$1-1799980000")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "inbox", box.Base()))
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Notes []inbox.Note }
	if err := json.Unmarshal(data, &got); err != nil || len(got.Notes) != 2 || got.Notes[0].Quiet || !strings.Contains(got.Notes[0].Text, "background") || !strings.Contains(got.Notes[1].Text, "typed") {
		t.Fatalf("want one per reason, got %s, %v", data, err)
	}
}

func TestSwitch(t *testing.T) {
	dir := isolate(t)
	for _, tt := range []struct{ config, want, problem string }{
		{"", list, ""},
		{"other = 1", list, ""},
		{`auto_close = "list"`, list, ""},
		{`auto_close = "off"`, off, ""},
		{`auto_close = "on"`, on, ""},
		{`auto_close = "bad"`, "", "off, list or on"},
		{`auto_close = true`, "", "auto_close"},
		{"[section]\nauto_close = \"off\"", "", "top"},
	} {
		write(t, filepath.Join(dir, "config.toml"), tt.config)
		got, err := mode()
		if got != tt.want || (err != nil) != (tt.problem != "") || err != nil && !strings.Contains(err.Error(), tt.problem) {
			t.Errorf("%q: mode %q err %v", tt.config, got, err)
		}
		if got == off {
			if err := Tick(nil, now); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// With the switch on, a worker that took a prompt after it was listed stays, also one dev pasted that its hook hasn't
// counted yet: its close runs every refusal again, and the server here fails the test on any kill.
func TestOnLeavesAnotherRest(t *testing.T) {
	for option, tt := range map[string]struct{ value, reason string }{
		"@agent_prompts": {"4", "another rest"},
		control.OptSent:  {"1799999999000000000", "refused: something sent to it not taken yet"},
		"layout":         {"0/zsh 1/42/claude/0// 1/50/dev/1// ", "another rest"},
	} {
		t.Run(option, func(t *testing.T) {
			isolate(t)
			wt := checkout(t)
			boss, w := sessionFields("boss-test", "1", ""), sessionFields("w", "2", "boss-test")
			boss["@dev_herd"], w["pane_current_path"] = "1", wt
			c := server(t, boss, w)
			link(t, c, "%1", "w", true, "")
			r := check(t, c, "w", would, "finished")
			w[option] = tt.value
			var lines []logLine
			if err := r.close(c, now, seen("w"), func(l logLine) error { lines = append(lines, l); return nil }); err != nil {
				t.Fatal(err)
			}
			if len(lines) != 2 || lines[0].Verdict != closing || lines[0].Resume != "claude --resume c1" || lines[0].Path != wt ||
				lines[1].Verdict != notClosed || lines[1].Reason != tt.reason {
				t.Fatalf("log %+v", lines)
			}
			git(t, wt, "rev-parse", "HEAD")
		})
	}
}

// A close whose "closing" line can't be written isn't started: the log must name how to resume before anything goes.
func TestOnNeedsItsLogLine(t *testing.T) {
	isolate(t)
	wt := checkout(t)
	boss, w := sessionFields("boss-test", "1", ""), sessionFields("w", "2", "boss-test")
	boss["@dev_herd"], w["pane_current_path"] = "1", wt
	c := server(t, boss, w)
	link(t, c, "%1", "w", true, "")
	r := check(t, c, "w", would, "finished")
	// The fetch a started close makes would fail with another error
	git(t, wt, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
	full := errors.New("disk full")
	if err := r.close(c, now, seen("w"), func(logLine) error { return full }); !errors.Is(err, full) || strings.Contains(err.Error(), "git fetch") {
		t.Fatalf("close: %v", err)
	}
}

// The switch turned back during a round stops the closes that are left: a row that would close gets no "closing" line.
func TestSwitchedBackStopsTheRound(t *testing.T) {
	dir := isolate(t)
	config := filepath.Join(dir, "config.toml")
	write(t, config, `auto_close = "on"`)
	wt := checkout(t)
	boss, w := sessionFields("boss-test", "1", ""), sessionFields("w", "2", "boss-test")
	boss["@dev_herd"], w["pane_current_path"] = "1", wt
	// The server here fails the test on any kill; the check's reads turn the switch back
	reads := server(t, boss, w)
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "capture-pane" {
			write(t, config, `auto_close = "list"`)
		}
		return reads.Run(args...)
	})
	link(t, c, "%1", "w", true, "")
	write(t, config, `auto_close = "on"`)
	if err := Tick(c, now.Add(-Interval)); err != nil {
		t.Fatal(err)
	}
	write(t, config, `auto_close = "on"`)
	if err := Tick(c, now); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "close-list.jsonl"))
	if err != nil || !strings.Contains(string(data), `"verdict":"`+would+`"`) || strings.Contains(string(data), `"verdict":"`+closing+`"`) {
		t.Fatalf("log %s, %v", data, err)
	}
}

// A close that fails on something else than a refusal (here: origin can't be fetched) leaves the worker, logs a fixed
// reason and gives its error to the caller.
func TestOnLogsAFailedClose(t *testing.T) {
	isolate(t)
	wt := checkout(t)
	boss, w := sessionFields("boss-test", "1", ""), sessionFields("w", "2", "boss-test")
	boss["@dev_herd"], w["pane_current_path"] = "1", wt
	c := server(t, boss, w)
	link(t, c, "%1", "w", true, "")
	r := check(t, c, "w", would, "finished")
	gone := filepath.Join(t.TempDir(), "gone.git")
	git(t, wt, "remote", "set-url", "origin", gone)
	var lines []logLine
	err := r.close(c, now, seen("w"), func(l logLine) error { lines = append(lines, l); return nil })
	if err == nil || !strings.Contains(err.Error(), "git fetch origin") {
		t.Fatalf("close: %v", err)
	}
	if len(lines) != 2 || lines[0].Verdict != closing || lines[1].Verdict != notClosed || lines[1].Reason != "the close itself refused or failed" ||
		lines[1].Record != "" || lines[1].Results != "" {
		t.Fatalf("log %+v", lines)
	}
	git(t, wt, "rev-parse", "HEAD")
}

func TestNoteKeepsManagerClosed(t *testing.T) {
	isolate(t)
	w := sessionFields("w", "2", "boss-gone")
	w["pane_current_path"] = checkout(t)
	c := server(t, w)
	if err := Tick(c, now); err != nil {
		t.Fatal(err)
	}
	// Past the wait after which a note starts a closed manager
	sum, err := inbox.ManagerPending(socket, now.Add(time.Hour))
	if err != nil || sum.Total != 0 {
		t.Fatalf("would wake the manager: %+v %v", sum, err)
	}
	path, err := inbox.PendingPath(socket, "manager")
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), "no live supervising boss") {
		t.Fatalf("no note kept for the manager: %s %v", data, err)
	}
}

func TestSameRest(t *testing.T) {
	r := observation{Result: Result{Session: "w", IdleSince: now.Add(-time.Hour)}, Identity: "a", Prompts: "3"}
	for _, tt := range []struct {
		name   string
		change func(*observation)
		gap    time.Duration
		want   bool
	}{
		{"same", func(*observation) {}, Interval, true},
		{"too soon", func(*observation) {}, Interval - time.Second, false},
		{"missed round", func(*observation) {}, 2 * Interval, false},
		{"another session", func(o *observation) { o.Identity = "b" }, Interval, false},
		{"another rest", func(o *observation) { o.IdleSince = o.IdleSince.Add(-time.Minute) }, Interval, false},
		{"another prompt", func(o *observation) { o.Prompts = "2" }, Interval, false},
		{"another send", func(o *observation) { o.Sent = "2" }, Interval, false},
		{"failed check", func(o *observation) { o.Verdict = failed }, Interval, false},
	} {
		last := r
		tt.change(&last)
		h := history{At: now.Add(-tt.gap), Sessions: map[string]observation{"w": last}}
		if got := h.sameRest(r, now); got != tt.want {
			t.Errorf("%s: %v", tt.name, got)
		}
	}
}

// A tmux that never answers fails the round, so the lock both copies of serve wait on is let go.
func TestHungTmuxFailsTheRound(t *testing.T) {
	dir := isolate(t)
	write(t, filepath.Join(dir, "bin", "tmux"), "#!/bin/sh\nexec sleep 60\n")
	t.Setenv("PATH", filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	tmuxLimit = 100 * time.Millisecond
	t.Cleanup(func() { tmuxLimit = 15 * time.Second })
	start := time.Now()
	if err := Tick(tmux.NewIsolated("close-list-hung", "/dev/null"), now); err == nil {
		t.Error("a hung tmux passed for an empty server")
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("waited %s for a hung tmux", took)
	}
	if err := Tick(server(t), now); err != nil {
		t.Errorf("the next round: %v", err)
	}
}
