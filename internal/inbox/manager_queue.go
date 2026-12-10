package inbox

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/config"
)

const (
	// MaxManagerQueue is the hard cap on pending queued messages per tmux server.
	MaxManagerQueue = 20
)

var (
	// ErrManagerQueueFull is returned when attempting to enqueue beyond MaxManagerQueue items.
	ErrManagerQueueFull = errors.New("manager message queue is full (limit 20)")
	// ErrManagerQueueNotFound is returned when removing a queue item ID that is no longer present.
	ErrManagerQueueNotFound = errors.New("queued message not found")
)

// ManagerQueueImage stores metadata for a validated image saved on disk for a queued /manager message.
type ManagerQueueImage struct {
	Path   string `json:"path"`
	Ext    string `json:"ext"`
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes,omitempty"`
}

// ManagerQueueItem is one FIFO-queued /manager message persisted on disk until drained or cancelled.
// Provenance fields that depend on delivery time (ConversationID, BeforeOffset, PageNonce, At)
// are intentionally excluded and captured at actual drain time.
type ManagerQueueItem struct {
	ID          string              `json:"id"`
	ClientMsgID string              `json:"client_msg_id"`
	Text        string              `json:"text"`
	Images      []ManagerQueueImage `json:"images,omitempty"`
	Picture     bool                `json:"picture,omitempty"`
	Device      PageDevice          `json:"device"`
	EnqueuedAt  int64               `json:"enqueued_at"`
}

// ImageHashes returns the ordered SHA-256 digests of the item's attached images (nil if none).
func (it ManagerQueueItem) ImageHashes() []string {
	if len(it.Images) == 0 {
		return nil
	}
	out := make([]string, len(it.Images))
	for i, img := range it.Images {
		out[i] = img.SHA256
	}
	return out
}

// ImagePaths returns the ordered local filesystem paths of the item's attached images (nil if none).
func (it ManagerQueueItem) ImagePaths() []string {
	if len(it.Images) == 0 {
		return nil
	}
	out := make([]string, len(it.Images))
	for i, img := range it.Images {
		out[i] = img.Path
	}
	return out
}

// ManagerQueueCheckResult summarizes pre-send idempotency and capacity across user-sends and manager-queue.
type ManagerQueueCheckResult struct {
	ExistingSend  *UserSendRecord
	ExistingQueue *ManagerQueueItem
	QueuePosition int // 1-based position when ExistingQueue != nil
	QueueLen      int
}

// ManagerQueueEnqueueResult summarizes the outcome of ManagerQueue.Enqueue.
type ManagerQueueEnqueueResult struct {
	Item         ManagerQueueItem
	Position     int // 1-based FIFO position
	Created      bool
	ExistingSend *UserSendRecord
}

// ManagerQueue manages the persistent per-server FIFO queue file at
// ~/.local/state/dev/inbox/manager-queue-<serverKey>.json.
type ManagerQueue struct {
	socket string
	path   string
}

// OpenManagerQueue returns the ManagerQueue handle keyed by config.ServerKey(socket).
func OpenManagerQueue(socket string) (ManagerQueue, error) {
	p, err := managerQueuePath(socket)
	if err != nil {
		return ManagerQueue{}, err
	}
	return ManagerQueue{socket: socket, path: p}, nil
}

// Path returns the on-disk JSON file path for this server's manager queue.
func (q ManagerQueue) Path() string { return q.path }

func managerQueuePath(socket string) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "inbox", "manager-queue-"+config.ServerKey(socket)+".json"), nil
}

func readManagerQueue(path string) ([]ManagerQueueItem, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return []ManagerQueueItem{}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return []ManagerQueueItem{}, nil
	}
	var items []ManagerQueueItem
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("manager queue %s: %w", path, err)
	}
	if items == nil {
		items = []ManagerQueueItem{}
	}
	return items, nil
}

func newQueueID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "q-" + hex.EncodeToString(b[:]), nil
}

func matchQueueItem(items []ManagerQueueItem, clientMsgID, text string, imageHashes []string) (ManagerQueueItem, int, bool, error) {
	i := slices.IndexFunc(items, func(it ManagerQueueItem) bool { return it.ClientMsgID == clientMsgID })
	if i < 0 {
		return ManagerQueueItem{}, 0, false, nil
	}
	wantText := ExactSum(CanonicalUserText(text))
	gotText := ExactSum(CanonicalUserText(items[i].Text))
	var normHashes []string
	if len(imageHashes) > 0 {
		normHashes = slices.Clone(imageHashes)
	}
	if gotText != wantText || !slices.Equal(items[i].ImageHashes(), normHashes) {
		return ManagerQueueItem{}, 0, true, ErrUserSendConflict
	}
	return cloneQueueItem(items[i]), i + 1, true, nil
}

func cloneQueueItem(it ManagerQueueItem) ManagerQueueItem {
	it.Images = slices.Clone(it.Images)
	it.Device.BeforeOffset = nil
	it.Device.PageNonce = ""
	return it
}

// CheckSend checks clientMsgID idempotency consistently across both user-sends and manager-queue
// under the canonical lock order (user-sends -> manager-queue) without mutating disk state.
func (q ManagerQueue) CheckSend(clientMsgID, text string, imageHashes []string) (ManagerQueueCheckResult, error) {
	clientMsgID = strings.TrimSpace(clientMsgID)
	if clientMsgID == "" {
		return ManagerQueueCheckResult{}, errors.New("client_msg_id is required")
	}
	up, err := userSendsPath(q.socket)
	if err != nil {
		return ManagerQueueCheckResult{}, err
	}
	uLock, err := lockPath(up)
	if err != nil {
		return ManagerQueueCheckResult{}, err
	}
	defer func() { _ = uLock.Close() }()
	qLock, err := lockPath(q.path)
	if err != nil {
		return ManagerQueueCheckResult{}, err
	}
	defer func() { _ = qLock.Close() }()

	allSends, err := readUserSends(up)
	if err != nil {
		return ManagerQueueCheckResult{}, err
	}
	if rec, found, err := matchUserSend(allSends, clientMsgID, text, imageHashes); err != nil {
		return ManagerQueueCheckResult{}, err
	} else if found {
		return ManagerQueueCheckResult{ExistingSend: &rec}, nil
	}

	items, err := readManagerQueue(q.path)
	if err != nil {
		return ManagerQueueCheckResult{}, err
	}
	if it, pos, found, err := matchQueueItem(items, clientMsgID, text, imageHashes); err != nil {
		return ManagerQueueCheckResult{}, err
	} else if found {
		return ManagerQueueCheckResult{ExistingQueue: &it, QueuePosition: pos, QueueLen: len(items)}, nil
	}
	return ManagerQueueCheckResult{QueueLen: len(items)}, nil
}

// Enqueue appends a message to the persistent FIFO queue under flock (strict lock order: user-sends -> manager-queue).
// Idempotency on clientMsgID is enforced across both user-sends and manager-queue; reusing clientMsgID with a different
// text or image hash list returns ErrUserSendConflict. Exceeding MaxManagerQueue returns ErrManagerQueueFull.
func (q ManagerQueue) Enqueue(clientMsgID, text string, images []ManagerQueueImage, device PageDevice, now time.Time) (ManagerQueueEnqueueResult, error) {
	clientMsgID = strings.TrimSpace(clientMsgID)
	if clientMsgID == "" {
		return ManagerQueueEnqueueResult{}, errors.New("client_msg_id is required")
	}
	var imageHashes []string
	if len(images) > 0 {
		imageHashes = make([]string, len(images))
		for i, img := range images {
			imageHashes[i] = img.SHA256
		}
	}
	up, err := userSendsPath(q.socket)
	if err != nil {
		return ManagerQueueEnqueueResult{}, err
	}
	uLock, err := lockPath(up)
	if err != nil {
		return ManagerQueueEnqueueResult{}, err
	}
	defer func() { _ = uLock.Close() }()
	qLock, err := lockPath(q.path)
	if err != nil {
		return ManagerQueueEnqueueResult{}, err
	}
	defer func() { _ = qLock.Close() }()

	allSends, err := readUserSends(up)
	if err != nil {
		return ManagerQueueEnqueueResult{}, err
	}
	if rec, found, err := matchUserSend(allSends, clientMsgID, text, imageHashes); err != nil {
		return ManagerQueueEnqueueResult{}, err
	} else if found {
		return ManagerQueueEnqueueResult{ExistingSend: &rec}, nil
	}

	items, err := readManagerQueue(q.path)
	if err != nil {
		return ManagerQueueEnqueueResult{}, err
	}
	if existing, pos, found, err := matchQueueItem(items, clientMsgID, text, imageHashes); err != nil {
		return ManagerQueueEnqueueResult{}, err
	} else if found {
		return ManagerQueueEnqueueResult{Item: existing, Position: pos, Created: false}, nil
	}
	if len(items) >= MaxManagerQueue {
		return ManagerQueueEnqueueResult{}, ErrManagerQueueFull
	}

	id, err := newQueueID()
	if err != nil {
		return ManagerQueueEnqueueResult{}, err
	}
	storedDev := PageDevice{
		ID:           strings.TrimSpace(device.ID),
		Label:        strings.TrimSpace(device.Label),
		ManagerScope: device.ManagerScope,
	}
	item := ManagerQueueItem{
		ID:          id,
		ClientMsgID: clientMsgID,
		Text:        text,
		Images:      slices.Clone(images),
		Picture:     len(images) > 0 || ContainsImagePath(text),
		Device:      storedDev,
		EnqueuedAt:  now.Unix(),
	}
	items = append(items, item)
	if err := writeDurableJSON(q.path, items); err != nil {
		return ManagerQueueEnqueueResult{}, err
	}
	return ManagerQueueEnqueueResult{
		Item:     cloneQueueItem(item),
		Position: len(items),
		Created:  true,
	}, nil
}

// List returns all currently queued items in FIFO order without creating the file or lock if absent.
func (q ManagerQueue) List() ([]ManagerQueueItem, error) {
	if _, err := os.Stat(q.path); errors.Is(err, fs.ErrNotExist) {
		return []ManagerQueueItem{}, nil
	}
	lock, err := lockPath(q.path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	items, err := readManagerQueue(q.path)
	if err != nil {
		return nil, err
	}
	out := make([]ManagerQueueItem, len(items))
	for i, it := range items {
		out[i] = cloneQueueItem(it)
	}
	return out, nil
}

// Peek returns the head item of the FIFO queue without removing it.
func (q ManagerQueue) Peek() (ManagerQueueItem, bool, error) {
	if _, err := os.Stat(q.path); errors.Is(err, fs.ErrNotExist) {
		return ManagerQueueItem{}, false, nil
	}
	lock, err := lockPath(q.path)
	if err != nil {
		return ManagerQueueItem{}, false, err
	}
	defer func() { _ = lock.Close() }()
	items, err := readManagerQueue(q.path)
	if err != nil {
		return ManagerQueueItem{}, false, err
	}
	if len(items) == 0 {
		return ManagerQueueItem{}, false, nil
	}
	return cloneQueueItem(items[0]), true, nil
}

// Remove cancels a queued item by ID and immediately deletes its attached screenshot files from disk.
// Returns ErrManagerQueueNotFound if ID is not in the queue.
func (q ManagerQueue) Remove(id string) (ManagerQueueItem, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return ManagerQueueItem{}, ErrManagerQueueNotFound
	}
	lock, err := lockPath(q.path)
	if err != nil {
		return ManagerQueueItem{}, err
	}
	defer func() { _ = lock.Close() }()
	items, err := readManagerQueue(q.path)
	if err != nil {
		return ManagerQueueItem{}, err
	}
	idx := slices.IndexFunc(items, func(it ManagerQueueItem) bool { return it.ID == id })
	if idx < 0 {
		return ManagerQueueItem{}, ErrManagerQueueNotFound
	}
	removed := cloneQueueItem(items[idx])
	items = slices.Delete(items, idx, idx+1)
	if err := writeDurableJSON(q.path, items); err != nil {
		return ManagerQueueItem{}, err
	}
	RemoveWebPictureFiles(removed.ImagePaths())
	return removed, nil
}

// Consume removes a delivered (or uncertain-delivery) item from the queue WITHOUT deleting its
// attached screenshot files on disk (since the agent pane now holds references to them).
func (q ManagerQueue) Consume(id string) (ManagerQueueItem, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return ManagerQueueItem{}, false, nil
	}
	lock, err := lockPath(q.path)
	if err != nil {
		return ManagerQueueItem{}, false, err
	}
	defer func() { _ = lock.Close() }()
	items, err := readManagerQueue(q.path)
	if err != nil {
		return ManagerQueueItem{}, false, err
	}
	idx := slices.IndexFunc(items, func(it ManagerQueueItem) bool { return it.ID == id })
	if idx < 0 {
		return ManagerQueueItem{}, false, nil
	}
	removed := cloneQueueItem(items[idx])
	items = slices.Delete(items, idx, idx+1)
	if err := writeDurableJSON(q.path, items); err != nil {
		return ManagerQueueItem{}, false, err
	}
	return removed, true, nil
}

// Clear removes all items from the queue and immediately deletes all attached screenshot files from disk.
func (q ManagerQueue) Clear() (int, error) {
	lock, err := lockPath(q.path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = lock.Close() }()
	items, err := readManagerQueue(q.path)
	if err != nil {
		return 0, err
	}
	if len(items) == 0 {
		return 0, nil
	}
	var paths []string
	for _, it := range items {
		paths = append(paths, it.ImagePaths()...)
	}
	if err := writeDurableJSON(q.path, []ManagerQueueItem{}); err != nil {
		return 0, err
	}
	RemoveWebPictureFiles(paths)
	return len(items), nil
}

// queuedScreenshotNames collects the basenames of all screenshot files currently referenced by any
// server's manager-queue-*.json so PruneScreenshots never deletes an image still waiting in a queue.
func queuedScreenshotNames() (map[string]bool, error) {
	dir, err := config.StateDir()
	if err != nil {
		return nil, err
	}
	matches, err := filepath.Glob(filepath.Join(dir, "inbox", "manager-queue-*.json"))
	if err != nil {
		return nil, err
	}
	protected := map[string]bool{}
	for _, p := range matches {
		items, err := readManagerQueue(p)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			for _, img := range it.Images {
				if base := filepath.Base(img.Path); base != "" && base != "." {
					protected[base] = true
				}
			}
		}
	}
	return protected, nil
}
