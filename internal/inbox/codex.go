package inbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/tmux"
)

// OptCodexThread, OptCodexTranscript, OptCodexBin and OptCodexHome are a Codex coordinator's pane options: the thread
// its hooks last reported, which codex queue takes, the thread's rollout file, and the codex its hooks found on its PATH
// (the previews' may lack it) and its CODEX_HOME ("" for the default; its login shell may set another than dev's).
const (
	OptCodexThread     = "@dev_codex_thread"
	OptCodexTranscript = "@dev_codex_transcript"
	OptCodexBin        = "@dev_codex_bin"
	OptCodexHome       = "@dev_codex_home"
)

// OptCodexSaved is a restored Codex coordinator's pane option: its thread, rollout, directory and home, for a save
// before the first prompt runs its hooks.
const OptCodexSaved = "@dev_codex_saved"

// maxSends caps how often one batch is queued to Codex: one still unseen after that goes to the paste.
const maxSends = 3

// maxSeen is how many ids of batches a Codex coordinator got the inbox keeps (Repeated).
const maxSeen = 200

// queueTimeout bounds a codex queue for ordinary batches; approvalQueueTimeout bounds it while holding approvals.json.lock.
const queueTimeout = 20 * time.Second

var approvalQueueTimeout = 5 * time.Second

// codexNotSent wraps codex queue errors where the child process never started (e.g. missing binary).
type codexNotSent struct{ error }

func (e codexNotSent) Unwrap() error { return e.error }

// codexQueue, when non-nil, overrides execCodexQueue in tests.
var codexQueue func(bin, home, thread, text string) error

func runCodexQueue(timeout time.Duration, bin, home, thread, text string) error {
	if codexQueue != nil {
		return codexQueue(bin, home, thread, text)
	}
	return execCodexQueue(timeout, bin, home, thread, text)
}

func execCodexQueue(timeout time.Duration, bin, home, thread, text string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "queue", "--thread", thread, "--message", text)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "CODEX_HOME=") })
	if home != "" {
		cmd.Env = append(cmd.Env, "CODEX_HOME="+home)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		if cmd.Process == nil {
			return codexNotSent{fmt.Errorf("codex queue: %w", err)}
		}
		return fmt.Errorf("codex queue: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// CodexHook records on a Codex coordinator's pane the thread and rollout its hook input names, or unsets them at
// state agent.Clear (its session ended); coordinator reports a coordinator's pane, any other is left alone.
func CodexHook(c *tmux.Client, pane, state string, input []byte) (coordinator bool, err error) {
	// herd.OptPane and herd.RoleCoordinator: herd imports this package
	out, err := c.Run("display-message", "-p", "-t", pane, "#{@dev_boss_pane}\t#{session_name}\t#{"+OptCodexHome+"}")
	role, session, recorded := splitTab3(strings.TrimSuffix(out, "\n"))
	if err != nil || role != "coordinator" {
		return false, err
	}
	if state == agent.Clear {
		var args []string
		name, readErr := c.Run("display-message", "-p", "-t", pane, "#{?"+OptCodexThread+",#{session_name},}")
		if strings.TrimSpace(name) == Manager {
			args = []string{"set-option", "-pF", "-t", pane, agent.OptEndedSession, "#{" + OptCodexThread + "}", ";",
				"set-option", "-pF", "-t", pane, agent.OptEndedTranscript, "#{" + OptCodexTranscript + "}", ";"}
		}
		_, err = c.Run(append(args, "set-option", "-pu", "-t", pane, OptCodexThread, ";", "set-option", "-pu", "-t", pane, OptCodexTranscript,
			";", "set-option", "-pu", "-t", pane, OptCodexSaved)...)
		return true, errors.Join(readErr, err)
	}
	s := agent.HookSession(input)
	if s.ID == "" {
		return true, nil
	}
	bin, err := exec.LookPath(agent.Codex)
	if err != nil {
		return true, err
	}
	args := []string{"set-option", "-p", "-t", pane, OptCodexThread, s.ID, ";", "set-option", "-p", "-t", pane, OptCodexTranscript, s.Transcript,
		";", "set-option", "-p", "-t", pane, OptCodexBin, bin}
	home := os.Getenv("CODEX_HOME")
	if session == Manager {
		if recorded != home {
			return true, errors.New("manager hook CODEX_HOME differs from launch")
		}
		if _, err := managerhome.LiveHistory(recorded, s.Transcript); err != nil {
			return true, err
		}
	} else {
		args = append(args, ";", "set-option", "-p", "-t", pane, OptCodexHome, home)
	}
	_, err = c.Run(args...)
	return true, err
}

// abandon marks a Codex batch whose notes go back to the inbox as seen: a copy queued before may still arrive, and
// its notes go again under another id or pasted.
func (s *state) abandon(f *flight) {
	if f.Text != "" && f.ID != "" {
		s.seen(f.ID)
	}
}

func (s *state) seen(id string) {
	s.Seen = append(s.Seen, id)
	if len(s.Seen) > maxSeen {
		s.Seen = slices.Clone(s.Seen[len(s.Seen)-maxSeen:])
	}
}

// codexMark starts batch id as a Codex coordinator gets it: in its prompt and, as is, in its rollout.
func codexMark(id string) string { return Header + " batch " + id + "," }

// codexText is bt as queued to a Codex coordinator under id: the id in its first line, and what to do with a batch
// it got before.
func codexText(bt Batch, id string) string {
	return strings.Replace(bt.String(), Header+" ", codexMark(id)+" ", 1) + "\n(from dev's boss inbox, batch " + id +
		": dev may deliver it again when it can't tell you got it; if you acted on " + id + " already, it is done: don't act on it again)"
}

// sendCodex queues b's pending notes into the Codex thread of a's pane, one batch in flight at a time, and again a
// batch ExpireCodex found unseen. done=false leaves the notes to the paste: no thread known (no prompt reached that
// Codex yet, or its session ended), a batch lost maxSends times (PasteNext), a new urgent note waiting while a Codex
// batch is in flight, or a failed queue (err), whose batch goes back first.
func sendCodex(c *tmux.Client, clk control.Clock, b Boss, a control.Agent, hold bool) (done bool, err error) {
	out, err := c.Run("display-message", "-p", "-t", a.Pane, "#{"+OptCodexThread+"}\t#{"+OptCodexBin+"}\t#{"+OptCodexHome+"}")
	thread, bin, home := splitTab3(strings.TrimRight(out, "\n"))
	if err != nil {
		return b.Name == Manager, err
	}
	if b.Name == Manager {
		if err := managerhome.Check(home); err != nil {
			return true, err
		}
	}
	if thread == "" || bin == "" {
		// Nowhere to queue it (its session ended): a batch due again goes back for the paste
		return false, b.Box.unsendIf(func(f *flight) bool { return f.Resend })
	}
	q, paste, err := b.Box.takeForCodex(clk.Now(), hold, thread)
	if err != nil || paste {
		return false, err
	}
	if q.Text == "" {
		return true, nil
	}
	same := func(f *flight) bool { return f.ID == q.ID && f.Sends == q.Sends }
	q, droppedIDs, droppedAny, ferr := b.filterStoppedCodex(q)
	if ferr != nil {
		return false, errors.Join(ferr, b.Box.unsendIf(same))
	}
	if droppedAny {
		confirmStoppedHandoffs(b.socket, droppedIDs)
		if q.Text == "" {
			return true, nil
		}
	}
	if b.Name == Manager {
		if !strings.HasPrefix(q.ID, managerBatchPrefix(b.Box.session, thread)) {
			return true, errors.Join(errors.New("inbox: manager queue thread changed"), b.Box.unsendIf(same))
		}
		if ok, err := b.codexOwner(c, a.Pane, thread); !ok || err != nil {
			return true, errors.Join(errors.New("inbox: manager queue owner changed"), err, b.Box.unsendIf(same))
		}
	}
	// As send does before its batch goes
	if err := control.MarkSent(c, a.Pane, q.Text); err != nil {
		return false, errors.Join(err, b.Box.unsendIf(same))
	}
	limit := 1
	for i := 0; i < limit; i++ {
		// Read approval IDs before acquiring approvals.json.lock (lock order: inbox -> approvals).
		var aids []string
		if b.socket != "" {
			s, serr := b.Box.locked()
			if serr != nil {
				return false, errors.Join(serr, b.Box.unsendIf(same))
			}
			if s.InFlight == nil || s.InFlight.ID != q.ID {
				return true, nil
			}
			if i == 0 {
				limit = len(s.InFlight.Notes) + 1
			}
			aids = BatchApprovalIDs(s.InFlight.batch())
		}
		if len(aids) == 0 {
			if err := runCodexQueue(queueTimeout, bin, home, thread, q.Text); err != nil {
				// Only this attempt: another delivery may have put the next batch in flight meanwhile
				return false, errors.Join(fmt.Errorf("inbox: queue to %s: %w", b.Name, err), b.Box.unsendIf(same))
			}
			return true, nil
		}
		store, oerr := OpenHandoffs(b.socket)
		if oerr != nil {
			return false, errors.Join(oerr, b.Box.unsendIf(same))
		}
		var attempted bool
		var transportErr error
		blocked, qerr := store.WithBatchApprovalLock(b.Name, aids, clk.Now, func() (bool, error) {
			transportErr = runCodexQueue(approvalQueueTimeout, bin, home, thread, q.Text)
			// Process never started (codexNotSent) is proven not sent; any post-start error or timeout is unknown.
			attempted = !errors.As(transportErr, new(codexNotSent))
			return attempted, transportErr
		})
		if len(blocked) > 0 {
			var unconfirmed []Note
			var derr error
			q, unconfirmed, derr = b.dropCodexBlockedApprovals(q, blocked)
			rerr := b.reportUnconfirmedApprovals(c, clk, unconfirmed)
			if derr != nil {
				return false, errors.Join(derr, rerr, b.Box.unsendIf(same))
			}
			if q.Text == "" {
				return true, rerr
			}
			if rerr != nil {
				return false, errors.Join(rerr, b.Box.unsendIf(same))
			}
			continue
		}
		if qerr != nil {
			if !attempted {
				return false, errors.Join(fmt.Errorf("inbox: queue to %s: %w", b.Name, qerr), b.Box.unsendIf(same))
			}
			if transportErr == nil {
				return true, fmt.Errorf("inbox: queue to %s: %w", b.Name, qerr)
			}
			dropped, keptNonApproval, uerr := b.Box.unsendWithoutApprovals(same)
			return !keptNonApproval, errors.Join(fmt.Errorf("inbox: queue to %s: %w", b.Name, qerr), uerr, b.dropPendingKeys(noteKeys(dropped)), b.reportUnconfirmedApprovals(c, clk, dropped))
		}
		return true, nil
	}
	return false, errors.Join(errors.New("inbox: approval filter loop exhausted"), b.Box.unsendIf(same))
}

func (b Boss) dropCodexBlockedApprovals(q attempt, blocked map[string]ApprovalBlockReason) (attempt, []Note, error) {
	if len(blocked) == 0 {
		return q, nil, nil
	}
	dropIDs := make(map[string]bool, len(blocked))
	for id := range blocked {
		dropIDs[id] = true
	}
	var droppedKeys []string
	var unconfirmed []Note
	err := b.Box.update(func(st *state) error {
		f := st.InFlight
		if f == nil || f.ID != q.ID {
			return nil
		}
		for _, n := range f.Notes {
			if aid := strings.TrimSpace(n.ApprovalID); aid != "" && blocked[aid] == BlockAlreadySent {
				unconfirmed = append(unconfirmed, n)
			}
		}
		kept, _, keys, anyDropped := splitWithdrawnNotes(f.Notes, nil, dropIDs)
		if !anyDropped {
			return nil
		}
		droppedKeys = keys
		f.Notes = kept
		if slices.ContainsFunc(f.Notes, func(n Note) bool { return !n.quiet() }) {
			f.Text = codexText(f.batch(), f.ID)
			q.Text = f.Text
			return nil
		}
		st.abandon(f)
		st.restore(f.batch())
		st.InFlight = nil
		q.Text = ""
		return nil
	})
	return q, unconfirmed, errors.Join(err, b.dropPendingKeys(droppedKeys))
}

// filterStoppedCodex removes notes whose HandoffID has been marked FalseStart or whose ApprovalID has been revoked
// from the in-flight Codex batch q before codexQueue sends it, updating q.Text (or clearing it if no awake notes remain)
// and pending.json.
func (b Boss) filterStoppedCodex(q attempt) (attempt, []string, bool, error) {
	if q.Text == "" || b.socket == "" {
		return q, nil, false, nil
	}
	s, err := b.Box.locked()
	if err != nil || s.InFlight == nil || s.InFlight.ID != q.ID {
		return q, nil, false, err
	}
	bt := s.InFlight.batch()
	hids := BatchHandoffIDs(bt)
	aids := BatchApprovalIDs(bt)
	if len(hids) == 0 && len(aids) == 0 {
		return q, nil, false, nil
	}
	store, err := OpenHandoffs(b.socket)
	if err != nil {
		return q, nil, false, err
	}
	stopped, err := store.stoppedSet(hids)
	if err != nil {
		return q, nil, false, err
	}
	revoked, err := store.revokedApprovalSet(aids)
	if err != nil {
		return q, nil, false, err
	}
	if len(stopped) == 0 && len(revoked) == 0 {
		return q, nil, false, nil
	}
	var droppedIDs []string
	var droppedKeys []string
	droppedAny := false
	err = b.Box.update(func(st *state) error {
		f := st.InFlight
		if f == nil || f.ID != q.ID {
			return nil
		}
		kept, ids, keys, anyDropped := splitWithdrawnNotes(f.Notes, stopped, revoked)
		if !anyDropped {
			return nil
		}
		droppedAny = true
		droppedIDs, droppedKeys = ids, keys
		f.Notes = kept
		if slices.ContainsFunc(f.Notes, func(n Note) bool { return !n.quiet() }) {
			f.Text = codexText(f.batch(), f.ID)
			q.Text = f.Text
			return nil
		}
		st.abandon(f)
		st.restore(f.batch())
		st.InFlight = nil
		q.Text = ""
		return nil
	})
	return q, droppedIDs, droppedAny, errors.Join(err, b.dropPendingKeys(droppedKeys))
}

// unsendIf is Unsend for a batch in flight that match takes.
func (b Box) unsendIf(match func(*flight) bool) error {
	return b.update(func(s *state) error {
		if f := s.InFlight; f != nil && match(f) {
			s.abandon(f)
			s.restore(f.batch())
			s.InFlight = nil
		}
		return nil
	})
}

// resending reports a batch in flight that ExpireCodex marked to be queued again.
func (b Box) resending() (bool, error) {
	s, err := b.locked()
	return s.InFlight != nil && s.InFlight.Resend, err
}

// attempt is one queue of a Codex batch: its id, text and count of sends with it.
type attempt struct {
	ID, Text string
	Sends    int
}

// splitTab3 is s's first three tab-separated fields.
func splitTab3(s string) (a, b, c string) {
	a, rest, _ := strings.Cut(s, "\t")
	b, c, _ = strings.Cut(rest, "\t")
	return a, b, c
}

// TakeForCodex is TakeForSend for a Codex coordinator: q is the batch to queue, a new one or the one in flight
// ExpireCodex marked for a resend, counted; no Text while one is in flight or none is due. paste reports pending notes
// left to the paste after a batch was lost (PasteNext) or when an urgent note waits while a Codex batch is in flight.
// Managers require sendCodex's thread.
func (b Box) TakeForCodex(now time.Time, _ bool) (q attempt, paste bool, err error) {
	if b.manager {
		return attempt{}, false, errors.New("inbox: manager queue requires a thread")
	}
	return b.takeForCodex(now, false, "")
}

func (b Box) takeForCodex(now time.Time, _ bool, thread string) (q attempt, paste bool, err error) {
	err = b.update(func(s *state) error {
		if s.Held != nil {
			return nil
		}
		if f := s.InFlight; f != nil {
			if f.Resend {
				f.Resend, f.Sends, f.At = false, f.Sends+1, now.Unix()
				q = attempt{ID: f.ID, Text: f.Text, Sends: f.Sends}
			} else if s.codexInFlight() && s.hasUrgent(b.manager) {
				paste = true
			}
			return nil
		}
		if !s.due(now, b.manager) {
			return nil
		}
		if s.PasteNext {
			paste = true
			return nil
		}
		bt := s.take()
		s.Seq++
		prefix := "b"
		if b.manager {
			prefix = managerBatchPrefix(b.session, thread)
		}
		id := prefix + fmt.Sprint(s.Seq)
		q = attempt{ID: id, Text: codexText(bt, id), Sends: 1}
		s.InFlight = &flight{Notes: bt.Notes, Dropped: bt.Dropped, DroppedIn: bt.DroppedIn, At: now.Unix(), ID: id, Text: q.Text, Sends: 1}
		return nil
	})
	return q, paste, err
}

// ExpireCodex is Expire for a batch queued to Codex: one unseen flightTimeout into the coordinator's rest that its
// rollout shows (shown, given its codexMark) counts as got; else it is queued again (sendCodex), up to maxSends, then
// put back for the paste, which lost reports. dev's own check: a batch Codex got isn't queued again for a lost
// acknowledgement. Notes carrying an ApprovalID are never retried or pasted after an unknown delivery outcome.
func (b Box) ExpireCodex(now, rest time.Time, shown func(mark string) (bool, error)) (lost bool, err error) {
	lost, _, err = b.expireCodexWithDropped(now, rest, shown)
	return lost, err
}

func (b Box) expireCodexWithDropped(now, rest time.Time, shown func(mark string) (bool, error)) (lost bool, dropped []Note, err error) {
	s, err := b.locked()
	if err != nil {
		return false, nil, err
	}
	f := s.InFlight
	if f == nil || f.Text == "" || f.Resend || rest.IsZero() || now.Unix()-max(rest.Unix(), f.At) < int64(flightTimeout.Seconds()) {
		return false, nil, nil
	}
	// A rollout it can't read counts as not shown, so the batch still goes again or to the paste
	var got bool
	var serr error
	// A rejected manager prompt can also appear in the rollout. Only its hook can confirm receipt.
	if !b.manager {
		got, serr = shown(codexMark(f.ID))
	}
	err = b.update(func(s *state) error {
		g := s.InFlight
		switch {
		case g == nil || g.ID != f.ID || g.Sends != f.Sends || g.Resend:
		case got:
			s.seen(g.ID)
			s.InFlight = nil
		case g.Sends < maxSends:
			_, dropped = stripApprovalNotes(g.Notes)
			g.Resend = true
			s.withdrawFlight(func(n Note) bool { return n.Gone || strings.TrimSpace(n.ApprovalID) != "" })
		default:
			s.abandon(g)
			src := g.batch()
			src.Notes, dropped = stripApprovalNotes(src.Notes)
			if len(src.Notes) > 0 || src.Dropped > 0 {
				s.restore(src)
				s.PasteNext = true
			}
			s.InFlight, lost = nil, true
		}
		return nil
	})
	return lost, dropped, errors.Join(serr, err)
}

// inRollout is ExpireCodex's shown for the Codex coordinator in pane: whether a user message in its rollout file starts
// with mark (rolloutPrompt), not a quote of it in a reply or a tool's output; no rollout recorded, or its file gone
// (archived), is false.
func (b Boss) inRollout(c *tmux.Client, pane string) func(mark string) (bool, error) {
	return func(mark string) (bool, error) {
		out, err := c.Run("display-message", "-p", "-t", pane, "#{"+OptCodexTranscript+"}\t#{"+OptCodexHome+"}")
		path, home, _ := strings.Cut(strings.TrimSuffix(out, "\n"), "\t")
		if err != nil || path == "" {
			return false, err
		}
		if b.Name == Manager {
			path, err = managerhome.LiveHistory(home, path)
			if err != nil || path == "" {
				return false, err
			}
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("inbox: codex rollout: %w", err)
		}
		for line := range bytes.Lines(data) {
			if bytes.Contains(line, []byte(mark)) && strings.HasPrefix(strings.TrimSpace(rolloutPrompt(line)), mark) {
				return true, nil
			}
		}
		return false, nil
	}
}

// rolloutPrompt is the text of a Codex rollout line holding a user message, "" for any other line: a response_item of
// role user, or a user_message event.
func rolloutPrompt(line []byte) string {
	var l struct {
		Type    string
		Payload struct {
			Type, Role, Message string
			Content             json.RawMessage
		}
	}
	if json.Unmarshal(line, &l) != nil {
		// A line it can't read credits nothing: the batch is queued again, and a repeat is blocked
		return ""
	}
	switch {
	case l.Type == "event_msg" && l.Payload.Type == "user_message":
		return l.Payload.Message
	case l.Type == "response_item" && l.Payload.Role == "user":
		var parts []struct{ Text string }
		_ = json.Unmarshal(l.Payload.Content, &parts)
		var text strings.Builder
		for _, p := range parts {
			text.WriteString(p.Text)
		}
		return text.String()
	}
	return ""
}

func managerBatchPrefix(session, thread string) string {
	return "bm" + pendingPairHash(session, thread) + "-"
}

func (b Boss) codexOwner(c *tmux.Client, pane, thread string) (bool, error) {
	type owner struct {
		Socket  string `tmux:"socket_path"`
		ID      string `tmux:"session_id"`
		Created string `tmux:"session_created"`
		Name    string `tmux:"session_name"`
		Role    string `tmux:"@dev_boss_pane"`
		Kind    string `tmux:"@dev_boss_agent"`
		Thread  string `tmux:"@dev_codex_thread"`
		Home    string `tmux:"@dev_codex_home"`
	}
	v, err := tmux.Display[owner](c, pane)
	if err == nil {
		err = managerhome.Check(v.Home)
	}
	return v.Name == Manager && v.Socket == b.socket && v.ID+"-"+v.Created == b.Box.session &&
		v.Role == "coordinator" && v.Kind == agent.Codex && thread != "" && v.Thread == thread, err
}

// ManagerBatch reports a queued manager prompt, which must never register its own destination.
func ManagerBatch(input []byte) bool {
	var e bossEvent
	return json.Unmarshal(input, &e) == nil && e.managerBatch()
}

func (e bossEvent) managerBatch() bool {
	return e.Name == "UserPromptSubmit" && strings.HasPrefix(strings.TrimSpace(e.Prompt), Header+" batch bm")
}

func acceptManagerBatch(c *tmux.Client, pane, thread, prompt string) (bool, error) {
	if pane == "" || thread == "" {
		return false, nil
	}
	b, ok, err := Coordinator(c, pane)
	if !ok || err != nil || b.Name != Manager {
		return false, err
	}
	accepted := false
	err = b.Box.update(func(s *state) error {
		f := s.InFlight
		if f == nil || !strings.HasPrefix(f.ID, managerBatchPrefix(b.Box.session, thread)) || f.Text != prompt {
			return nil
		}
		if ok, err := b.codexOwner(c, pane, thread); !ok || err != nil {
			return err
		}
		s.seen(f.ID)
		s.InFlight = nil
		accepted = true
		return nil
	})
	return accepted && err == nil, err
}

// RepeatBlock blocks duplicate Codex batches and manager batches without a verified owner, exact text and saved receipt.
func RepeatBlock(c *tmux.Client, pane string, input []byte) (out string, err error) {
	var e bossEvent
	if json.Unmarshal(input, &e) != nil || e.Name != "UserPromptSubmit" {
		return "", nil
	}
	if e.managerBatch() {
		if pane != "" {
			if block, err := managerContextBlock(c, pane, true); block != "" {
				return block, err
			}
		}
		ok, err := acceptManagerBatch(c, pane, agent.HookSession(input).ID, strings.TrimSpace(e.Prompt))
		if !ok {
			return `{"decision":"block","reason":"dev: manager batch already received or owner unconfirmed"}`, err
		}
		return "", nil
	}
	b, ok, err := Coordinator(c, pane)
	if b.Name == Manager || !ok || err != nil {
		if block, berr := managerContextBlock(c, pane, b.Name == Manager); block != "" {
			return block, errors.Join(err, berr)
		}
	}
	if !ok || err != nil {
		return "", err
	}
	id, repeat, err := b.Box.Repeated(e.Prompt)
	if !repeat || err != nil {
		return "", err
	}
	data, err := json.Marshal(map[string]any{"decision": "block", "reason": "dev: inbox batch " + id + " arrived before and was handled: this copy is dropped"})
	return string(data), err
}

// Repeated reports prompt, a Codex coordinator's, as a batch it got before (its id among Seen, not the one in
// flight): a second delivery of it, which its hook blocks.
func (b Box) Repeated(prompt string) (id string, repeat bool, err error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(prompt), Header+" batch ")
	if !ok {
		return "", false, nil
	}
	id, _, _ = strings.Cut(rest, ",")
	s, err := b.locked()
	if err != nil {
		return "", false, err
	}
	return id, slices.Contains(s.Seen, id) && (s.InFlight == nil || s.InFlight.ID != id), nil
}
