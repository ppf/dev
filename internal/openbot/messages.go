package openbot

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

func MessagePath(dir, serverKey string) string {
	return filepath.Join(dir, "messages", serverKey+".json")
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
