package routines

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"golang.org/x/sys/unix"
)

type Store struct {
	ConfigPath string
	StateDir   string
}

func DefaultStore() (Store, error) {
	path, err := config.DefaultPath()
	if err != nil {
		return Store{}, err
	}
	state, err := config.StateDir()
	if err != nil {
		return Store{}, err
	}
	return Store{filepath.Join(filepath.Dir(path), "routines.toml"), filepath.Join(state, "routines")}, nil
}

type Entry struct {
	Definition
	Approved *Definition
	State    string
	revision int
}

func (e Entry) Usable() bool { return e.State == "approved" }

// Journal checksums pin record JSON. Never rename or reorder fields, and append new ones with omitempty.
type record struct {
	ID       string      `json:"ID"`
	SHA256   string      `json:"SHA256"`
	Withdraw bool        `json:"Withdraw"`
	At       time.Time   `json:"At"`
	Snapshot *Definition `json:"Snapshot,omitempty"`
}

// Keep the full history and its checksum in a single atomically replaced file.
type journal struct {
	Records  []record `json:"Records"`
	Checksum string   `json:"Checksum"`
}

func (j journal) digest() (string, error) {
	raw, err := json.Marshal(j.Records)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

const approvals = "approvals.json"

func (s Store) unavailable(err error) error {
	return fmt.Errorf("routine approvals unavailable, no routine is approved: %s: %w. Moving the file aside returns every routine to waiting", filepath.Join(s.StateDir, approvals), err)
}

func readJournal(dir int) (journal, error) {
	fd, err := unix.Openat(dir, approvals, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return journal{}, nil
	}
	if err != nil {
		return journal{}, err
	}
	file := os.NewFile(uintptr(fd), approvals)
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return journal{}, err
	}
	if !info.Mode().IsRegular() {
		return journal{}, errors.New("routine approvals must be a regular file")
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return journal{}, err
	}
	var j journal
	if err := json.Unmarshal(data, &j); err != nil {
		return journal{}, fmt.Errorf("routine approvals: %w", err)
	}
	sum, err := j.digest()
	if err != nil || sum != j.Checksum {
		return journal{}, errors.New("damaged routine approvals")
	}
	for _, r := range j.Records {
		if d := r.Snapshot; d != nil && (d.ID != r.ID || d.SHA256() != r.SHA256) {
			return journal{}, errors.New("routine snapshot does not match approval")
		}
	}
	return j, nil
}

func (j journal) save(dir int) error {
	sum, err := j.digest()
	if err != nil {
		return err
	}
	j.Checksum = sum
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	tmp := ".approvals-" + rand.Text()
	fd, err := unix.Openat(dir, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Unlinkat(dir, tmp, 0) }()
	f := os.NewFile(uintptr(fd), tmp)
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := unix.Renameat(dir, tmp, dir, approvals); err != nil {
		return err
	}
	if err := unix.Fsync(dir); err != nil {
		return fmt.Errorf("routine approval history saved, not confirmed on disk: %w", err)
	}
	return nil
}

func (j journal) entry(d Definition) Entry {
	e := Entry{Definition: d, State: "waiting"}
	for i := len(j.Records) - 1; i >= 0; i-- {
		r := j.Records[i]
		if r.ID != d.ID {
			continue
		}
		e.revision = i + 1
		e.Approved = r.Snapshot
		switch {
		case r.Withdraw:
			e.State = "withdrawn"
		case r.SHA256 == d.SHA256():
			e.State = "approved"
		default:
			e.State = "changed"
		}
		break
	}
	return e
}

const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

func (s Store) List() ([]Entry, error) {
	defs, err := readDefinitions(s.ConfigPath)
	if err != nil {
		return nil, err
	}
	var j journal
	dir, err := unix.Open(s.StateDir, dirFlags, 0)
	if err == nil {
		defer func() { _ = unix.Close(dir) }()
		j, err = readJournal(dir)
		if err != nil {
			return nil, s.unavailable(err)
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return nil, s.unavailable(err)
	}
	entries := make([]Entry, len(defs))
	for i, d := range defs {
		entries[i] = j.entry(d)
	}
	return entries, nil
}

func (s Store) Find(id string) (Entry, error) {
	entries, err := s.List()
	if err != nil {
		return Entry{}, err
	}
	for _, e := range entries {
		if e.ID == id {
			return e, nil
		}
	}
	return Entry{}, fmt.Errorf("routine %q not found in %s", id, s.ConfigPath)
}

func (s Store) Approve(shown Entry) error {
	return s.update(func(j journal) (record, error) {
		defs, err := readDefinitions(s.ConfigPath)
		if err != nil {
			return record{}, err
		}
		for _, d := range defs {
			if d.ID != shown.ID {
				continue
			}
			current := j.entry(d)
			if current.revision != shown.revision || d.SHA256() != shown.SHA256() {
				break
			}
			if current.Usable() {
				return record{}, errors.New("routine already approved")
			}
			return record{ID: d.ID, SHA256: d.SHA256(), Snapshot: &d}, nil
		}
		return record{}, errors.New("routine definition or approval changed since it was shown")
	})
}

// Revocation must still work when routines.toml is missing or broken.
func (s Store) Withdraw(id string) error {
	return s.update(func(j journal) (record, error) {
		e := j.entry(Definition{ID: id})
		if e.revision == 0 || e.State == "withdrawn" {
			return record{}, fmt.Errorf("routine %q has no approval", id)
		}
		return record{ID: id, SHA256: j.Records[e.revision-1].SHA256, Snapshot: e.Approved, Withdraw: true}, nil
	})
}

func (s Store) update(change func(journal) (record, error)) error {
	if agent.InAgent() {
		return errors.New("routine approval changes refused in an agent session")
	}
	if err := os.MkdirAll(s.StateDir, 0700); err != nil {
		return s.unavailable(err)
	}
	dir, err := unix.Open(s.StateDir, dirFlags, 0)
	if err != nil {
		return s.unavailable(err)
	}
	defer func() { _ = unix.Close(dir) }()
	if err := unix.Flock(dir, unix.LOCK_EX); err != nil {
		return s.unavailable(err)
	}
	j, err := readJournal(dir)
	if err != nil {
		return s.unavailable(err)
	}
	r, err := change(j)
	if err != nil {
		return err
	}
	r.At = time.Now().UTC()
	j.Records = append(j.Records, r)
	return j.save(dir)
}
