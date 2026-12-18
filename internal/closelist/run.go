package closelist

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/tmux"
)

type history struct {
	At       time.Time
	Sessions map[string]observation
}

func (h history) sameRest(r observation, now time.Time) bool {
	last := h.Sessions[r.Session]
	gap := now.Sub(h.At)
	// Don't turn missed rounds (e.g. overnight sleep) into observations.
	return gap >= 0 && gap < 2*Interval && (gap >= Interval || last.Confirmed) &&
		last.Identity == r.Identity && last.Prompts == r.Prompts && last.IdleSince.Equal(r.IdleSince) && last.Verdict != failed
}

func enabled() (bool, error) {
	path, err := config.DefaultPath()
	if err != nil {
		return false, err
	}
	var settings struct {
		Mode *string `toml:"auto_close"`
	}
	md, err := toml.DecodeFile(filepath.Join(filepath.Dir(path), "config.toml"), &settings)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	for _, k := range md.Undecoded() {
		if k[len(k)-1] == "auto_close" {
			return false, errors.New("auto_close belongs at the top of config.toml")
		}
	}
	if settings.Mode == nil {
		return true, nil
	}
	switch *settings.Mode {
	case "off":
		return false, nil
	case "list":
		return true, nil
	case "on":
		return false, errors.New("auto_close = on: not built yet")
	default:
		return false, errors.New("auto_close must be off or list")
	}
}

func read(path string) (history, error) {
	var h history
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return h, nil
	}
	if err != nil {
		return h, err
	}
	err = json.Unmarshal(data, &h)
	return h, err
}

// List previews a check without advancing the schedule or notifying anyone.
func List(c *tmux.Client, now time.Time) ([]Result, error) {
	out := []Result{}
	if err := Each(c, now, func(r Result) { out = append(out, r) }); err != nil {
		return nil, err
	}
	return out, nil
}

// Each is List giving found each session as soon as it is checked: a slow one holds up only those after it.
func Each(c *tmux.Client, now time.Time, found func(Result)) error {
	if _, err := enabled(); err != nil {
		return err
	}
	dir, err := config.StateDir()
	if err != nil {
		return err
	}
	h, err := read(filepath.Join(dir, "close-list.json"))
	if err != nil {
		return err
	}
	_, err = inspect(c, now, h, found)
	return err
}

// Tick is called by both copies of serve. Hold the lock from the due
// check through publication so only one copy can count a given rest.
func Tick(c *tmux.Client, now time.Time) error {
	if on, err := enabled(); err != nil || !on {
		return err
	}
	dir, err := config.StateDir()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "close-list.json")
	lock, err := openbot.LockSnapshot(path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	h, err := read(path)
	if err != nil {
		return err
	}
	if age := now.Sub(h.At); age > -Interval && age < Interval {
		return nil
	}
	rows, err := inspect(c, now, h, func(Result) {})
	if err != nil {
		return err
	}
	next := history{At: now, Sessions: make(map[string]observation)}
	var lines strings.Builder
	var errs []error
	for _, r := range rows {
		last := h.Sessions[r.Session]
		if last.Identity != r.Identity || last.Verdict != r.Verdict || last.Reason != r.Reason {
			line, err := json.Marshal(struct {
				At time.Time `json:"at"`
				Result
			}{now, r.Result})
			if err != nil {
				return err
			}
			lines.Write(line)
			lines.WriteByte('\n')
		}
		if last.Identity == r.Identity {
			r.Told = last.Told
		}
		if text := r.notice(now); text != "" && !slices.Contains(r.Told, r.Reason) {
			if err := r.notify(now, text); err != nil {
				errs = append(errs, err)
			} else {
				r.Told = append(r.Told, r.Reason)
			}
		}
		next.Sessions[r.Session] = r
	}
	if lines.Len() > 0 {
		f, err := os.OpenFile(filepath.Join(dir, "close-list.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = f.WriteString(lines.String())
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	return errors.Join(errors.Join(errs...), openbot.WriteSnapshot(path, data, nil))
}

func (r observation) notice(now time.Time) string {
	if r.silent || r.IdleSince.IsZero() || now.Sub(r.IdleSince) < Interval || r.Verdict != refused && r.Reason != unlinked && r.Reason != reworked {
		return ""
	}
	text := "since " + r.IdleSince.Format("2006-01-02 15:04") + ", " + r.Reason
	switch {
	case r.forgotten:
		text += ": tick it or prompt the worker"
	case r.Reason == unlinked, r.Reason == reworked:
		text += ": close it if it is done"
	}
	return text
}

func (r observation) notify(now time.Time, text string) error {
	key := fmt.Sprintf("close-list/%s/%d/%s", r.Identity, r.IdleSince.Unix(), r.Reason)
	note := inbox.Note{
		Worker: r.Session, Kind: inbox.IdleRefusal, Text: text, Key: key, DeliveryID: key, At: now.Unix(),
	}
	if r.inbox == "" {
		// For its next start: no reason to start a closed manager
		note.Quiet = true
		return inbox.AddPendingNote(r.socket, r.recipient, note)
	}
	// A pending note would reach a resting boss only with its next turn
	b, err := inbox.Open(r.socket, r.inbox)
	if err != nil {
		return err
	}
	_, err = b.Add(note, now)
	return err
}
