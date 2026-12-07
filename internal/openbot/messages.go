package openbot

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

func MessagePath(dir, serverKey string) string {
	return filepath.Join(dir, "messages", serverKey+".json")
}

func LockSnapshot(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

// MessageOutbox reads only the journal metadata from the atomic message store.
// The project lock serializes changes to this project's outbox.
func MessageOutbox(path, project string) (*Outbox, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var file struct {
		OpenBot map[string]*Outbox `json:"openbot,omitempty"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("messages %s: %w", path, err)
	}
	box := file.OpenBot[project]
	if box != nil && len(box.Pending) != 0 {
		return box, SyncDir(filepath.Dir(path))
	}
	return box, nil
}

// NumberMessages reserves sequences in the message snapshot before publishing
// messages accepted while the journal had no usable tail.
func (j *Journal) NumberMessages(path string) (*Outbox, error) {
	lock, err := LockSnapshot(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	var boxes map[string]*Outbox
	if err := json.Unmarshal(fields["openbot"], &boxes); err != nil {
		return nil, err
	}
	box := boxes[j.project]
	if box == nil || len(box.Unnumbered) == 0 {
		return box, nil
	}
	j.Stage(box, box.Unnumbered)
	box.Unnumbered = nil
	fields["openbot"], err = json.Marshal(boxes)
	if err != nil {
		return nil, err
	}
	data, err = json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	return box, WriteSnapshot(path, data, nil)
}
