package openbot

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/text/unicode/norm"
)

type Event struct {
	Seq     uint64          `json:"seq"`
	At      time.Time       `json:"at"`
	Type    string          `json:"type"`
	Project string          `json:"project"`
	Actor   string          `json:"actor"`
	Via     string          `json:"via"`
	Device  *Device         `json:"device,omitempty"`
	AskKey  string          `json:"ask_key,omitempty"`
	Rev     uint64          `json:"rev,omitempty"`
	Item    int             `json:"item,omitempty"`
	Data    json.RawMessage `json:"data"`
}

type Device struct {
	ID    string `json:"id,omitempty"`
	Label string `json:"label,omitempty"`
	Test  bool   `json:"test,omitempty"`
}

// Outbox is committed with its source snapshot. Reserved sequences identify pending
// operations until their exact bytes are durable in the journal.
type Outbox struct {
	Enabled    bool    `json:"enabled"`
	Ack        uint64  `json:"ack"`
	Digest     string  `json:"digest,omitempty"`
	Pending    []Event `json:"pending,omitempty"`
	Unnumbered []Event `json:"unnumbered,omitempty"`
}

type Journal struct {
	path, project string
	events        []Event
	digest        string
}

var ErrSource = errors.New("OpenBot project is enrolled on a different tmux server")
var ErrAlias = errors.New("journal directory is bound to another project on this tmux server")
var ErrNoSource = errors.New("no OpenBot list on this tmux server")

// ValidProjectName reports whether project can be used as a journal directory name.
func ValidProjectName(project string) bool {
	return project != "." && project != ".." && !strings.ContainsRune(project, 0) &&
		filepath.IsLocal(project) && filepath.Base(project) == project
}

// SameProjectDir reports whether two project names can resolve to the same journal directory
// (case-insensitive or canonically equivalent Unicode).
func SameProjectDir(a, b string) bool {
	if a == b {
		return true
	}
	return strings.EqualFold(norm.NFD.String(a), norm.NFD.String(b))
}

func sameServerSource(stored, source string) bool {
	a, okA := SourceServerPrefix(stored)
	b, okB := SourceServerPrefix(source)
	return okA && okB && a == b
}

// SourceServerPrefix extracts the tmux server prefix from a list filename ("<server>-boss-<p>.json" or "<server>-manager.json").
func SourceServerPrefix(source string) (string, bool) {
	if p, ok := strings.CutSuffix(source, "-manager.json"); ok && p != "" {
		return p, true
	}
	if i := strings.LastIndex(source, "-boss-"); i > 0 {
		return source[:i], true
	}
	return "", false
}

// WithJournal serializes a project's journal. The caller holds its source lock.
func WithJournal(dir, project, source string, initialized, create bool, run func(*Journal) error) error {
	if !ValidProjectName(project) {
		return fmt.Errorf("invalid OpenBot project name %q", project)
	}
	openbotRoot := filepath.Join(dir, "openbot")
	dir = filepath.Join(openbotRoot, project)
	if !create {
		if _, err := os.Stat(filepath.Join(dir, "source")); errors.Is(err, fs.ErrNotExist) {
			return ErrNoSource
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := tightenDir(openbotRoot); err != nil {
		return err
	}
	if err := tightenDir(dir); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "events.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := tightenFile(lock); err != nil {
		return err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}

	j := &Journal{path: filepath.Join(dir, "events.jsonl"), project: project}
	binding := filepath.Join(dir, "source")
	stored, err := os.ReadFile(binding)
	switch {
	case err == nil && string(stored) != source:
		if sameServerSource(string(stored), source) {
			return ErrAlias
		}
		return ErrSource
	case err == nil:
		if err := tightenPath(binding, 0o600); err != nil {
			return err
		}
	case initialized && errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("OpenBot source binding is missing: %w", err)
	case !create && errors.Is(err, fs.ErrNotExist):
		return ErrNoSource
	case errors.Is(err, fs.ErrNotExist):
		if err := initialize(j.path); err != nil {
			return err
		}
		if err := WriteSnapshot(binding, []byte(source), nil); err != nil {
			return err
		}
		if err := SyncDir(filepath.Dir(dir)); err != nil {
			return err
		}
		if err := SyncDir(filepath.Dir(filepath.Dir(dir))); err != nil {
			return err
		}
	case err != nil:
		return err
	}
	return run(j)
}

// HasJournal reports whether project has a source binding or journal rows without creating journal files.
func HasJournal(dir, project string) (bool, error) {
	if !ValidProjectName(project) {
		return false, fmt.Errorf("invalid OpenBot project name %q", project)
	}
	dir = filepath.Join(dir, "openbot", project)
	if _, err := os.Stat(filepath.Join(dir, "source")); !errors.Is(err, fs.ErrNotExist) {
		return err == nil, err
	}
	st, err := os.Stat(filepath.Join(dir, "events.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil && st.Size() != 0, err
}

// initialize admits an empty, unbound journal left by interrupted enrolment.
func initialize(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := tightenFile(f); err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() != 0 {
		return errors.New("OpenBot has an unbound nonempty journal")
	}
	return f.Sync()
}

func tightenDir(path string) error {
	return tightenPath(path, 0o700)
}

func tightenPath(path string, mode fs.FileMode) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return os.Chmod(path, mode)
	}
	return nil
}

func tightenFile(f *os.File) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return f.Chmod(0o600)
	}
	return nil
}

func (j *Journal) Tail() uint64 { return uint64(len(j.events)) }

func (j *Journal) Acknowledge(box *Outbox) {
	box.Ack, box.Digest, box.Pending = j.Tail(), j.digest, nil
}

func (j *Journal) Events(after uint64, limit int) []Event {
	start := min(after, j.Tail())
	end := min(start+uint64(limit), j.Tail())
	return append([]Event{}, j.events[start:end]...)
}

func (j *Journal) Stage(box *Outbox, events []Event) {
	j.Acknowledge(box)
	StageAfter(j.project, box, j.Tail(), events)
}

func (box *Outbox) ReservedTail() uint64 {
	if box == nil {
		return 0
	}
	if len(box.Pending) == 0 {
		return box.Ack
	}
	return box.Pending[len(box.Pending)-1].Seq
}

func StageAfter(project string, box *Outbox, after uint64, events []Event) {
	after = max(after, box.ReservedTail())
	for i := range events {
		events[i].Seq = after + uint64(i) + 1
		events[i].Project = project
	}
	box.Pending = append(box.Pending, events...)
}

// Recover syncs every committed pending row, including a complete append whose
// original sync was interrupted. An incomplete last row is cut when it is a prefix of the next
// pending row, or when an older dev dropped the list's outbox; any other is an error, also with the message outbox gone.
func (j *Journal) Recover(boxes ...*Outbox) error {
	// An older dev may have rewritten the list without its outbox checkpoint.
	unbased := len(boxes) > 0 && boxes[0] == nil
	// The same for the message store, also when an outage send has since started a new outbox.
	missingMessages := len(boxes) == 2 && (boxes[1] == nil || boxes[1].Ack == 0 && len(boxes[1].Pending) == 0)
	f, err := os.OpenFile(j.path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := tightenFile(f); err != nil {
		return err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	var ack, end uint64
	checkpoints := map[uint64]string{}
	pending := map[uint64][]byte{}
	for _, box := range boxes {
		if box == nil {
			continue
		}
		if sum, ok := checkpoints[box.Ack]; ok && sum != box.Digest && box.Ack != 0 {
			return fmt.Errorf("OpenBot sources disagree at row %d", box.Ack)
		}
		checkpoints[box.Ack] = box.Digest
		ack = max(ack, box.Ack)
		previous := box.Ack
		for _, e := range box.Pending {
			seq := e.Seq
			if seq <= previous || e.Project != j.project {
				return errors.New("OpenBot invalid pending sequence")
			}
			previous = seq
			line, err := json.Marshal(e)
			if err != nil {
				return err
			}
			if prior := pending[seq]; prior != nil && !bytes.Equal(prior, line) {
				return fmt.Errorf("OpenBot pending source operations disagree at row %d", seq)
			}
			pending[seq] = line
			end = max(end, seq)
		}
	}
	j.events = nil
	changed := false
	var offset int64
	digest := sha256.New()
	for len(data) != 0 {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		seq := j.Tail() + 1
		if !complete {
			want := pending[seq]
			// An older dev's list write can also drop the pending row a torn append belongs to.
			dropped := want == nil && unbased
			if seq <= ack || want == nil && !dropped {
				return fmt.Errorf("OpenBot unexpected incomplete row %d", seq)
			}
			if !dropped && !bytes.HasPrefix(want, line) {
				return fmt.Errorf("OpenBot corrupt incomplete row %d", seq)
			}
			if err := f.Truncate(offset); err != nil {
				return err
			}
			changed = true
			break
		}
		var event Event
		if err := json.Unmarshal(line, &event); err != nil || event.Seq != seq ||
			event.Project != j.project || event.Type == "" || event.At.IsZero() || len(event.Data) == 0 {
			return fmt.Errorf("OpenBot corrupt row %d", seq)
		}
		if want := pending[seq]; want != nil && !bytes.Equal(want, line) {
			return fmt.Errorf("OpenBot row %d differs from its committed source operation", seq)
		} else if want == nil && seq > ack && !unbased {
			if !missingMessages || !validMessageEvent(event) {
				return fmt.Errorf("OpenBot row %d has no committed source operation", seq)
			}
			changed = true
		}
		j.events = append(j.events, event)
		offset += int64(len(line)) + 1
		_, _ = digest.Write(data[:len(line)+1])
		if want, ok := checkpoints[seq]; ok && hex.EncodeToString(digest.Sum(nil)) != want {
			return fmt.Errorf("OpenBot acknowledged bytes differ at row %d", seq)
		}
		data = rest
	}
	if j.Tail() < ack {
		return fmt.Errorf("OpenBot journal truncated at %d, expected at least %d", j.Tail(), ack)
	}
	if end > j.Tail() {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return err
		}
		out := io.MultiWriter(f, digest)
		for seq := j.Tail() + 1; seq <= end; seq++ {
			line := pending[seq]
			if line == nil {
				return fmt.Errorf("OpenBot missing pending row %d", seq)
			}
			if _, err := out.Write(append(line, '\n')); err != nil {
				return err
			}
			var e Event
			if err := json.Unmarshal(line, &e); err != nil {
				return err
			}
			j.events = append(j.events, e)
		}
	}
	j.digest = hex.EncodeToString(digest.Sum(nil))
	if len(pending) != 0 || changed {
		return f.Sync()
	}
	return nil
}

// Append appends a single event directly to j (used when no list file holds an outbox) and syncs it.
func (j *Journal) Append(e Event) (Event, error) {
	written, err := j.AppendAll([]Event{e})
	if err != nil {
		return Event{}, err
	}
	return written[0], nil
}

// AppendAll appends events directly to j in a single synced batch (used when no list file holds an outbox).
func (j *Journal) AppendAll(events []Event) ([]Event, error) {
	if len(events) == 0 {
		return nil, nil
	}
	box := Outbox{
		Ack:    j.Tail(),
		Digest: j.digest,
	}
	staged := append([]Event(nil), events...)
	StageAfter(j.project, &box, j.Tail(), staged)
	if err := j.Recover(&box); err != nil {
		return nil, err
	}
	return box.Pending, nil
}

// WriteSnapshot syncs the file and its rename. beforeRename preserves the
// existing tally's ordering relative to the list commit.
func WriteSnapshot(path string, data []byte, beforeRename func() error) error {
	tmp := path + ".tmp"
	if err := writeSynced(tmp, data); err != nil {
		return err
	}
	if beforeRename != nil {
		if err := beforeRename(); err != nil {
			return errors.Join(err, os.Remove(tmp))
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if err := SyncDir(filepath.Dir(path)); err != nil {
		return Renamed{err}
	}
	return nil
}

// Renamed reports a visible rename whose directory sync failed.
type Renamed struct{ error }

func (e Renamed) Unwrap() error { return e.error }

func SyncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}
