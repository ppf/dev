package openbot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const MessagePeer = "bot:openbot-manager"

type MessageData struct {
	ID        string `json:"id"`
	Thread    string `json:"thread"`
	ReplyTo   string `json:"reply_to,omitempty"`
	From      string `json:"from"`
	To        string `json:"to"`
	Text      string `json:"text"`
	FYI       bool   `json:"fyi"`
	Done      bool   `json:"done"`
	RequestID string `json:"request_id"`
	UserQuote string `json:"user_quote,omitempty"`
}

func MessageNumber(id string) int {
	digits, ok := strings.CutPrefix(id, "m")
	n, err := strconv.Atoi(digits)
	if !ok || err != nil || n <= 0 || strconv.Itoa(n) != digits {
		return 0
	}
	return n
}

func validMessageEvent(e Event) bool {
	var m MessageData
	if e.Type != "message" || json.Unmarshal(e.Data, &m) != nil || MessageNumber(m.ID) == 0 ||
		MessageNumber(m.Thread) == 0 || strings.TrimSpace(m.RequestID) == "" || strings.TrimSpace(m.Text) == "" {
		return false
	}
	if m.ReplyTo == "" && (m.Thread != m.ID || m.Done) || m.ReplyTo != "" && (MessageNumber(m.ReplyTo) == 0 || m.FYI || m.UserQuote != "") {
		return false
	}
	boss := "boss-" + e.Project
	return e.Actor == MessagePeer && e.Via == "bot" && m.From == MessagePeer && m.To == boss ||
		e.Actor == "boss:"+boss && e.Via == "cli" && m.From == boss && m.To == MessagePeer && m.UserQuote == ""
}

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

// lostMessage reports torn, the bytes after j's last complete row, as the start of the row of a message that the store
// holds with neither a row nor an outbox entry: it is committed with its outbox, which an older dev's write drops.
func (j *Journal) lostMessage(torn []byte) (bool, error) {
	data, err := os.ReadFile(j.Messages)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var file struct {
		Messages []struct {
			ID   string `json:"id"`
			From string `json:"from"`
			To   string `json:"to"`
			At   int64  `json:"at"`
		} `json:"messages"`
		OpenBot map[string]*Outbox `json:"openbot"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return false, fmt.Errorf("messages %s: %w", j.Messages, err)
	}
	rows := j.events
	if box := file.OpenBot[j.project]; box != nil {
		rows = slices.Concat(rows, box.Unnumbered)
	}
	known := map[string]bool{}
	for _, e := range rows {
		var m MessageData
		if e.Type == "message" && json.Unmarshal(e.Data, &m) == nil {
			known[m.ID] = true
		}
	}
	boss := "boss-" + j.project
	for _, m := range file.Messages {
		if known[m.ID] || (m.From != MessagePeer || m.To != boss) && (m.From != boss || m.To != MessagePeer) {
			continue
		}
		// The row starts with its number and the message's time, which the store keeps in whole seconds
		start := fmt.Appendf(nil, `{"seq":%d,"at":"%s`, j.Tail()+1, time.Unix(m.At, 0).UTC().Format("2006-01-02T15:04:05"))
		if n := min(len(torn), len(start)); bytes.Equal(torn[:n], start[:n]) {
			return true, nil
		}
	}
	return false, nil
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
