package inbox

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/tmux"
)

var (
	errDayOwner         = errors.New("manager day owner changed or unavailable")
	errDayBusy          = errors.New("manager day delivery deferred: inbox or pane busy")
	errDayEffectUnknown = errors.New("manager morning effect unconfirmed: reconcile before retrying")
	errDayDone          = errors.New("manager morning effect already complete")
)

// Serialize terminal input with ordinary deliveries, without blocking hooks on the inbox state lock.
func (b Box) lockDispatch() (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(b.path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(b.path+".dispatch.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errDayBusy
		}
		return nil, err
	}
	return f, nil
}

type dayStamp struct {
	Socket       string `tmux:"socket_path"`
	ID           string `tmux:"session_id"`
	Created      string `tmux:"session_created"`
	Name         string `tmux:"session_name"`
	Role         string `tmux:"@dev_boss_pane"`
	Conversation string `tmux:"@agent_session"`
	Off          string `tmux:"@dev_boss_inbox"`
}

// Even ordinary notes accompanying a day prompt must survive a hook dying before HookPrinted.
func (t dayTarget) takeWithDay(c *tmux.Client, current Box) (Batch, error) {
	if current != t.boss.Box {
		return Batch{}, errDayOwner
	}
	if _, err := t.checkOwner(c); err != nil {
		return Batch{}, err
	}
	var bt Batch
	err := t.boss.Box.update(func(s *state) error {
		if s.Held != nil || len(s.Notes) == 0 {
			return nil
		}
		stamp, err := tmux.Display[dayStamp](c, t.pane)
		if err != nil {
			return err
		}
		if stamp.Socket != current.socket || stamp.ID+"-"+stamp.Created != current.session || stamp.Name != Manager || stamp.Role != "coordinator" || stamp.Conversation != t.conversation || stamp.Off == "off" {
			return errDayOwner
		}
		bt = s.take()
		bt.id = batchID("h")
		s.Held = bt.flight(time.Now())
		s.Held.PID = os.Getpid()
		return nil
	})
	if err != nil {
		return Batch{}, err
	}
	return bt, nil
}

type dayTarget struct {
	boss               Boss
	pane, conversation string
}

// A late hook can confirm its own delivery, but may not take its successor's notes.
func (t dayTarget) accept(c *tmux.Client, prompt string) error {
	if err := t.boss.Box.receiveDay(t.pane, t.conversation, prompt); err != nil {
		return err
	}
	_, err := t.checkOwner(c)
	return err
}

func (t dayTarget) checkOwner(c *tmux.Client) (control.Status, error) {
	b := t.boss
	if b.Name != Manager || !b.Box.manager || b.socket == "" || b.socket != b.Box.socket || b.Box.session == "" || t.conversation == "" {
		return control.Status{}, errDayOwner
	}
	a, err := control.Resolve(c, Manager)
	if err != nil {
		return control.Status{}, err
	}
	if a.Pane != t.pane {
		return control.Status{}, errDayOwner
	}
	v, err := view(c, t.pane)
	if err != nil {
		return control.Status{}, err
	}
	if v.Name != Manager || v.Herd != "1" || v.Off == "off" || v.Socket != b.socket || v.ID+"-"+v.Created != b.Box.session {
		return control.Status{}, errDayOwner
	}
	role, err := c.Run("display-message", "-p", "-t", t.pane, "#{@dev_boss_pane}")
	if err != nil || strings.TrimSpace(role) != "coordinator" {
		return control.Status{}, errors.Join(errDayOwner, err)
	}
	st, err := control.ReadStatus(c, t.pane)
	if err != nil {
		return st, err
	}
	if st.Session != t.conversation || st.Trusted() == "" {
		return st, errDayOwner
	}
	return st, nil
}

func (t dayTarget) ready(c *tmux.Client, now time.Time, draft string) (control.Status, error) {
	st, err := t.checkOwner(c)
	if err != nil {
		return st, err
	}
	if !resting(st.Trusted(), st.WaitingFor) {
		return st, errDayBusy
	}
	if held, err := resumeAhead(c, t.pane, now); err != nil || held {
		return st, errors.Join(errDayBusy, err)
	}
	shot, err := c.Run("capture-pane", "-p", "-e", "-t", t.pane)
	if err != nil {
		return st, err
	}
	in, ok := screen.InputBox(shot)
	if !ok || in.Suggestion || in.Text != draft {
		return st, errDayBusy
	}
	raw := strings.Split(strings.TrimRight(shot, "\n"), "\n")
	lines := screen.Plain(raw)
	top, bottom, ok := screen.ClaudeInput(lines)
	if agent.AgyCommand(st.Command) {
		if draft != "" && screen.AgyInputEmpty(shot) {
			return st, errDayBusy
		}
		top, bottom, ok = screen.AgyInput(lines)
	} else if !agent.ClaudeCommand(st.Command) {
		return st, errDayBusy
	}
	if ok && bottom == top+2 {
		if text, found := screen.PromptRow(screen.Strip(raw[top+1])); found && text == draft {
			return st, nil
		}
	}
	return st, errDayBusy
}

var dayField = regexp.MustCompile(`^[a-zA-Z0-9_.$%:-]+$`)

// Check in the tmux server for each input, including Enter after the paste delay.
func (t dayTarget) guard(c *tmux.Client, st control.Status) (string, error) {
	guard := "#{==:#{session_name},manager}"
	for _, field := range [][2]string{
		{"#{session_id}-#{session_created}", t.boss.Box.session}, {"#{pane_id}", t.pane},
		{"#{@dev_boss_pane}", "coordinator"}, {"#{@agent_session}", t.conversation},
		{"#{pane_current_command}", st.Command}, {"#{@agent_state}", st.State}, {"#{@agent_prompts}", st.Prompts},
		{"#{@agent_waiting_for}", st.WaitingFor}, {"#{@agent_cmd}", st.StateCmd},
		{"#{@dev_herd}", "1"},
		// A screen snapshot cannot exclude a client typing before this command runs.
		{"#{session_attached}", "0"}, {"#{session_last_attached}", ""}, {"#{window_linked}", "0"},
	} {
		if field[1] != "" && !dayField.MatchString(field[1]) {
			return "", errDayOwner
		}
		guard = "#{&&:" + guard + ",#{==:" + field[0] + "," + field[1] + "}}"
	}
	raw, err := c.Run("display-message", "-p", "-t", t.pane, "#{"+OptHandoff+"}")
	if err != nil {
		return "", err
	}
	clearGuard := "#{==:#{@dev_handoff},}"
	if value := strings.TrimSpace(raw); value != "" {
		if _, _, held, err := clearStatus(value); held || err != nil {
			return "", errors.Join(errDayBusy, err)
		}
		// Compare only the validated PID and deadline. The path is not a tmux expression.
		fields := strings.SplitN(value, " ", 3)
		clearGuard = "#{m/r:^" + fields[0] + " " + fields[1] + " ,#{@dev_handoff}}"
	}
	return "#{&&:" + guard + ",#{&&:" + clearGuard + ",#{!=:#{@dev_boss_inbox},off}}}", nil
}

func (t dayTarget) guarded(c *tmux.Client, guard, command string) error {
	out, err := c.Run("if-shell", "-F", "-t", t.pane, guard, command+" ; display-message -p sent", "display-message -p refused")
	if err != nil {
		return err
	}
	switch strings.TrimSpace(out) {
	case "sent":
		return nil
	case "refused":
		return errDayOwner
	default:
		return errDayUnconfirmed
	}
}

// deliver returns true for a submitted paste only. The hook and the effect each require separate evidence.
func (t dayTarget) deliver(c *tmux.Client, clk control.Clock) (bool, error) {
	submitted := false
	err := t.boss.underActivity(func() error {
		b := t.boss.Box
		if _, err := t.checkOwner(c); err != nil {
			return err
		}
		lock, err := b.lockDispatch()
		if err != nil {
			return err
		}
		defer lock.Close()
		now := clk.Now()
		if available, err := b.dayStatus(now.Format(time.DateOnly)); !available {
			return err
		}
		st, err := t.ready(c, now, "")
		if err != nil {
			return err
		}
		guard, err := t.guard(c, st)
		if err != nil {
			return err
		}
		var previous int64
		var prompt string
		err = b.update(func(s *state) error {
			if s.Held != nil || s.InFlight != nil || s.awake() || now.Sub(time.Unix(s.LastPaste, 0)) < pasteGap {
				return errDayBusy
			}
			var claimErr error
			prompt, claimErr = b.claimManagerDay(t.pane, t.conversation, now)
			if prompt != "" {
				previous = s.LastPaste
				s.LastPaste = now.Unix()
			}
			return claimErr
		})
		if prompt == "" {
			return err
		}
		rollback := func(cause error) error {
			if abortErr := t.abortDay(now, prompt); abortErr != nil {
				return errors.Join(cause, errDayUnconfirmed, abortErr)
			}
			return errors.Join(cause, b.update(func(s *state) error {
				if s.LastPaste == now.Unix() {
					s.LastPaste = previous
				}
				return nil
			}))
		}

		if err != nil {
			return rollback(err)
		}
		buf := "dev-day-" + rand.Text()
		if _, err := c.Run("set-buffer", "-b", buf, "--", prompt); err != nil {
			return rollback(err)
		}
		defer c.Run("delete-buffer", "-b", buf)
		if _, err := t.ready(c, clk.Now(), ""); err != nil {
			return rollback(err)
		}
		if clk.Now().Format(time.DateOnly) != now.Format(time.DateOnly) {
			return rollback(errDayBusy)
		}
		if err := t.guarded(c, guard, "paste-buffer -p -b "+buf+" -t "+t.pane); err != nil {
			if errors.Is(err, errDayOwner) {
				return rollback(err)
			}
			return errors.Join(errDayUnconfirmed, err)
		}
		clk.Sleep(150 * time.Millisecond)
		current, err := t.ready(c, clk.Now(), prompt)
		if err != nil || current.Command != st.Command || current.Prompts != st.Prompts || clk.Now().Format(time.DateOnly) != now.Format(time.DateOnly) {
			return errors.Join(errDayUnconfirmed, err)
		}
		if err := t.guarded(c, guard, "send-keys -t "+t.pane+" Enter"); err != nil {
			return errors.Join(errDayUnconfirmed, err)
		}
		submitted = true
		return nil
	})
	if errors.Is(err, errDayUnconfirmed) {
		_, warning := c.Run("display-message", "-d", "10000", "-t", t.pane, errDayUnconfirmed.Error())
		err = errors.Join(err, warning)
	}
	return submitted, err
}

// Test scaffold until a real completion source exists. Persist admission before invoking the effect.
func (t dayTarget) runEffect(c *tmux.Client, now time.Time, prompt string, effect func() error) error {
	b := t.boss.Box
	date := now.Format(time.DateOnly)
	path := b.dayPath(date)
	advance := func(from, to string) error {
		lock, err := lockPath(path)
		if err != nil {
			return err
		}
		defer lock.Close()
		d, err := readDay(path, date)
		if err != nil {
			return err
		}
		if !d.matches(b, t.pane, t.conversation, prompt) {
			return errDayOwner
		}
		if !d.Received {
			return errDayUnconfirmed
		}
		if d.Effect == "done" {
			return errDayDone
		}
		if d.Effect != from {
			return errDayEffectUnknown
		}
		d.Effect = to
		return writeDurableJSON(path, d)
	}
	if err := t.boss.underActivity(func() error {
		if _, err := t.checkOwner(c); err != nil {
			return err
		}
		return advance("pending", "started")
	}); err != nil {
		return err
	}
	if err := effect(); err != nil {
		return errors.Join(errDayEffectUnknown, err)
	}
	if err := advance("started", "done"); err != nil {
		return errors.Join(errDayEffectUnknown, err)
	}
	return nil
}
