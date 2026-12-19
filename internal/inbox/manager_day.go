package inbox

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ppf/dev/internal/openbot"
)

const dayPrefix = Header + " manager morning "
const dayRejected = "[dev] Morning receipt rejected. Do not act on this prompt or treat it as approval. Report the unresolved delivery."

var errDayUnconfirmed = errors.New("manager morning delivery unconfirmed: inspect the manager draft before retrying; ordinary messages may be waiting")
var errDayPending = errors.New("manager morning received, completion pending: inspect with dev goto manager and reconcile before retrying")

// The day belongs to the manager across sessions. Only the original recipient can acknowledge it.
type managerDay struct {
	Date         string `json:"date"`
	Socket       string `json:"socket"`
	Session      string `json:"session"`
	Pane         string `json:"pane"`
	Conversation string `json:"conversation"`
	Attempt      string `json:"attempt"`
	Received     bool   `json:"received"`
	Effect       string `json:"effect"`
	HookIssued   bool   `json:"hook_issued,omitempty"`
	Summary      string `json:"summary,omitempty"`
}

func (d managerDay) prompt() string {
	return dayPrefix + d.Date + " " + d.Attempt
}

func (d managerDay) matches(b Box, pane, conversation, prompt string) bool {
	return d.Socket == b.socket && d.Session == b.session && d.Pane == pane &&
		d.Conversation == conversation && d.prompt() == prompt
}

func (b Box) dayPath(date string) string {
	return filepath.Join(filepath.Dir(b.path), "manager-days", date+".json")
}

func readDay(path, date string) (managerDay, error) {
	var d managerDay
	raw, err := os.ReadFile(path)
	if err != nil {
		return d, err
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return d, err
	}
	if d.Date != date || d.Socket == "" || d.Session == "" || d.Pane == "" || d.Conversation == "" || d.Attempt == "" {
		return d, fmt.Errorf("invalid manager day record for %s", date)
	}
	if d.HookIssued && (!d.Received || d.Summary == "") || (d.Summary != "") != (d.Effect == "done") || (d.Effect != "pending" && d.Effect != "done" && !(d.Effect == "aborted" && !d.Received)) {
		return d, fmt.Errorf("invalid manager day effect for %s", date)
	}
	return d, nil
}

// dayStatus is also checked before inspecting the pane, where a stranded draft can hide a prior attempt.
func (b Box) dayStatus(date string) (available bool, err error) {
	d, err := readDay(b.dayPath(date), date)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true, nil
	case err != nil:
		return false, err
	}
	return d.status()
}

func (d managerDay) status() (available bool, err error) {
	switch {
	case d.Effect == "aborted":
		return true, nil
	case d.Effect == "done":
		return false, nil
	case !d.Received:
		return false, errDayUnconfirmed
	default:
		return false, errDayPending
	}
}

func (b Box) claimManagerDay(pane, conversation string, now time.Time) (string, error) {
	if !b.manager || b.session == "" || b.socket == "" || pane == "" || conversation == "" {
		return "", errors.New("manager day requires a manager session and pane")
	}
	date := now.Format(time.DateOnly)
	path := b.dayPath(date)
	lock, err := lockPath(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = lock.Close() }()
	if available, err := b.dayStatus(date); !available {
		return "", err
	}
	d := managerDay{Date: date, Socket: b.socket, Session: b.session, Pane: pane, Conversation: conversation, Attempt: rand.Text(), Effect: "pending"}
	if err := writeDurableJSON(path, d); err != nil {
		// The claim is already visible on a directory sync failure, still under our lock.
		var renamed openbot.Renamed
		if errors.As(err, &renamed) {
			d.Effect = "aborted"
			return "", errors.Join(err, writeDurableJSON(path, d))
		}
		return "", err
	}
	return d.prompt(), nil
}

// Only the sender that proved no paste occurred can release its own reservation.
func (t dayTarget) abortDay(now time.Time, prompt string) error {
	b := t.boss.Box
	date := now.Format(time.DateOnly)
	path := b.dayPath(date)
	lock, err := lockPath(path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	d, err := readDay(path, date)
	if err != nil {
		return err
	}
	if d.Received || d.Effect != "pending" || !d.matches(b, t.pane, t.conversation, prompt) {
		return errDayUnconfirmed
	}
	d.Effect = "aborted"
	return writeDurableJSON(path, d)
}

func (b Box) receiveDay(pane, conversation, prompt string) error {
	date, _, ok := strings.Cut(strings.TrimPrefix(prompt, dayPrefix), " ")
	if _, err := time.Parse(time.DateOnly, date); !ok || err != nil {
		return errDayOwner
	}
	path := b.dayPath(date)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return errDayOwner
	} else if err != nil {
		return err
	}
	lock, err := lockPath(path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	d, err := readDay(path, date)
	if err != nil {
		return err
	}
	if d.Effect == "aborted" || !d.matches(b, pane, conversation, prompt) {
		return errDayOwner
	}
	if d.Received {
		return nil
	}
	d.Received = true
	return writeDurableJSON(path, d)
}
