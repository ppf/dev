package inbox

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

// MorningUnavailable reports prior delivery without exposing the screen in readiness errors.
func MorningUnavailable(c *tmux.Client, now time.Time) error {
	v, err := view(c, tmux.SessionTarget(Manager))
	if err != nil || v.Name != Manager || v.Socket == "" || v.ID == "" || v.Created == "" {
		return errDayUnconfirmed
	}
	b, err := Open(v.Socket, v.ID+"-"+v.Created)
	if err != nil {
		return errors.Join(errDayUnconfirmed, err)
	}
	available, err := b.dayStatus(now.Format(time.DateOnly))
	if available {
		return errors.New("manager not ready, morning not sent: run dev goto manager and inspect the session manually")
	}
	if err != nil {
		return fmt.Errorf("manager not ready: %w", err)
	}
	return errors.New("manager not ready, morning summary saved: restart the manager to display it")
}

// ManagerMorning may submit only to the original fresh pane. Recovery never types into an existing manager.
func ManagerMorning(c *tmux.Client, clk control.Clock, pane, session string, deadline time.Time) (string, error) {
	a, err := control.Resolve(c, Manager)
	if err != nil {
		return "", err
	}
	if session != "" && a.Pane != pane {
		return "", errDayOwner
	}
	b, ok, err := Self(c, a.Pane)
	if err != nil || !ok || b.Name != Manager {
		return "", errors.Join(errDayOwner, err)
	}
	if session != "" && b.Box.session != session {
		return "", errDayOwner
	}
	now := clk.Now()
	if available, err := b.Box.dayStatus(now.Format(time.DateOnly)); !available {
		if err != nil && !errors.Is(err, errDayPending) && !errors.Is(err, errDayUnconfirmed) {
			return "", err
		}
		return b.Box.publishMorning(c, a.Pane, now, "", "")
	}
	if session == "" {
		return "", errors.New("manager morning not sent to an existing session: run dev goto manager and request the plan manually only if it has not started")
	}
	var st control.Status
	for {
		st, err = control.ReadStatus(c, pane)
		if err != nil {
			return "", err
		}
		if st.Session != "" && st.Trusted() != "" {
			break
		}
		if !clk.Now().Before(deadline) {
			return "", errors.New("manager morning not sent: no trusted conversation ID, inspect the manager and request the plan manually")
		}
		clk.Sleep(50 * time.Millisecond)
	}
	t := dayTarget{b, pane, st.Session}
	if !clk.Now().Before(deadline) {
		return "", errors.New("manager morning not sent: startup timeout, inspect the manager manually")
	}
	prompt, err := t.submit(c, clk)
	now = clk.Now()
	if err != nil {
		if errors.Is(err, errDayUnconfirmed) {
			return "", err
		}
		if errors.Is(err, errDayPending) {
			return b.Box.publishMorning(c, a.Pane, now, "", "")
		}
		return "", fmt.Errorf("manager morning not sent: run dev goto manager and check for a draft before requesting the plan manually: %w", err)
	}
	if prompt == "" {
		return b.Box.publishMorning(c, a.Pane, now, "", "")
	}
	date, _, _ := strings.Cut(strings.TrimPrefix(prompt, dayPrefix), " ")
	if date != now.Format(time.DateOnly) {
		return "", errDayUnconfirmed
	}
	for {
		d, err := readDay(b.Box.dayPath(date), date)
		if err != nil || !d.matches(b.Box, pane, st.Session, prompt) {
			return "", errors.Join(errDayUnconfirmed, err)
		}
		if d.Received {
			if _, err := t.checkOwner(c); err != nil {
				return "", errors.Join(errDayUnconfirmed, err)
			}
			if d.Summary != "" {
				return d.Summary, nil
			}
			if !clk.Now().Before(deadline) {
				return b.Box.publishMorning(c, a.Pane, now, "", "")
			}
		}
		if !clk.Now().Before(deadline) {
			return "", errDayUnconfirmed
		}
		clk.Sleep(50 * time.Millisecond)
	}
}
