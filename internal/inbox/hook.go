package inbox

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
	"github.com/ppf/dev/internal/wait"
)

func clearEarlierPicks(c *tmux.Client, marks []Asking, picks []agent.Pick) error {
	var errs error
	for _, m := range marks {
		// asking prints the project prefix, which can also be another project's session name.
		question := fmt.Sprintf("%s #%d: %s", strings.TrimPrefix(m.Boss, "boss-"), m.ID, m.Text)
		if !slices.ContainsFunc(picks, func(p agent.Pick) bool {
			return p.Answer != "" && FirstLine(p.Question) == question
		}) {
			continue
		}
		pane, err := control.BossPane(c, m.Boss)
		if err == nil {
			var s todo.Store
			s, err = todo.ForPane(c, pane)
			if err == nil {
				err = s.ClearEarlier(todo.Shown{ID: m.ID, Text: m.Text, Added: m.Added})
			}
		}
		errs = errors.Join(errs, err)
	}
	return errs
}

// bossEvent is the part of the coordinator's own hook input BossHook reads.
type bossEvent struct {
	Call       string          `json:"dev_call"`
	Name       string          `json:"hook_event_name"`
	StopActive bool            `json:"stop_hook_active"`
	Prompt     string          `json:"prompt"`
	Source     string          `json:"source"`
	Tool       string          `json:"tool_name"`
	Session    string          `json:"session_id"` // the conversation (todo.Store.Remind)
	Error      json.RawMessage `json:"error"`      // a StopFailure's; raw, so one that isn't a string drops no event
}

// BossHook hands pending notes to a coordinator through its own Claude hooks: on Stop, unless only quiet ones
// wait (TakeAwake), it blocks the stop with the notes as the reason, so Claude carries on with them (busy=true:
// record it as working, skip the done notification); on UserPromptSubmit it adds them as context to the user's
// prompt. out is the hook's stdout JSON, "" for none. A Stop already continuing from a block (stop_hook_active)
// is let through, so a boss never loops on its own hook. A UserPromptSubmit showing the batch sent over the socket clears it (Arrived).
// Notes it hands over, or a prompt that is a batch Deliver pasted or sent, come with the boss's open to do
// list (todo.Store.Remind), so it ticks what they closed in the same turn; a list it can't read is err, the
// notes still out. On SessionStart it gives the coordinator its open list (startList), then hint's line. Any pane
// but a coordinator's is left alone. A PostToolUse of the coordinator's AskUserQuestion keeps the user's pick (Box.Picked).
func BossHook(c *tmux.Client, pane string, input []byte, hint Hint) (out string, busy bool, err error) {
	return BossHookFor(c, pane, "", input, hint)
}

// BossHookFor behaves like BossHook while passing the caller's known agentKind (e.g. agent.Claude or agent.Codex)
// so SessionStart memory injection never falls back to a less strict privacy policy if tmux options are absent.
func BossHookFor(c *tmux.Client, pane, agentKind string, input []byte, hint Hint) (out string, busy bool, err error) {
	return BossHookWithRules(c, pane, agentKind, "", input, hint)
}

// BossHookWithRules takes the Codex manager's launch rules from herd, which imports inbox.
func BossHookWithRules(c *tmux.Client, pane, agentKind, rules string, input []byte, hint Hint) (out string, busy bool, err error) {
	var e bossEvent
	if json.Unmarshal(input, &e) != nil {
		return "", false, nil
	}
	if e.Name == "SessionStart" {
		if agentKind == agent.Codex && (e.Source == "startup" || e.Source == "compact" || e.Source == "resume" || e.Source == "clear") {
			v, err := view(c, pane)
			if err != nil {
				return "", false, err
			}
			if v.Name == Manager {
				out, err = restoreCodexManager(c, pane, v, e, rules, hint)
				return out, false, err
			}
		}
		var ferr error
		switch e.Source {
		case "clear", "startup":
			// A new conversation never saw the user's earlier words
			if b, ok, err := Coordinator(c, pane); ok && err == nil {
				ferr = b.Box.ForgetPrompt()
			}
			ferr = errors.Join(ferr, drainPending(c, pane))
		case "resume":
			// A restarted coordinator has no dialog up
			if b, ok, err := Coordinator(c, pane); ok && err == nil {
				ferr = b.Box.ClearAsking()
			}
			ferr = errors.Join(ferr, drainPending(c, pane))
		}
		out, err = startListFor(c, pane, e.Source, e.Session, agentKind, e.Source == "startup" || e.Source == "clear" || e.Source == "compact", hint)
		return out, false, errors.Join(ferr, err)
	}
	if e.Name == "PostToolUse" && e.Tool == agent.AskUserQuestion {
		picks := agent.HookPick(input)
		if len(picks) == 0 {
			// Its dialog is gone without a pick: the manager's question isn't up any more
			b, ok, err := Coordinator(c, pane)
			if !ok || err != nil || b.Name != Manager {
				return "", false, err
			}
			return "", false, b.Box.ClearAsking()
		}
		// Only the manager relays a pick (dev todo answer --via manager)
		b, ok, err := Coordinator(c, pane)
		if !ok || err != nil || b.Name != Manager {
			return "", false, err
		}
		now := time.Now()
		// Also marks past AskingFor: their dialog was up until this pick
		marks, markErr := b.Box.Asking(time.Time{})
		if err := b.Box.Picked(picks, now); err != nil {
			return "", false, err
		}
		return "", false, errors.Join(markErr, clearEarlierPicks(c, marks, picks), recordHandOn(c, picks, now))
	}
	if e.Name != "Stop" && e.Name != "UserPromptSubmit" || e.StopActive {
		return "", false, nil
	}
	var actionNote string
	var day *dayTarget
	if e.Name == "UserPromptSubmit" {
		b, ok, err := Coordinator(c, pane)
		if !ok || err != nil {
			return "", false, err
		}
		if b.Name == Manager && strings.HasPrefix(e.Prompt, dayPrefix) {
			day = &dayTarget{b, pane, e.Session}
			if err := day.accept(c, e.Prompt); err != nil {
				var list string
				_, ownerErr := day.checkOwner(c)
				if ownerErr == nil {
					list, ownerErr = openList(c, pane, e.Session)
				}
				out, encErr := PromptContext(strings.TrimSpace(dayRejected + "\n" + list))
				return out, false, errors.Join(err, ownerErr, encErr)
			}
		} else if err := b.Box.Arrived(e.Prompt, time.Now()); err != nil {
			return "", false, err
		}
		// Explicit manager commands only: /stop or /stop <id> (never plain "stop"/"anuluj"/"cofnij" in sentences, m1910),
		// and exact "wracamy do kart" to switch back to mandatory hand-on cards.
		if b.Name == Manager {
			if stopID, isStop := ParseStopCommand(e.Prompt); isStop {
				if sock, serr := serverSocket(c); serr == nil {
					if res, err := StopHandoff(c, sock, stopID, "/stop", time.Now()); err != nil {
						actionNote = "[dev stop] " + err.Error()
					} else {
						actionNote = "[dev stop] " + res.Message
					}
				}
			} else if strings.EqualFold(strings.TrimSpace(e.Prompt), "wracamy do kart") {
				if sock, serr := serverSocket(c); serr == nil {
					if store, oerr := OpenHandoffs(sock); oerr == nil {
						if _, perr := store.SetRequireCards(true, "manual (chat)", "chat", time.Now()); perr == nil {
							actionNote = "[dev] Przywrócono obowiązkowe karty hand-on dla wszystkich zleceń."
						}
					}
				}
			}
		}
	}
	b, ok, err := Self(c, pane)
	if !ok || err != nil {
		if day != nil {
			return interruptedMorning(err)
		}
		if actionNote != "" && e.Name == "UserPromptSubmit" {
			if data, jerr := json.Marshal(promptContext(actionNote)); jerr == nil {
				return string(data), false, err
			}
		}
		return "", false, err
	}
	werr := errors.Join(drainPending(c, pane), b.backAndCheck(c, time.Now()))
	if _, _, held, err := clearing(c, pane); held || err != nil {
		if day != nil {
			return interruptedMorning(errors.Join(werr, err))
		}
		// Its notes wait for the clear's end (dev agent clear starts with none but quiet ones waiting)
		return "", false, errors.Join(werr, err)
	}
	take := b.Box.Take
	if day != nil {
		actionNote, err = day.prepareMorning(c, e.Prompt, time.Now())
		if err != nil || actionNote == dayReplay {
			return interruptedMorning(errors.Join(werr, err))
		}
		take = func() (Batch, error) { return day.takeWithDay(c, b.Box) }
	}
	if e.Name == "Stop" {
		take = b.Box.TakeAwake
	}
	bt, err := take()
	if err != nil && day != nil {
		return interruptedMorning(errors.Join(werr, err))
	}
	if err != nil {
		return "", false, errors.Join(werr, err)
	}
	if len(bt.Notes) > 0 {
		var droppedIDs []string
		var droppedAny bool
		var ferr error
		bt, droppedIDs, droppedAny, ferr = b.filterStoppedBatch(bt)
		if ferr != nil {
			return "", false, errors.Join(werr, ferr, b.Box.Restore(bt))
		}
		if droppedAny {
			confirmStoppedHandoffs(b.socket, droppedIDs)
			if empty, ferr := b.finishEmptyOrQuiet(bt, e.Name == "Stop"); empty {
				bt.Notes = nil
				werr = errors.Join(werr, ferr)
			}
		}
	}
	// Track active no-card handoff on this boss pane across turn boundaries:
	// - Stop with no pending notes ends the turn -> clear @dev_active_handoff.
	// - Stop blocking on a batch carrying a handoff -> stamp @dev_active_handoff at curPrompts.
	// - UserPromptSubmit carrying a handoff -> stamp @dev_active_handoff at curPrompts+1 (Record bumps @agent_prompts next).
	// - UserPromptSubmit for an unrelated prompt (not an inbox batch and not matching expectedPrompt) -> clear stale @dev_active_handoff.
	switch e.Name {
	case "Stop":
		if hids := BatchHandoffIDs(bt); len(bt.Notes) > 0 && len(hids) > 0 {
			if curP, pok := readPanePrompts(c, pane); pok {
				MarkBossActiveHandoffs(c, pane, hids, curP)
			}
		} else if len(bt.Notes) == 0 {
			ClearBossActiveHandoff(c, pane)
		}
	case "UserPromptSubmit":
		if hids := BatchHandoffIDs(bt); len(hids) > 0 {
			if curP, pok := readPanePrompts(c, pane); pok {
				MarkBossActiveHandoffs(c, pane, hids, curP+1)
			}
		} else if !strings.Contains(e.Prompt, Header) {
			if _, exp, ok := ReadBossActiveHandoffs(c, pane); ok {
				if curP, pok := readPanePrompts(c, pane); !pok || exp != curP+1 {
					ClearBossActiveHandoff(c, pane)
				}
			}
		}
	}
	if len(bt.Notes) == 0 && actionNote == "" && (e.Name != "UserPromptSubmit" || !strings.Contains(e.Prompt, Header)) {
		return "", false, werr
	}
	var list string
	var listErr error
	if len(bt.Notes) > 0 || (e.Name == "UserPromptSubmit" && strings.Contains(e.Prompt, Header)) {
		list, listErr = openList(c, pane, e.Session)
	}
	listErr = errors.Join(werr, listErr)
	buildPayload := func() (string, any) {
		text := bt.String()
		if actionNote != "" {
			if text == "" {
				text = actionNote
			} else {
				text = actionNote + "\n\n" + text
			}
		}
		if len(bt.Notes) > 0 || (e.Name == "UserPromptSubmit" && strings.Contains(e.Prompt, Header)) {
			switch {
			case text == "":
				text = list
			case list != "":
				text += "\n\n" + list
			}
		}
		if text == "" {
			return "", nil
		}
		var v any = map[string]any{"decision": "block", "reason": text}
		if e.Name == "UserPromptSubmit" {
			v = promptContext(text)
		}
		return text, v
	}
	for range len(bt.Notes) + 1 {
		text, v := buildPayload()
		if text == "" {
			return "", false, listErr
		}
		var data []byte
		blocked, merr := b.withBatchApprovals(bt, time.Now, func() (bool, error) {
			var jerr error
			data, jerr = json.Marshal(v)
			return jerr == nil, jerr
		})
		if len(blocked) > 0 {
			var unconfirmed []Note
			var derr error
			bt, unconfirmed, derr = b.dropBlockedApprovals(bt, blocked)
			rerr := b.reportUnconfirmedApprovals(c, control.RealClock, unconfirmed)
			if derr != nil {
				if len(BatchHandoffIDs(bt)) > 0 {
					ClearBossActiveHandoff(c, pane)
				}
				return "", false, errors.Join(listErr, derr, rerr, b.Box.Restore(bt))
			}
			listErr = errors.Join(listErr, rerr)
			if empty, ferr := b.finishEmptyOrQuiet(bt, e.Name == "Stop"); empty {
				bt.Notes = nil
				listErr = errors.Join(listErr, ferr)
				if e.Name == "Stop" {
					ClearBossActiveHandoff(c, pane)
				}
			}
			continue
		}
		if merr != nil {
			if len(BatchHandoffIDs(bt)) > 0 {
				ClearBossActiveHandoff(c, pane)
			}
			return "", false, errors.Join(listErr, merr, b.Box.Restore(bt))
		}
		return string(data), e.Name == "Stop", listErr
	}
	if len(bt.Notes) > 0 {
		if len(BatchHandoffIDs(bt)) > 0 {
			ClearBossActiveHandoff(c, pane)
		}
		return "", false, errors.Join(listErr, errors.New("inbox: approval filter loop exhausted"), b.Box.Restore(bt))
	}
	return "", false, listErr
}

// openList is the open to do list of the boss session pane is in, after its items ticked by themselves, told once
// (todo.Store.Remind: the items changed since the last one); "" when none ticked and none is open.
func openList(c *tmux.Client, pane, conversation string) (string, error) {
	s, err := todo.ForPane(c, pane)
	if err != nil {
		return "", err
	}
	now := time.Now()
	l, err := s.Read(now)
	if err != nil {
		return "", err
	}
	// The list still goes out: what it says of each item holds without the workers
	gone := l.MarkGone(func() ([]todo.Session, error) { return todo.Workers(c, pane) })
	ticked, err := s.TakeTicked(now, nil, nil)
	if err != nil {
		return "", errors.Join(gone, err)
	}
	if gone != nil {
		// Its gone items unmarked: the full list, and the next one too
		return l.Reminder(ticked, now), errors.Join(gone, s.ForgetShown())
	}
	return s.Remind(l, ticked, conversation, now)
}

// drainPending brings the pending notes of the boss whose coordinator pane is, and the answers through OpenBot its list
// still holds, into its inbox; they stay where they are while that is off.
func drainPending(c *tmux.Client, pane string) error {
	role, err := c.Run("display-message", "-p", "-t", pane, "#{@dev_boss_pane}")
	if err != nil || strings.TrimSpace(role) != "coordinator" {
		return err
	}
	v, err := view(c, pane)
	if err != nil || v.Herd == "" || v.Socket == "" || v.Off == "off" {
		return err
	}
	sessionKey := v.ID + "-" + v.Created
	box, err := Open(v.Socket, sessionKey)
	if err != nil {
		return err
	}
	now := time.Now()
	if v.Name == Manager && v.ID != "" && v.Created != "" {
		if err := carryPriorManager(v.Socket, sessionKey); err != nil {
			return err
		}
	}
	b := Boss{Name: v.Name, Box: box, socket: v.Socket}
	return errors.Join(b.pull(now), b.recoverRelays(v.Socket, now))
}

// drainPending moves the notes queued for boss while it was closed into b, its inbox, in one write; one b took before,
// whose file couldn't be removed then, isn't taken again. Notes reserved for a replacement session (SkipSession == b.session)
// stay in the pending file.
func (b Box) drainPending(socket, boss string, now time.Time) error {
	return drainPendingFor(socket, boss, b.session, func(notes []Note) error {
		return b.update(func(s *state) error {
			had := func(id string) bool {
				// Queued or in flight: an older dev writing the inbox since left out Drained
				is := func(n Note) bool { return n.TransferID == id || n.Key == id }
				return slices.Contains(s.Drained, id) || slices.ContainsFunc(s.Notes, is) ||
					s.InFlight != nil && slices.ContainsFunc(s.InFlight.Notes, is) ||
					s.Held != nil && slices.ContainsFunc(s.Held.Notes, is)
			}
			var drained []string
			for _, n := range notes {
				id := n.TransferID
				if id == "" && strings.Contains(n.Key, pendingMark) {
					// Legacy pending file written before TransferID existed: dedupe on the marked key,
					// then restore the clean semantic key before adding to the inbox.
					id = n.Key
					n.Key = stripPendingMark(n.Key)
				}
				if id != "" {
					drained = append(drained, id)
					if had(id) {
						continue
					}
				}
				n.SkipSession, n.Box, n.Socket, n.Boss = "", "", "", ""
				s.add(n, now)
			}
			s.Drained = drained
			return nil
		})
	})
}

// startListFor is the SessionStart hook output giving a dev boss coordinator pane its open to do list and notes, after
// a dev agent clear's /clear (or a compaction while one runs) its handoff's line (handoffLine), and after a compaction
// first what it still owes (owedLines), also without a list; an error reading one still gives the others, with why; ""
// otherwise. A fresh start (startup) first records the dev version that started it (todo.OptVersion).
// Matched by pane role: its first SessionStart comes before dev registers it as an agent.
func startListFor(c *tmux.Client, pane, source, session, kind string, includeMem bool, hint Hint) (string, error) {
	if kind == "" {
		kind = coordinatorKind(c, pane)
	}
	// herd.OptPane and herd.RoleCoordinator: herd imports this package
	role, err := c.Run("display-message", "-p", "-t", pane, "#{@dev_boss_pane}")
	if err != nil || strings.TrimSpace(role) != "coordinator" {
		return "", err
	}
	var verr error
	if source == "startup" {
		// A fresh start only: a /clear or resume keeps the prompt and settings it started with; a failure still gives the list
		_, verr = c.Run("set-option", "-p", "-t", pane, todo.OptVersion, strconv.FormatInt(time.Now().Unix(), 10)+" "+startVersion())
	}
	// Its list as dev's rules leave it; a failure still gives the list
	eerr := expirePane(c, pane, time.Now())
	var owed string
	var oerr error
	if source == "compact" {
		if owed, oerr = compactOwed(c, pane, time.Now()); oerr != nil {
			owed = strings.TrimSpace(owed + "\n[dev] dev couldn't tell what you still owe from before the compaction (" + oerr.Error() + "): re-check the " +
				"user's last picks, the items you marked asked (dev todo --all) and the hand-on cards answered but not in dev agent handoffs before acting.")
		}
	} else {
		// A restart or /clear loses what a batch's note said: the batches still wait
		var manager bool
		owed, manager, oerr = triageOwed(c, pane)
		switch {
		case !manager:
			// Only the manager has batches; a pane not read fails listContext with why
			oerr = nil
		case oerr != nil:
			owed = strings.TrimSpace(owed + "\n[dev] dev couldn't read the batches of uncertain cards waiting for your verdicts (" + oerr.Error() + "): run dev agent triage list.")
		}
	}
	var handoff string
	var herr error
	if source == "clear" || source == "compact" {
		if handoff, herr = handoffLine(c, pane); herr != nil && source == "clear" {
			// Its list still goes out, and the boss learns a handoff may wait
			handoff = "dev couldn't tell whether a dev agent clear left you a handoff (" + herr.Error() + "): if one cleared " +
				"you just now, its handoff is the newest file in $XDG_STATE_HOME/dev/handoff/<your boss session>/, written " +
				"minutes ago; an older one isn't yours to act on."
		}
	}
	last, lerr := lastSession(c, pane, source, time.Now())
	memCtx := ""
	var memErr error
	if includeMem && kind == agent.Codex && source == "startup" {
		var name string
		name, memErr = c.Run("display-message", "-p", "-t", pane, "#{session_name}")
		if memErr != nil || strings.TrimSpace(name) == Manager {
			includeMem = false
			if memErr == nil {
				memCtx, memErr = codexManagerContext()
			}
			if memErr != nil {
				memCtx += "\n[dev] Startup context is incomplete. Report the error before acting: " + memErr.Error()
			}
		}
	}
	if includeMem {
		memCtx = memoryContextForPane(c, pane, kind)
	}
	handoff = strings.TrimSpace(strings.Join(slices.DeleteFunc([]string{handoff, last, memCtx}, func(s string) bool { return s == "" }), "\n\n"))
	out, err := listContext(c, pane, source, session, hint, owed, handoff)
	if err != nil && (owed != "" || handoff != "") {
		// The boss still gets what it owes and its handoff, and why its list is missing
		data, jerr := json.Marshal(hookContext("SessionStart", strings.TrimSpace(owed+"\n"+handoff)+
			"\ndev couldn't give your list and notes ("+err.Error()+"): run dev todo and dev todo note."))
		return string(data), errors.Join(verr, eerr, oerr, herr, lerr, memErr, err, jerr)
	}
	return out, errors.Join(verr, eerr, oerr, herr, lerr, memErr, err)
}

// lastSession writes a coordinator's last-session files on a fresh start or /clear, a boss's starting a new session in
// its list, and returns the line naming them; none on a resume or compaction, as the same session goes on.
func lastSession(c *tmux.Client, pane, source string, now time.Time) (string, error) {
	if source != "startup" && source != "clear" {
		return "", nil
	}
	name, err := c.Run("display-message", "-p", "-t", pane, "#{session_name}")
	if err != nil {
		return "", err
	}
	if name = strings.TrimSpace(name); name == Manager {
		return managerLastLine(c, now)
	}
	s, err := todo.ForPane(c, pane)
	if errors.Is(err, todo.ErrNotBoss) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	how := EndedGoneStart
	if source == "clear" {
		how = EndedCleared
	}
	_, err = EndBossSession(c, s, name, how, 0, 0, true, now)
	socket, serr := serverSocket(c)
	if serr != nil {
		dir, derr := LastSessionDir()
		return "dev couldn't tell which tmux server this is (" + oneLine(serr.Error()) + "): read your last session's file in " +
			dir + " before new work.", errors.Join(err, serr, derr)
	}
	path, perr := LastSessionPath(socket, name)
	if perr != nil {
		return "", errors.Join(err, perr)
	}
	if _, serr := os.Stat(path); errors.Is(serr, fs.ErrNotExist) {
		return "", err
	} else if serr != nil {
		return "", errors.Join(err, serr)
	}
	line := "Your last session's file: " + path + ": read it before new work (dev wrote it from your list, workers and " +
		"messages; its first part is your state note). Keep that state note current as you go: dev todo note state " +
		"\"<half-way>; next: <step>\" --why \"<why>\"."
	if err != nil {
		line = "dev couldn't write your last session's file (" + err.Error() + "): " + path + " is from an earlier " +
			"session; check dev todo and dev todo note before new work."
	}
	return line, err
}

// managerLastLine writes the last-session files of the bosses gone without one, then names the files there are, the
// bosses the manager closed lately, the fyi sent it lately and its own open threads, still active or waiting on it; all
// of this tmux server.
func managerLastLine(c *tmux.Client, now time.Time) (string, error) {
	return managerHistory(c, now, managerThreads)
}

func managerHistory(c *tmux.Client, now time.Time, threads func([]Thread, map[string]bool, time.Time) string) (string, error) {
	_, err := WriteGone(c, now)
	var lines []string
	dir, derr := LastSessionDir()
	if derr != nil {
		return "", errors.Join(err, derr)
	}
	socket, serr := serverSocket(c)
	if serr != nil {
		return "dev couldn't tell which tmux server this is (" + oneLine(serr.Error()) + "): check dev agent messages, and " +
			"a boss's last-session file in " + dir + " before handing it work.", errors.Join(err, serr)
	}
	names, gerr := lastSessionBosses(dir, socket)
	if len(names) > 0 {
		lines = append(lines, "Bosses' last-session files in "+dir+" ("+strings.Join(names, ", ")+"): read a boss's <boss>"+
			serverSuffix(socket)+".md before handing it work.")
	}
	running, rerr := runningSessions(c)
	closed, unread, cerr := closedBosses(socket, running, now)
	switch {
	case rerr != nil && len(closed) > 0:
		lines = append(lines, "Bosses closed lately, may be running again (dev couldn't list the sessions: "+oneLine(rerr.Error())+"): "+
			strings.Join(closed, ", ")+".")
	case len(closed) > 0:
		lines = append(lines, "Bosses you closed in the last 24 h, not running now: "+strings.Join(closed, ", ")+
			": start one again before handing it work.")
	case rerr != nil || cerr != nil:
		lines = append(lines, "dev couldn't tell which bosses you closed lately ("+oneLine(errors.Join(rerr, cerr).Error())+
			"): a boss's last-session file says when it closed; read it before handing it work.")
	}
	if unread != nil {
		bad := []error{unread}
		if j, ok := unread.(interface{ Unwrap() []error }); ok {
			bad = j.Unwrap()
		}
		records := "records"
		if len(bad) == 1 {
			records = "record"
		}
		lines = append(lines, fmt.Sprintf("⚠ %d archive %s not read, so a boss you closed may be left out here (first: %s).",
			len(bad), records, oneLine(bad[0].Error())))
	}
	m, merr := serverMessages(c)
	if merr != nil {
		lines = append(lines, "dev couldn't read your messages ("+oneLine(merr.Error())+"): check dev agent messages for fyi and open threads.")
	} else {
		if fyis := recentFYI(m, now); len(fyis) > 0 {
			lines = append(lines, "Fyi sent you in the last 12 h, newest first (sent to an earlier session, maybe not to this one):\n- "+
				strings.Join(fyis, "\n- "))
		}
		if line := threads(m.openThreads(Manager, now), running, now); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n"), errors.Join(err, gerr, rerr, cerr, unread, merr)
}

// managerThreads is the manager's start line on its open threads: the active ones, the idleNamed latest idle ones on its
// turn, and a count of the rest; a boss not in running (nil: unknown) is marked closed.
func managerThreads(open []Thread, running map[string]bool, now time.Time) string {
	var fresh, waiting []string
	left := 0
	for _, t := range open {
		mark := ""
		if running != nil && !running[t.peer(Manager)] {
			mark = " (closed)"
		}
		switch {
		case !t.idle(now):
			fresh = append(fresh, t.brief(Manager, mark))
		case t.Last().From != Manager && len(waiting) < idleNamed:
			waiting = append(waiting, t.brief(Manager, mark))
		default:
			left++
		}
	}
	var parts []string
	if len(fresh) > 0 {
		parts = append(parts, "Your open threads: "+strings.Join(fresh, "; ")+".")
	}
	if len(waiting) > 0 {
		parts = append(parts, "Open threads quiet over 24 h, on your turn: "+strings.Join(waiting, "; ")+".")
	}
	if len(parts) > 0 {
		parts = append(parts, answerOpenThreads+" Yours carry --kind; one with a closed boss waits for its next start.")
		if left > 0 {
			parts = append(parts, fmt.Sprintf(idleLeft, left))
		}
	} else if left > 0 {
		parts = append(parts, "No open thread active in the last 24 h; "+fmt.Sprintf(idleLeft, left))
	}
	return strings.Join(parts, " ")
}

// listContext is startList's output from the boss's list and notes, owed's lines (when any) first and the handoff line
// (when any) after hint's.
func listContext(c *tmux.Client, pane, source, session string, hint Hint, owed, handoff string) (string, error) {
	s, err := todo.ForPane(c, pane)
	if errors.Is(err, todo.ErrNotBoss) {
		// A restored boss is marked one only after its coordinator starts
		text := strings.TrimSpace(owed + "\n" + handoff)
		if text == "" {
			return "", nil
		}
		data, err := json.Marshal(hookContext("SessionStart", text))
		return string(data), err
	}
	if err != nil {
		return "", err
	}
	if handoff != "" {
		listHint := hint
		hint = func(s todo.Store) string { return strings.TrimSpace(listHint(s) + "\n" + handoff) }
	}
	return StartContext(s, func() ([]todo.Session, error) { return todo.Workers(c, pane) }, hint, owed, source, session, time.Now())
}

// expirePane runs dev's rules at now on the list of the boss session pane is in (expire); none for a pane in no boss
// session.
func expirePane(c *tmux.Client, pane string, now time.Time) error {
	s, err := todo.ForPane(c, pane)
	if errors.Is(err, todo.ErrNotBoss) {
		return nil
	}
	if err != nil {
		return err
	}
	return expire(c, s, now)
}

// startVersion is the version of the dev that started this coordinator and wrote its prompt, not this hook's own: an
// upgrade may land in between. "unknown" (from a dev that didn't pass it) counts as not restarted.
func startVersion() string {
	return cmp.Or(os.Getenv(agent.VersionEnv), "unknown")
}

// handoffLine is the start line naming the handoff of the dev agent clear that, still running, cleared pane's
// conversation (never a leftover's); "" for none.
func handoffLine(c *tmux.Client, pane string) (string, error) {
	conversation, path, held, err := clearing(c, pane)
	if err != nil || !held {
		return "", err
	}
	ended, err := c.Run("display-message", "-p", "-t", pane, "#{"+agent.OptEndedSession+"}")
	if err != nil || conversation != strings.TrimSpace(ended) {
		return "", err
	}
	return "Your handoff from before this /clear: " + path + ". Read it before acting; dev agent clear asks you for a proof of it next.", nil
}

// Hint is the line telling the boss of list s, when s is empty, that an earlier boss's list waits (dev todo
// take-over), "" for none; it checks s and reports its own failures.
type Hint func(s todo.Store) string

// StartContext is the SessionStart hook output giving a boss lead's lines (when any), then list s's open items, gone
// workers marked, then its notes, then hint's line; also after a compaction, as its summary may not keep them.
func StartContext(s todo.Store, workers func() ([]todo.Session, error), hint Hint, lead, source, conversation string, now time.Time) (string, error) {
	l, err := s.Read(now)
	if err != nil {
		return "", err
	}
	if err := l.MarkGone(workers); err != nil {
		return "", err
	}
	notes, err := s.Notes(now)
	if err != nil {
		return "", err
	}
	// Taken last: a reminder that doesn't go out leaves them for the next
	ticked, err := s.TakeTicked(now, nil, nil)
	if err != nil {
		return "", err
	}
	age := "just now"
	if d := now.Sub(time.Unix(l.Updated, 0)); d >= time.Minute {
		age = Span(d) + " ago"
	}
	// The list goes out even when what it named isn't kept
	list, shownErr := s.StartRemind(l, source == "startup", age, ticked, conversation, now)
	parts := []string{lead, list, todo.NotesText(notes, now), hint(s)}
	text := strings.Join(slices.DeleteFunc(parts, func(t string) bool { return t == "" }), "\n")
	if text == "" {
		return "", shownErr
	}
	data, err := json.Marshal(hookContext("SessionStart", text))
	return string(data), errors.Join(shownErr, err)
}

// hookContext is a hook event's output adding text to Claude's context.
func hookContext(event, text string) any {
	return map[string]any{"hookSpecificOutput": map[string]string{"hookEventName": event, "additionalContext": text}}
}

func interruptedMorning(err error) (string, bool, error) {
	out, encErr := PromptContext(dayReplay)
	return out, false, errors.Join(err, encErr)
}

// promptContext is a UserPromptSubmit hook's output adding text to the prompt.
func promptContext(text string) any { return hookContext("UserPromptSubmit", text) }

// PromptContext is promptContext as the hook's stdout JSON.
func PromptContext(text string) (string, error) {
	data, err := json.Marshal(promptContext(text))
	return string(data), err
}

// WorkerHook queues a note for the boss that started pane's session when the hook event is one a boss
// hears of (finished, failed, needs a decision, asks), then delivers the inbox if the coordinator is ready. Any
// started worker's agent pane gets the note too (OptNote), also with the inbox off or the boss gone; with it off the
// boss's box keeps that it asked (recordAsked). A pane in a session no one started sends none (unstartedHook). A
// teammate pane beside it (an agent team's) sends only its decisions, named "<worker> (%N)".
// A worker's new prompt resets its dedupe, so two turns ending alike both reach the boss, and clears its note.
// A rate limit schedules the worker's resume (scheduleResume), a model outage its retry (outageHook), which its failed
// note tells. A turn ending in a planned wait (dev agent wait-until) sends a waiting note in place of finished; a prompt
// ends the wait, a background task's end (agent.TaskEnded) doesn't. A worker that is itself a boss sends only the notes
// up reports: not its finished turns.
func WorkerHook(c *tmux.Client, clk control.Clock, pane string, input []byte) error {
	var e bossEvent
	if json.Unmarshal(input, &e) != nil {
		return nil
	}
	if _, ok := FromHook("", input); !ok && e.Name != "UserPromptSubmit" {
		// Most hook events (tool use) never concern a boss: no tmux call for them
		return nil
	}
	b, w, ok, err := BossOf(c, pane)
	if err != nil {
		return err
	}
	if w.StartedBy == "" && !ok {
		uerr := unstartedHook(c, clk.Now(), pane, w.Herd != "", e, input)
		return errors.Join(uerr, queueClosedManagerHook(c, pane, w, input))
	}
	rows, err := tmux.Query[paneRow](c, "list-panes", "-s", "-t", pane)
	if err != nil {
		return err
	}
	n, _ := FromHook(w.Session, input)
	mate := teammates(rows)[pane]
	if mate && (!ok || n.Kind != Decision) {
		// A teammate: only its decisions, named by its pane. Its prompts mustn't reset the worker's dedupe
		return nil
	}
	var askErr error
	if n.Kind == Decision && e.Call != "1" {
		// Claude's own message ("Claude needs your permission") doesn't say what it asks; it still goes out
		// when the dialog can't be read
		var text string
		if text, askErr = asked(c, w.Question, pane); text != "" {
			n.Text, n.Key = text, Decision+"\x00"+text
		}
	}
	if n.OnPage {
		n.OnPage = false
		// Watch passes a teammate over; a worker of a coordinator outside tmux is that one's to ask about
		if ok && !mate && w.Outside == "" {
			var err error
			n.OnPage, err = b.Box.pageFirst(w.Session, w.Since, clk.Now())
			askErr = errors.Join(askErr, err)
		}
	}
	if mate {
		n.Worker += " (" + pane + ")"
		return errors.Join(askErr, deliverNote(c, clk, b, w, n, e.Name))
	}
	var resumeErr error
	var wt wait.Wait
	var ownRow paneRow
	if own := slices.IndexFunc(rows, func(r paneRow) bool { return r.Pane == pane }); own >= 0 {
		ownRow = rows[own]
		wt = wait.FromOptions(ownRow.WaitUntil, ownRow.WaitReason)
	}
	firstCall := e.Call == "1" && (ownRow.Prompts == "" || ownRow.Prompts == "0" || ownRow.Prompts == "1")
	retry, outageErr := outageHook(c, clk.Now(), ownRow, e, ok && !firstCall, w.Herd != "")
	if retry != "" {
		n.Text += "; " + retry
	}
	if e.Name == "UserPromptSubmit" && wt.Held() && agent.TaskEnded(e.Prompt) {
		// Its own background task's turn: the wait, its note and the boss's dedupe stay
		return errors.Join(askErr, outageErr)
	}
	switch {
	case e.Name == "UserPromptSubmit" && wt.Held():
		// A prompt ends a planned wait
		resumeErr = wait.Unset(c, pane)
	case e.Name == "Stop" && wt.Held():
		// A finished turn ends a run of rate limits; one past its wait's time (its own background task woke it) ends the wait
		resumeErr = unsetResume(c, pane, true)
		switch {
		case wt.Due(clk.Now()):
			resumeErr = errors.Join(resumeErr, wait.Unset(c, pane))
		case n.Kind == Finished:
			n.Kind, n.Text, n.Quiet = Waits, wt.Phrase(clk.Now())+", dev wakes it then", false
			n.Key = n.Kind + "\x00" + n.Text
		}
	case e.Name == "StopFailure" && ok && !firstCall && agent.ClaudeCommand(ownRow.Command):
		// Only a boss's Watch resumes a Claude worker
		var resume string
		if resume, resumeErr = scheduleResume(c, clk.Now(), pane, input); resume != "" {
			n.Text += "; " + resume
		}
	case e.Name == "Stop":
		// A finished turn ends a run of rate limits
		resumeErr = unsetResume(c, pane, true)
	}
	if e.Name == "StopFailure" {
		// Any started worker's, its boss gone or not
		limited, logErr := logRateLimit(w.Session, ownRow, e.Error)
		resumeErr = errors.Join(resumeErr, logErr)
		if limited {
			resumeErr = errors.Join(resumeErr, markLimited(c, pane))
		}
		switch {
		case !limited || !ok:
		case agent.AgyCommand(ownRow.Command):
			n.Text += "; next: " + nextFallbackForProject(ownRow.Project, selector.Pool(agent.Agy, ownRow.Model), clk.Now())
		case agent.OpenCodeCommand(ownRow.Command):
			n.Text += "; next: " + nextFallbackForProject(ownRow.Project, selector.Pool(agent.OpenCode, ownRow.Model), clk.Now())
		}
	}
	var spillErr error
	var handErr error
	// The user took its question from the manager page to the terminal: no one relays it. A note that itself says the
	// page has it (the hook that holds a Codex approval there) still goes out, in place of the one a hook before it sent
	theirs := n.Kind == Decision && !n.OnPage && agent.UserAnswers(w.Answers, w.Question) != ""
	if ok && !theirs && n.Kind == Decision && w.Herd == "" && w.Outside == "" {
		n.Handed, handErr = handOver(c, clk, b, w, n)
	}
	if ok && n.Kind != Decision {
		// The worker moved on: its hand-over mark goes, or a decision of the same second (@agent_since) would match it
		handErr = b.Box.unhand(w.Session)
	}
	if !theirs && (w.Herd == "" || up(n.Kind) || e.Name == "UserPromptSubmit") {
		if ok {
			if n.Kind == Finished {
				if text, err := b.Box.spill(n); text != n.Text {
					// The dedupe key follows the short line, not the whole message
					n.Text, n.Key, spillErr = text, n.Kind+"\x00"+text, errors.Join(err, b.Box.pruneNotes(clk.Now()))
				}
			}
			err = deliverNote(c, clk, b, w, n, e.Name)
		} else {
			err = errors.Join(recordAsked(c, pane, w, n, e.Name), queueClosedManagerNote(c, pane, w, n))
		}
	}
	// A finished note can run to maxFinished: the pane's preview keeps its first line's worth
	summary := n.Summary()
	if n.Kind == Finished {
		summary = clean(summary)
	}
	// After the boss's note, which a pane that can't take its own doesn't hold up; a new prompt has none
	// The review line before the note that says finished: a close between the two reads no earlier turn's line
	reviewErr := setReview(c, pane, n)
	return errors.Join(askErr, outageErr, resumeErr, spillErr, handErr, err, reviewErr, setNote(c, pane, summary))
}

// setReview records on pane (OptReview) the review line the whole message of finished note n ends with, read before
// its whitespace is collapsed; any other note, and a new prompt, unsets it.
func setReview(c *tmux.Client, pane string, n Note) error {
	if rounds, notFixed, ok := selector.ReviewFields(n.full); ok && n.Kind == Finished {
		_, err := c.Run("set-option", "-p", "-t", pane, OptReview, fmt.Sprintf("review: rounds=%d not_fixed=%d", rounds, notFixed))
		return err
	}
	_, err := c.Run("set-option", "-pu", "-t", pane, OptReview)
	return err
}

// queueClosedManagerHook queues a boss's urgent hook note (Asks, Decision, Failed) to the closed
// manager's pending queue via DeliverOnce, triggering wake when auto-start is enabled.
func queueClosedManagerHook(c *tmux.Client, pane string, w workerView, input []byte) error {
	if w.Herd == "" || w.Session == Manager || (w.StartedBy != "" && w.StartedBy != Manager) {
		return nil
	}
	n, ok := FromHook(w.Session, input)
	if !ok || !up(n.Kind) || !WakeUrgent(n) {
		return nil
	}
	if n.Kind == Decision {
		if text, _ := asked(c, w.Question, pane); text != "" {
			n.Text, n.Key = text, Decision+"\x00"+text
		}
		n.Key += "\x00" + w.Since
	}
	return queueClosedManagerNote(c, pane, w, n)
}

// queueClosedManagerNote persists urgent note n from boss pane into the closed manager's pending
// queue when the boss did not opt out (@dev_boss_inbox=off) and no manager session is currently running.
func queueClosedManagerNote(c *tmux.Client, pane string, w workerView, n Note) error {
	if w.Herd == "" || w.Session == Manager || (w.StartedBy != "" && w.StartedBy != Manager) {
		return nil
	}
	if !up(n.Kind) || !WakeUrgent(n) {
		return nil
	}
	if off, err := bossInboxOff(c, pane); err != nil || off {
		return err
	}
	if _, err := c.Run("has-session", "-t", tmux.SessionTarget(Manager)); err == nil {
		// Manager is alive (so !ok meant its inbox is off): do not queue to pending.
		return nil
	}
	socket, err := serverSocket(c)
	if err != nil || socket == "" {
		return err
	}
	sum := sha256.Sum256([]byte(w.Session + "\x00" + n.Kind + "\x00" + w.Since + "\x00" + n.Text))
	deliveryID := "boss:" + w.Session + ":" + n.Kind + ":" + cmp.Or(w.Since, "0") + ":" + hex.EncodeToString(sum[:6])
	n.DeliveryID = deliveryID
	_, _, err = DeliverOnce(socket, Manager, "", deliveryID, func() (Fate, error) {
		aerr := AddPendingNote(socket, Manager, n)
		return Fate{Queued: aerr == nil}, aerr
	})
	return err
}

// recordAsked marks or clears, in the box of its boss whose inbox is off, that worker w ended on a question, queuing
// nothing: a close check (Box.Unanswered) still sees it. Nothing without a boss there.
func recordAsked(c *tmux.Client, pane string, w workerView, n Note, event string) error {
	if event != "UserPromptSubmit" && n.Kind != Asks {
		return nil
	}
	b, _, there, err := bossOf(c, pane, true)
	if !there || err != nil {
		return err
	}
	if event == "UserPromptSubmit" {
		return b.Box.Forget(w.Session)
	}
	return b.Box.update(func(s *state) error {
		s.health(w.Session).AskedOff = true
		return nil
	})
}

// logRateLimit writes a StopFailure at a rate limit, error raw, of session's agent pane r to the selector log; limited
// reports one.
func logRateLimit(session string, r paneRow, raw json.RawMessage) (limited bool, err error) {
	// Claude's model and account too: a Fable worker's hit ends claude_on_fable for its account for a while. The hook
	// runs in the session's own environment, so the account is the session's
	entry := selector.Entry{Event: "rate_limit", Session: session, Project: r.Project, Agent: agent.Claude, Model: r.Model, Account: selector.ClaudeAccount()}
	switch {
	case agent.AgyCommand(r.Command) && isRateLimitError(raw):
		entry.Agent, entry.Model, entry.Account = agent.Agy, r.Model, ""
	case agent.OpenCodeCommand(r.Command) && openCodeLimit(raw):
		entry.Agent, entry.Model, entry.Account = agent.OpenCode, r.Model, ""
	case string(raw) != `"rate_limit"`:
		return false, nil
	}
	return true, selector.Log(entry)
}

// unstartedHook is WorkerHook for a pane in a session no one started, where no boss note goes: a rate limit is logged,
// and a boss's (the manager's) turn a model outage ended is tried again by its own previews (outageHook), its failed
// note on its pane (OptNote) until the next turn.
func unstartedHook(c *tmux.Client, now time.Time, pane string, boss bool, e bossEvent, input []byte) error {
	if e.Name != "StopFailure" && (!boss || e.Name != "Stop" && e.Name != "UserPromptSubmit") {
		return nil
	}
	rows, err := tmux.Query[paneRow](c, "list-panes", "-s", "-t", pane)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(rows, func(r paneRow) bool { return r.Pane == pane })
	if i < 0 {
		return fmt.Errorf("inbox: pane %s isn't among its session's panes", pane)
	}
	r := rows[i]
	if e.Name == "StopFailure" {
		limited, logErr := logRateLimit(r.Session, r, e.Error)
		err = logErr
		if limited {
			err = errors.Join(err, markLimited(c, pane))
		}
	}
	if !boss || teammates(rows)[pane] {
		return err
	}
	retry, outageErr := outageHook(c, now, r, e, false, true)
	var note string
	if retry != "" {
		n, _ := FromHook(r.Session, input)
		n.Text += "; " + retry
		note = n.Summary()
	}
	if note != r.Note {
		outageErr = errors.Join(outageErr, setNote(c, pane, note))
	}
	return errors.Join(err, outageErr)
}

// isRateLimitError reports a StopFailure error payload indicating a quota or rate limit (used for agy and OpenCode errors).
func isRateLimitError(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		s = string(raw)
	}
	lower := strings.ToLower(strings.ReplaceAll(s, "\u2019", "'"))
	for _, needle := range []string{"rate_limit", "rate limit", "quota", "resource_exhausted", "usage limit", "429"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// handOver queues worker w's decision n in the Manager's inbox, once per wait, and delivers it, when w's boss b runs
// under the live Manager: the Manager asks the user and sends their pick to w itself, so the user is asked once.
// handed reports it there (queued now or before), kept in b's box for Watch's stuck note; else b relays it as before.
func handOver(c *tmux.Client, clk control.Clock, b Boss, w workerView, n Note) (handed bool, err error) {
	m, ok, err := managerOver(c, b)
	if !ok || err != nil {
		return false, err
	}
	// One per wait: a dialog read or not, its Notification and PermissionRequest are one question
	n.Of, n.Key = b.Name, Decision+"\x00"+w.Since
	if coordinatorKind(c, tmux.SessionTarget(Manager)) == agent.Codex {
		n.DirectOnly = true
	}
	if gone, err := m.admit(c, func() error {
		_, err := m.Box.Add(n, clk.Now())
		return err
	}); gone || err != nil {
		return false, err
	}
	return true, errors.Join(b.Box.update(func(s *state) error {
		s.health(w.Session).Handed = w.Since
		return nil
	}), Deliver(c, clk, m))
}

// pageFirst leaves worker's wait since to the /manager page: Watch has it asked once PageWait old (observe). ok reports
// that it will: Watch went over the workers within watchedWithin, in a process still there. Else it is asked at once.
func (b Box) pageFirst(worker, since string, now time.Time) (ok bool, err error) {
	err = b.update(func(s *state) error {
		if ok = unix(since) != 0 && now.Sub(time.Unix(s.Watched, 0)) <= watchedWithin && alive(s.Watcher); ok {
			s.health(worker).Page = since
		}
		return nil
	})
	return ok && err == nil, err
}

// HandedToManager reports the decision worker pane shows, in trusted state, as one handOver gave the live Manager:
// its pick is the Manager's to send until the worker moves on (a new @agent_since).
func HandedToManager(c *tmux.Client, pane, state string) (bool, error) {
	b, w, ok, err := BossOf(c, pane)
	if !ok || err != nil || !agent.Deciding(state, w.WaitingFor) {
		return false, err
	}
	if _, live, err := managerOver(c, b); !live || err != nil {
		return false, err
	}
	s, err := b.Box.locked()
	if err != nil {
		return false, err
	}
	h := s.Workers[w.Session]
	return h != nil && h.Handed != "" && h.Handed == w.Since, nil
}

// ManagerOver is managerOver for the boss session named boss.
func ManagerOver(c *tmux.Client, boss string) (Boss, bool, error) {
	return managerOver(c, Boss{Name: boss})
}

// managerOver is the Manager when it started or adopted boss b, or b is an open non-manager boss without
// @dev_started_by whose inbox isn't off, and the Manager is alive with its inbox on and its coordinator running.
func managerOver(c *tmux.Client, b Boss) (Boss, bool, error) {
	if b.Name == "" || b.Name == Manager {
		return Boss{}, false, nil
	}
	target := tmux.SessionTarget(b.Name)
	m, w, ok, err := BossOf(c, target)
	if !ok || err != nil || w.Herd == "" || m.Name != Manager {
		return Boss{}, false, err
	}
	a, err := control.Resolve(c, Manager)
	if control.NoAgent(err) {
		return Boss{}, false, nil
	}
	if err != nil {
		return Boss{}, false, err
	}
	// remain-on-exit keeps a crashed coordinator's pane
	dead, err := c.Run("display-message", "-p", "-t", a.Pane, "#{pane_dead}")
	if err != nil || strings.TrimSpace(dead) == "1" {
		return Boss{}, false, err
	}
	return m, true, nil
}

// asked is what pane's dialog asks (agent.Question.Ask), clipped, when its question (@agent_question) is the
// dialog on its screen (screen.ClaudeDialog): a tool auto mode approved since, or an earlier dialog of the
// turn, may have left another one; "" when none is.
func asked(c *tmux.Client, question, pane string) (string, error) {
	q, ok := agent.ParseQuestion(question)
	if !ok {
		return "", nil
	}
	out, err := c.Run("capture-pane", "-p", "-t", pane)
	if err != nil || !q.Shows(screen.ClaudeDialog(out)) {
		return "", err
	}
	if _, _, _, agy := screen.AgyPermission(out); agy && q.Command == "" && q.File == "" && q.URL == "" {
		return clean(agyPermissionMessage(q)), nil
	}
	return clean(q.Ask()), nil
}

// deliverNote queues n for b and delivers the inbox; a new prompt (event UserPromptSubmit) only resets the dedupe.
func deliverNote(c *tmux.Client, clk control.Clock, b Boss, w workerView, n Note, event string) error {
	if event == "UserPromptSubmit" {
		return b.Box.Forget(w.Session)
	}
	n.Outside = w.Outside != ""
	if n.Kind == Decision {
		// Record already moved @agent_since into this wait: two dialogs alike in one turn are two notes
		n.Key += "\x00" + w.Since
		if b.Name == Manager && coordinatorKind(c, tmux.SessionTarget(Manager)) == agent.Codex {
			n.DirectOnly = true
		}
	}
	var added bool
	gone, err := b.admit(c, func() (aerr error) {
		added, aerr = b.Box.Add(n, clk.Now())
		return aerr
	})
	if gone && err == nil {
		return AddPendingNote(b.socket, Manager, n)
	}
	if !added || err != nil {
		return err
	}
	return Deliver(c, clk, b)
}

// setNote records summary on pane (OptNote); "" unsets it.
func setNote(c *tmux.Client, pane, summary string) error {
	if summary == "" {
		_, err := c.Run("set-option", "-pu", "-t", pane, OptNote)
		return err
	}
	_, err := c.Run("set-option", "-p", "-t", pane, OptNote, summary)
	return err
}

// WaitsOn tells the boss that started the boss session pane is in (a boss under a boss) that item id of its list
// waits on the user: a WaitsOnYou note with the item's text and options, delivered. Nothing for a boss no boss
// started, or whose boss is gone or has its inbox off, nor for the manager an ask that goes to OpenBot; nor, unless news (a new item, or one given back), for one
// whose last note there within RepeatGap reads the same but for its counts (todo.Gist). queued reports the note in
// that boss's inbox, err then being its delivery's; noState why the note went without the item's state.
func WaitsOn(c *tmux.Client, clk control.Clock, pane string, id int, text string, options []string, news bool) (queued bool, noState, err error) {
	b, w, ok, err := BossOf(c, pane)
	if err != nil || w.Herd == "" {
		return false, nil, err
	}
	if !ok {
		if len(options) == 0 || w.Session == Manager || (w.StartedBy != "" && w.StartedBy != Manager) {
			return false, nil, nil
		}
		if off, oerr := bossInboxOff(c, pane); oerr != nil || off {
			return false, nil, oerr
		}
		if _, herr := c.Run("has-session", "-t", tmux.SessionTarget(Manager)); herr == nil {
			return false, nil, nil
		}
		socket, serr := serverSocket(c)
		if serr != nil || socket == "" {
			return false, nil, serr
		}
		if todo.BotOn(w.Session, socket) {
			return false, nil, nil
		}
		now, gist := clk.Now(), todo.Gist(text, options)
		state, noState := itemState(c, pane, id, text, now)
		askText := text + askOptions + strings.Join(options, " / ") + ")"
		if state != "" {
			state = clean(state) + ": "
		}
		askText = fmt.Sprintf("#%d %s", id, state) + clean(askText)
		// Deduped like Box.Tell: the same ask within RepeatGap once, again after it
		deliveryID := fmt.Sprintf("ask:%s:%d:%s:%d", w.Session, id, TextSum(gist), now.Unix()/int64(RepeatGap/time.Second))
		if news {
			deliveryID += ":" + strconv.FormatInt(now.UnixNano(), 10)
		}
		n := Note{
			Worker:     w.Session,
			Kind:       WaitsOnYou,
			Text:       askText,
			Key:        WaitsOnYou + "\x00" + strconv.FormatInt(now.UnixNano(), 10),
			Outside:    w.Outside != "",
			Item:       itemAsk,
			DeliveryID: deliveryID,
		}
		if noState == nil {
			n.AskText = text
		}
		f, _, derr := DeliverOnce(socket, Manager, "", deliveryID, func() (Fate, error) {
			aerr := AddPendingNote(socket, Manager, n)
			return Fate{Queued: aerr == nil}, aerr
		})
		return f.Queued, noState, derr
	}
	if b.Name == Manager && len(options) > 0 && todo.BotOn(w.Session, b.Box.socket) {
		return false, nil, nil
	}
	now, gist, raw := clk.Now(), todo.Gist(text, options), text
	// Still sent without its state: the item is on the list
	state, noState := itemState(c, pane, id, text, now)
	item := itemWork
	if len(options) > 0 {
		item = itemAsk
		text += askOptions + strings.Join(options, " / ") + ")"
	}
	// The state outside the clip: it never cuts the options
	if state != "" {
		state = clean(state) + ": "
	}
	text = fmt.Sprintf("#%d %s", id, state) + clean(text)
	// Each its own: an item given back with the same text is news again
	key := WaitsOnYou + "\x00" + strconv.FormatInt(now.UnixNano(), 10)
	n := Note{Worker: w.Session, Kind: WaitsOnYou, Text: text, Key: key, Outside: w.Outside != "", Item: item}
	if item == itemAsk && noState == nil {
		n.AskText = raw
	}
	var repeat bool
	gone, err := b.admit(c, func() (aerr error) {
		repeat, aerr = b.Box.Tell(n, id, gist, news, now)
		return aerr
	})
	if gone && err == nil {
		err = AddPendingNote(b.socket, Manager, n)
		return err == nil, noState, err
	}
	if repeat || err != nil {
		return false, nil, err
	}
	_, err = b.flush(c, clk)
	return true, noState, err
}

// itemState is the mark and who it waits on (todo.List.ItemState) of item id reading text on the list of the boss
// session pane is in, so a note about it names them as dev has them; "" with the error when the list can't say.
func itemState(c *tmux.Client, pane string, id int, text string, now time.Time) (string, error) {
	s, err := todo.ForPane(c, pane)
	if err != nil {
		return "", err
	}
	l, err := s.Read(now)
	if err != nil {
		return "", err
	}
	state, ok := l.ItemState(id, text)
	if !ok {
		return "", fmt.Errorf("#%d %q left the list", id, text)
	}
	return state, nil
}

// AnsweredUp tells the boss above, as WaitsOn, that the user answered ask it of the boss session pane is in, answer
// being the note that boss got: an AskAnswered note, its state after its number, so the boss above drops its question
// for it; noState says why that state isn't there.
func AnsweredUp(c *tmux.Client, clk control.Clock, pane string, it todo.Item, answer Note) (queued bool, noState, err error) {
	b, w, ok, err := BossOf(c, pane)
	if err != nil || w.Herd == "" {
		return false, nil, err
	}
	if !ok {
		// A closed manager drops the ask WaitsOn queued for it instead
		return false, nil, withdrawClosedManagerAsk(c, w.Session, it.ID)
	}
	if b.Name == Manager && todo.BotOn(w.Session, b.Box.socket) {
		return false, nil, nil
	}
	// The answered item itself: a list set since may give its number to another
	num, text := fmt.Sprintf("#%d ", it.ID), clean(answer.Text)
	if strings.HasPrefix(text, num) {
		// The state outside the clip
		text = num + clean(it.State()) + ": " + strings.TrimPrefix(text, num)
	} else {
		noState = fmt.Errorf("the note doesn't start with %q", num)
	}
	key := AskAnswered + "\x00" + strconv.FormatInt(clk.Now().UnixNano(), 10)
	gone, err := b.admit(c, func() error {
		_, err := b.Box.Add(Note{Worker: w.Session, Kind: AskAnswered, Text: text, Key: key}, clk.Now())
		return err
	})
	if err != nil {
		return false, noState, err
	}
	if gone {
		return false, nil, withdrawClosedManagerAsk(c, w.Session, it.ID)
	}
	_, err = b.flush(c, clk)
	return true, noState, err
}

// withdrawClosedManagerAsk drops worker's ask #id from the closed manager's pending queue once answered elsewhere.
func withdrawClosedManagerAsk(c *tmux.Client, worker string, id int) error {
	socket, err := serverSocket(c)
	if err != nil || socket == "" {
		return err
	}
	num := fmt.Sprintf("#%d ", id)
	return changePendingNotes(socket, Manager, func(all []Note) ([]Note, error) {
		return slices.DeleteFunc(all, func(n Note) bool {
			return n.Worker == worker && n.Kind == WaitsOnYou && n.Item == itemAsk && strings.HasPrefix(n.Text, num)
		}), nil
	})
}

// openCodeLimit reports an OpenCode worker's failed turn (its bridge gives status, type and message) at a limit: its
// 429, or words only a limit's text has; not a bare 429 or "quota", which an id or a context error may hold.
func openCodeLimit(raw json.RawMessage) bool {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return false
	}
	s = strings.ToLower(s)
	return strings.HasPrefix(s, "429 ") || slices.ContainsFunc([]string{"rate_limit", "rate limit", "resource_exhausted", "resource has been exhausted", "usage limit",
		"too many requests", "exceeded your current quota", "quota_exceeded", "quota exceeded", "allowance exceeded", "allowance used"},
		func(w string) bool { return strings.Contains(s, w) })
}
