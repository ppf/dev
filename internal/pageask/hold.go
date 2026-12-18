package pageask

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Limit is how long a question waits on the page before its dialog opens in the terminal.
const Limit = 24 * time.Hour

// reloadGrace is how long a hook whose dev serve went away looks for the next one: a reload takes a moment.
var reloadGrace = 8 * time.Second

// Waiting is a question, or an approval, a hook asks on the page.
type Waiting struct {
	Dir          string // dev serve's
	Socket, Pane string
	ID           string
	Input        json.RawMessage
	// Approval: Input is a Codex approval of a command that runs in Cwd, not a question.
	Approval bool
	Cwd      string
	// OnHeld runs once, when the page first has the question.
	OnHeld func()
	// Take hands the hook's output to the agent; only then the page hears that the answer counts.
	Take func(output []byte) error
}

// Hold asks w's question on the page and waits for the answer, at most until ctx ends. let is why its dialog is to open in
// the terminal instead (Let…, or "" with nobody to say one); answered is whether Take had the answer.
func Hold(ctx context.Context, w Waiting) (answered bool, let string, err error) {
	call, err := parse(w.kind(), w.ID, w.Input, w.Cwd)
	if err != nil {
		return false, LetRefused, err
	}
	at := time.Now()
	var lost time.Time // when the last dev serve went away
	for {
		c, err := dial(ctx, w.Dir)
		if err == nil {
			var held bool
			answered, let, held, err = wait(ctx, c, call, w, at)
			if answered || let != "" || ctx.Err() != nil {
				return answered, let, err
			}
			if held {
				lost = time.Now()
				w.OnHeld = nil
			}
		}
		if lost.IsZero() || time.Since(lost) >= reloadGrace {
			return false, "", err
		}
		select {
		case <-ctx.Done():
			return false, "", nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// kind is what w's hold says it asks: kindApproval, or none for a question.
func (w Waiting) kind() string {
	if w.Approval {
		return kindApproval
	}
	return ""
}

func dial(ctx context.Context, dir string) (*conn, error) {
	c, err := (&net.Dialer{Timeout: sayWait}).DialContext(ctx, "unix", filepath.Join(dir, socketFile))
	if err != nil {
		return nil, err
	}
	return newConn(c), nil
}

// wait is one dev serve's hold of call; held is whether it took the call in.
func wait(ctx context.Context, c *conn, call Call, w Waiting, at time.Time) (answered bool, let string, held bool, err error) {
	defer func() { _ = c.Close() }()
	defer context.AfterFunc(ctx, func() { _ = c.Close() })()
	if err := c.say(message{Op: "hold", Kind: w.kind(), Socket: w.Socket, Pane: w.Pane, ID: w.ID, Input: w.Input, Cwd: w.Cwd, At: at.Unix(), Pid: os.Getpid()}); err != nil {
		return false, "", false, err
	}
	quiet := sayWait
	for {
		_ = c.SetReadDeadline(time.Now().Add(quiet))
		m, err := c.hear()
		if err != nil {
			return false, "", held, err
		}
		switch {
		case m.Let != "":
			return false, m.Let, held, nil
		case m.Held && !held:
			held, quiet = true, deadAfter
			if w.OnHeld != nil {
				w.OnHeld()
			}
		case m.Digest != "":
			took := m.Digest == call.Digest
			if took {
				err = take(call, m, w.Take)
				took = err == nil
			}
			_ = c.say(message{Took: &took}) // the answer counts either way; the page then says it doesn't know
			if !took {
				return false, LetRefused, held, err // asked again, Claude could hear two answers
			}
			return true, "", held, err
		}
	}
}

// take hands the agent the output that answers call as m says: a question with its picks, an approval with allow or
// deny. An answer of the other kind is none: picks never allow a command.
func take(call Call, m message, hand func(output []byte) error) error {
	if (call.Approval != nil) != (m.Allow != nil) {
		return ErrKind
	}
	if call.Approval != nil {
		out, err := call.Decision(*m.Allow)
		if err != nil {
			return err
		}
		return hand(out)
	}
	answers, err := call.Answers(m.Picks)
	if err != nil {
		return err
	}
	out, err := call.Output(answers)
	if err != nil {
		return err
	}
	return hand(out)
}

// NoServe reports whether err is a dial's with no dev serve to take questions.
func NoServe(err error) bool {
	// The last: a path too long for a socket
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EINVAL)
}

// List is the questions the dev serve on dir holds; none without one.
func List(dir string) ([]Held, error) {
	c, err := dial(context.Background(), dir)
	if NoServe(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	if err := c.say(message{Op: "list"}); err != nil {
		return nil, err
	}
	_ = c.SetReadDeadline(time.Now().Add(sayWait))
	m, err := c.hear()
	return m.Holding, err
}
