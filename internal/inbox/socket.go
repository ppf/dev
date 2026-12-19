package inbox

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

// sendTimeout bounds a send over Claude's messaging socket, which runs in a worker's hook or the previews' Watch.
const sendTimeout = 2 * time.Second

// socketNotSent wraps errors from Send that occurred before any bytes were written to Claude's socket.
type socketNotSent struct{ error }

func (e socketNotSent) Unwrap() error { return e.error }

// socketSend is the transport used by send(); tests replace it to inject socketNotSent or post-write errors.
var socketSend = Send

// Send posts text as one message to the Claude session listening on sock (Claude Code's cross-session messaging:
// newline-delimited JSON over a unix socket). It sends no auth line, which a local sender on macOS and Linux
// doesn't need, and Claude sends no reply.
func Send(sock, text string) error {
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
	data, err := json.Marshal(map[string]any{
		"type":    "user",
		"message": map[string]string{"role": "user", "content": text},
		"uuid":    fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]),
	})
	if err != nil {
		return socketNotSent{err}
	}
	conn, err := net.DialTimeout("unix", sock, sendTimeout)
	if err != nil {
		return socketNotSent{err}
	}
	// Once written, the message is Claude's: a failed close mustn't make it go out again
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(sendTimeout)); err != nil {
		return socketNotSent{err}
	}
	_, err = conn.Write(append(data, '\n'))
	return err
}

// prompting are the permission modes in which Claude shows a message at once. A session in bypassPermissions, or
// in plan mode where bypass is available, holds it behind a dialog that drops it after 5 minutes.
var prompting = []string{"default", "auto", "acceptEdits"}

// messaging is a pane's Claude messaging socket and permission mode, as its hooks recorded them.
type messaging struct {
	Socket string `tmux:"@agent_socket"`
	Mode   string `tmux:"@agent_mode"`
}

// socketOf is a's messaging socket when a is a Claude in a prompting mode, else "".
func socketOf(c *tmux.Client, a control.Agent) (string, error) {
	if a.Label != "Claude" {
		return "", nil
	}
	out, err := c.Run("display-message", "-p", "-t", a.Pane, tmux.Format[messaging]())
	if err != nil {
		return "", err
	}
	rows, err := tmux.Parse[messaging](out)
	if err != nil || len(rows) != 1 || !slices.Contains(prompting, rows[0].Mode) {
		return "", err
	}
	return rows[0].Socket, nil
}

// send sends b's due notes (hold as Box.Due) over a's messaging socket (socketOf), one batch in flight at a time, without
// waiting for an idle coordinator or an empty input box: Claude shows a message between tool calls, and leaves
// a draft alone. done=false leaves the notes to the paste: no socket, a lost batch (PasteNext), or a failed send
// (err), whose batch goes back first.
func send(c *tmux.Client, clk control.Clock, b Boss, a control.Agent, hold bool) (done bool, err error) {
	if a.Label == "Codex" {
		return sendCodex(c, clk, b, a, hold)
	}
	sock, err := socketOf(c, a)
	if sock == "" || err != nil {
		return false, err
	}
	bt, paste, err := b.Box.TakeForSend(clk.Now(), hold)
	if err != nil || paste {
		return false, err
	}
	if len(bt.Notes) == 0 {
		// A batch in flight, or nothing due
		return true, nil
	}
	same := func(f *flight) bool { return f.ID == bt.id }
	bt, droppedIDs, droppedAny, ferr := b.filterStoppedBatch(bt)
	if ferr != nil {
		return false, errors.Join(ferr, b.Box.unsendIf(same))
	}
	if droppedAny {
		confirmStoppedHandoffs(b.socket, droppedIDs)
		if empty, ferr := b.finishEmptyOrQuiet(bt, true); empty || ferr != nil {
			return true, ferr
		}
	}
	// Before the batch goes: a close by dev itself must not take the boss in the moment before its hook counts it
	if err := control.MarkSent(c, a.Pane, bt.Message()); err != nil {
		return false, errors.Join(err, b.Box.unsendIf(same))
	}
	for range len(bt.Notes) + 1 {
		hids := BatchHandoffIDs(bt)
		if len(hids) > 0 {
			if curP, pok := readPanePrompts(c, a.Pane); pok {
				MarkBossActiveHandoffs(c, a.Pane, hids, curP+1)
			}
		}
		aids := BatchApprovalIDs(bt)
		var attempted bool
		var transportErr error
		blocked, sendErr := b.withBatchApprovals(bt, clk.Now, func() (bool, error) {
			transportErr = socketSend(sock, bt.Message())
			attempted = !errors.As(transportErr, new(socketNotSent))
			return attempted, transportErr
		})
		if len(blocked) > 0 {
			if len(hids) > 0 {
				ClearBossActiveHandoff(c, a.Pane)
			}
			var unconfirmed []Note
			var derr error
			bt, unconfirmed, derr = b.dropBlockedApprovals(bt, blocked)
			rerr := b.reportUnconfirmedApprovals(c, clk, unconfirmed)
			if derr != nil {
				return false, errors.Join(derr, rerr, b.Box.unsendIf(same))
			}
			if empty, ferr := b.finishEmptyOrQuiet(bt, true); empty || ferr != nil {
				return true, errors.Join(rerr, ferr)
			}
			if rerr != nil {
				return false, errors.Join(rerr, b.Box.unsendIf(same))
			}
			continue
		}
		if sendErr != nil {
			if len(aids) > 0 && attempted && transportErr == nil {
				return true, fmt.Errorf("inbox: send to %s: %w", sock, sendErr)
			}
			if len(hids) > 0 {
				ClearBossActiveHandoff(c, a.Pane)
			}
			if len(aids) > 0 && attempted {
				// Unknown outcome after writing to the socket: SentAt is stamped; never retry approval notes.
				dropped, keptNonApproval, uerr := b.Box.unsendWithoutApprovals(same)
				return !keptNonApproval, errors.Join(fmt.Errorf("inbox: send to %s: %w", sock, sendErr), uerr, b.dropPendingKeys(noteKeys(dropped)), b.reportUnconfirmedApprovals(c, clk, dropped))
			}
			return false, errors.Join(fmt.Errorf("inbox: send to %s: %w", sock, sendErr), b.Box.unsendIf(same))
		}
		return true, nil
	}
	return false, errors.Join(errors.New("inbox: approval filter loop exhausted"), b.Box.unsendIf(same))
}
