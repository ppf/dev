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
	"syscall"
	"time"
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
	Item    int             `json:"item"`
	Data    json.RawMessage `json:"data"`
}

type Device struct {
	ID    string `json:"id,omitempty"`
	Label string `json:"label,omitempty"`
}

// Outbox is committed with its source list. Reserved sequences identify pending
// operations until their exact bytes are durable in the journal.
type Outbox struct {
	Enabled bool    `json:"enabled"`
	Ack     uint64  `json:"ack"`
	Digest  string  `json:"digest,omitempty"`
	Pending []Event `json:"pending,omitempty"`
}

type Journal struct {
	path, project string
	events        []Event
	digest        string
}

var ErrSource = errors.New("OpenBot project is enrolled on a different tmux server")
var ErrNoSource = errors.New("no OpenBot list on this tmux server")

// WithJournal serializes a project's journal. The caller holds its source lock.
func WithJournal(dir, project, source string, initialized, create bool, run func(*Journal) error) error {
	if project == "." || project == ".." || !filepath.IsLocal(project) || filepath.Base(project) != project {
		return fmt.Errorf("invalid OpenBot project name %q", project)
	}
	dir = filepath.Join(dir, "openbot", project)
	if !create {
		if _, err := os.Stat(filepath.Join(dir, "source")); errors.Is(err, fs.ErrNotExist) {
			return ErrNoSource
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "events.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}

	j := &Journal{path: filepath.Join(dir, "events.jsonl"), project: project}
	binding := filepath.Join(dir, "source")
	stored, err := os.ReadFile(binding)
	switch {
	case err == nil && string(stored) != source:
		return ErrSource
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

// initialize admits an empty, unbound journal left by interrupted enrolment.
func initialize(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Size() != 0 {
		return errors.New("OpenBot has an unbound nonempty journal")
	}
	return f.Sync()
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

func Stage(project string, box *Outbox, events []Event) {
	next := box.Ack + uint64(len(box.Pending)) + 1
	for i := range events {
		events[i].Seq = next + uint64(i)
		events[i].Project = project
	}
	box.Pending = append(box.Pending, events...)
}

// Recover syncs every committed pending row, including a complete append whose
// original sync was interrupted. Only a prefix of the next pending row is torn.
func (j *Journal) Recover(box *Outbox) error {
	f, err := os.OpenFile(j.path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	ack := uint64(0)
	var pending []Event
	if box != nil {
		ack, pending = box.Ack, box.Pending
	}
	j.events = nil
	var offset int64
	digest := sha256.New()
	for len(data) != 0 {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		seq := j.Tail() + 1
		if !complete {
			if seq <= ack || seq-ack > uint64(len(pending)) {
				return fmt.Errorf("OpenBot unexpected incomplete row %d", seq)
			}
			want, err := json.Marshal(pending[seq-ack-1])
			if err != nil || !bytes.HasPrefix(want, line) {
				return fmt.Errorf("OpenBot corrupt incomplete row %d", seq)
			}
			if err := f.Truncate(offset); err != nil {
				return err
			}
			break
		}
		var event Event
		if err := json.Unmarshal(line, &event); err != nil || event.Seq != seq ||
			event.Project != j.project || event.Type == "" || event.At.IsZero() || len(event.Data) == 0 {
			return fmt.Errorf("OpenBot corrupt row %d", seq)
		}
		if box != nil && seq > ack {
			i := seq - ack - 1
			if i >= uint64(len(pending)) {
				return fmt.Errorf("OpenBot row %d has no committed source operation", seq)
			}
			want, err := json.Marshal(pending[i])
			if err != nil || !bytes.Equal(want, line) {
				return fmt.Errorf("OpenBot row %d differs from its committed source operation", seq)
			}
		}
		j.events = append(j.events, event)
		offset += int64(len(line)) + 1
		_, _ = digest.Write(data[:len(line)+1])
		if seq == ack && hex.EncodeToString(digest.Sum(nil)) != box.Digest {
			return fmt.Errorf("OpenBot acknowledged bytes differ at row %d", seq)
		}
		data = rest
	}
	if j.Tail() < ack {
		return fmt.Errorf("OpenBot journal truncated at %d, expected at least %d", j.Tail(), ack)
	}
	if len(pending) == 0 {
		j.digest = hex.EncodeToString(digest.Sum(nil))
		return nil
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	enc := json.NewEncoder(io.MultiWriter(f, digest))
	for _, e := range pending[j.Tail()-ack:] {
		if e.Seq != j.Tail()+1 || e.Project != j.project {
			return errors.New("OpenBot invalid pending sequence")
		}
		if err := enc.Encode(e); err != nil {
			return err
		}
		j.events = append(j.events, e)
	}
	j.digest = hex.EncodeToString(digest.Sum(nil))
	return f.Sync()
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
