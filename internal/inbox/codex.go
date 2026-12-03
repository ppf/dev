package inbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

// OptCodexThread and OptCodexTranscript are a Codex coordinator's pane options: the thread its hooks last reported,
// which codex queue takes, and the thread's rollout file.
const (
	OptCodexThread     = "@dev_codex_thread"
	OptCodexTranscript = "@dev_codex_transcript"
)

// maxSends caps how often one batch is queued to Codex: one still unseen after that goes to the paste.
const maxSends = 3

// maxSeen is how many ids of batches a Codex coordinator got the inbox keeps (Repeated).
const maxSeen = 20

// queueTimeout bounds a codex queue, which runs in the previews' Watch or a worker's hook.
const queueTimeout = 20 * time.Second

// codexQueue queues text into Codex thread; tests replace it.
var codexQueue = func(thread, text string) error {
	ctx, cancel := context.WithTimeout(context.Background(), queueTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, agent.Codex, "queue", "--thread", thread, "--message", text).CombinedOutput()
	if err != nil {
		return fmt.Errorf("codex queue: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// CodexHook records on a Codex coordinator's pane the thread and rollout its hook input names, or unsets them at
// state agent.Clear (its session ended); coordinator reports a coordinator's pane, any other is left alone.
func CodexHook(c *tmux.Client, pane, state string, input []byte) (coordinator bool, err error) {
	// herd.OptPane and herd.RoleCoordinator: herd imports this package
	role, err := c.Run("display-message", "-p", "-t", pane, "#{@dev_boss_pane}")
	if err != nil || strings.TrimSpace(role) != "coordinator" {
		return false, err
	}
	if state == agent.Clear {
		_, err = c.Run("set-option", "-pu", "-t", pane, OptCodexThread, ";", "set-option", "-pu", "-t", pane, OptCodexTranscript)
		return true, err
	}
	s := agent.HookSession(input)
	if s.ID == "" {
		return true, nil
	}
	_, err = c.Run("set-option", "-p", "-t", pane, OptCodexThread, s.ID, ";", "set-option", "-p", "-t", pane, OptCodexTranscript, s.Transcript)
	return true, err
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
// batch ExpireCodex found unseen. done=false leaves the notes to the paste: no thread known yet (no prompt reached
// that Codex), a batch lost maxSends times (PasteNext), or a failed queue (err), whose batch goes back first.
func sendCodex(c *tmux.Client, clk control.Clock, b Boss, a control.Agent, hold bool) (done bool, err error) {
	out, err := c.Run("display-message", "-p", "-t", a.Pane, "#{"+OptCodexThread+"}")
	thread := strings.TrimSpace(out)
	if err != nil || thread == "" {
		return false, err
	}
	text, paste, err := b.Box.TakeForCodex(clk.Now(), hold)
	if err != nil || paste {
		return false, err
	}
	if text == "" {
		return true, nil
	}
	if err := codexQueue(thread, text); err != nil {
		return false, errors.Join(fmt.Errorf("inbox: queue to %s: %w", b.Name, err), b.Box.Unsend())
	}
	return true, nil
}

// TakeForCodex is TakeForSend for a Codex coordinator: text is the batch to queue, a new one or the one in flight
// ExpireCodex marked for a resend, counted; "" while one is in flight or none is pending. paste reports pending notes
// left to the paste after a batch was lost (PasteNext).
func (b Box) TakeForCodex(now time.Time, hold bool) (text string, paste bool, err error) {
	err = b.update(func(s *state) error {
		if f := s.InFlight; f != nil {
			if f.Resend {
				f.Resend, f.Sends, f.At, text = false, f.Sends+1, now.Unix(), f.Text
			}
			return nil
		}
		if !s.due(now, hold) {
			return nil
		}
		if s.PasteNext {
			paste = true
			return nil
		}
		bt := s.take()
		s.Seq++
		id := fmt.Sprintf("b%d", s.Seq)
		text = codexText(bt, id)
		s.InFlight = &flight{Notes: bt.Notes, Dropped: bt.Dropped, At: now.Unix(), ID: id, Text: text, Sends: 1}
		return nil
	})
	return text, paste, err
}

// ExpireCodex is Expire for a batch queued to Codex: one unseen flightTimeout into the coordinator's rest that its
// rollout shows (shown, given its codexMark) counts as got; else it is queued again (sendCodex), up to maxSends, then
// put back for the paste, which lost reports. dev's own check, so a lost acknowledgement never repeats a batch.
func (b Box) ExpireCodex(now, rest time.Time, shown func(mark string) (bool, error)) (lost bool, err error) {
	s, err := b.locked()
	if err != nil {
		return false, err
	}
	f := s.InFlight
	if f == nil || f.Text == "" || f.Resend || rest.IsZero() || now.Unix()-max(rest.Unix(), f.At) < int64(flightTimeout.Seconds()) {
		return false, nil
	}
	got, err := shown(codexMark(f.ID))
	if err != nil {
		return false, err
	}
	err = b.update(func(s *state) error {
		g := s.InFlight
		switch {
		case g == nil || g.ID != f.ID:
		case got:
			s.seen(g.ID)
			s.InFlight = nil
		case g.Sends < maxSends:
			g.Resend = true
		default:
			s.restore(g.batch())
			s.InFlight, s.PasteNext, lost = nil, true, true
		}
		return nil
	})
	return lost, err
}

// inRollout is ExpireCodex's shown for the Codex coordinator in pane: whether its rollout file holds mark; no rollout
// recorded is false.
func inRollout(c *tmux.Client, pane string) func(mark string) (bool, error) {
	return func(mark string) (bool, error) {
		out, err := c.Run("display-message", "-p", "-t", pane, "#{"+OptCodexTranscript+"}")
		path := strings.TrimSpace(out)
		if err != nil || path == "" {
			return false, err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return false, fmt.Errorf("inbox: codex rollout: %w", err)
		}
		return bytes.Contains(data, []byte(mark)), nil
	}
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
