package todo

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
)

// BotStartDailyLimit is the fixed cap on committed bot starts per local calendar day.
const BotStartDailyLimit = 5

// MaxBotStartQuoteRunes is the maximum allowed length of --quote for dev bot todo start.
const MaxBotStartQuoteRunes = 1000

// MaxStartedQuoteRunes is the maximum length of Started.Quote stored on a card / boss note.
const MaxStartedQuoteRunes = 200

// BotStartRetention is how long completed idempotency records are kept in bot-starts/<server>.json.
const BotStartRetention = 30 * 24 * time.Hour

// Delivery statuses persisted in BotStartRecord.Delivery.
const (
	BotStartDeliveryPendingCommit = "pending_commit"
	BotStartDeliveryQueued        = "queued"
	BotStartDeliveryPending       = "pending"
	BotStartDeliveryFailed        = "failed"
)

// TruncateRunes truncates s to at most max runes without splitting UTF-8 sequences.
func TruncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	n := 0
	for i := range s {
		if n == max {
			return s[:i]
		}
		n++
	}
	return s
}

// BotStartLabel returns the required audit label for a bot-initiated start.
func BotStartLabel(by string) string {
	if by == "Szef" {
		return "start przez Szefa, niepotwierdzony przez dev"
	}
	return fmt.Sprintf("start przez %s, niepotwierdzony przez dev", by)
}

// AddedByLabel returns who added a card ("bot:<name>" / "<kind>:<name>" or "user/boss").
func AddedByLabel(origin *Origin) string {
	if origin == nil || strings.TrimSpace(origin.Name) == "" {
		return "user/boss"
	}
	if origin.Kind != "" {
		return origin.Kind + ":" + origin.Name
	}
	return "bot:" + origin.Name
}

// HostLocation returns the host's configured timezone from /etc/localtime, ignoring the process TZ env var
// so callers cannot shift the local calendar day window to bypass the 5/day limit. Falls back to time.Local.
func HostLocation() *time.Location {
	if resolved, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
		if _, zone, ok := strings.Cut(resolved, "zoneinfo/"); ok && zone != "" {
			if loc, lerr := time.LoadLocation(zone); lerr == nil {
				return loc
			}
		}
	}
	return time.Local
}

// BotStartDayWindow returns the [start, end) bounds of now's local calendar day (DST-safe).
func BotStartDayWindow(now time.Time) (start, end time.Time) {
	y, m, d := now.Date()
	start = time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	end = start.AddDate(0, 0, 1)
	return start, end
}

// BotStartHistoryEntry is one line in $XDG_STATE_HOME/dev/todo/bot-starts.jsonl.
type BotStartHistoryEntry struct {
	At            int64   `json:"at"`
	RequestID     string  `json:"request_id"`
	Project       string  `json:"project"`
	Boss          string  `json:"boss"`
	ID            int     `json:"id"`
	UID           string  `json:"uid,omitempty"`
	Title         string  `json:"title"`
	ContentHash   string  `json:"content_hash"`
	Origin        *Origin `json:"origin"`
	AddedBy       string  `json:"added_by"`
	StartedBy     *Origin `json:"started_by"`
	Via           string  `json:"via"`
	VerifiedByDev bool    `json:"verified_by_dev"`
	Label         string  `json:"label"`
	Quote         string  `json:"quote"`
	Receiver      string  `json:"receiver"`
	BossClosed    bool    `json:"boss_closed"`
	Delivery      string  `json:"delivery"`
}

func botStartsLogPath() (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "todo", "bot-starts.jsonl"), nil
}

// AppendBotStart appends entry to bot-starts.jsonl under an exclusive flock.
// If an entry with the same non-empty RequestID is already recorded, AppendBotStart is a no-op
// so crash-recovery retries never double-log or double-count against the daily cap.
func AppendBotStart(entry BotStartHistoryEntry) error {
	path, err := botStartsLogPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return errors.Join(err, f.Close())
	}
	if entry.RequestID != "" {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			var existing struct {
				RequestID string `json:"request_id"`
			}
			if err := json.Unmarshal(line, &existing); err == nil && existing.RequestID == entry.RequestID {
				return f.Close()
			}
		}
		if err := sc.Err(); err != nil {
			return errors.Join(err, f.Close())
		}
	}
	info, err := f.Stat()
	if err != nil {
		return errors.Join(err, f.Close())
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return errors.Join(err, f.Close())
	}
	var buf bytes.Buffer
	if info.Size() > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], info.Size()-1); err != nil {
			return errors.Join(err, f.Close())
		}
		if last[0] != '\n' {
			buf.WriteByte('\n')
		}
	}
	buf.Write(line)
	buf.WriteByte('\n')
	if _, err := f.Seek(0, 2); err != nil {
		return errors.Join(err, f.Close())
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		return errors.Join(err, f.Close())
	}
	if err := f.Sync(); err != nil {
		return errors.Join(err, f.Close())
	}
	return f.Close()
}

// ReadBotStarts returns all committed bot-start audit entries from bot-starts.jsonl (nil when missing).
// Holds LOCK_SH so concurrent appends via AppendBotStart never yield torn lines.
func ReadBotStarts() ([]BotStartHistoryEntry, error) {
	path, err := botStartsLogPath()
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ignoreMissing(err)
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var out []BotStartHistoryEntry
	n := 1
	for ; sc.Scan(); n++ {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var e BotStartHistoryEntry
		if err := json.Unmarshal(line, &e); err != nil {
			return nil, fmt.Errorf("%s line %d: %w", path, n, err)
		}
		out = append(out, e)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s line %d: %w", path, n, err)
	}
	return out, nil
}

// CountBotStartsDayFrom counts unique committed bot starts on now's local calendar day from entries
// plus optional extra in-flight/unresolved request IDs (e.g. pending_commit/failed records in BotStartState).
func CountBotStartsDayFrom(entries []BotStartHistoryEntry, extra map[string]int64, now time.Time) int {
	start, end := BotStartDayWindow(now)
	startUnix, endUnix := start.Unix(), end.Unix()
	seen := make(map[string]bool)
	count := 0
	for _, e := range entries {
		if e.At < startUnix || e.At >= endUnix {
			continue
		}
		if e.RequestID != "" {
			if seen[e.RequestID] {
				continue
			}
			seen[e.RequestID] = true
		}
		count++
	}
	for id, at := range extra {
		if at < startUnix || at >= endUnix || seen[id] {
			continue
		}
		seen[id] = true
		count++
	}
	return count
}

// CountBotStartsDay counts unique committed bot starts on now's local calendar day.
func CountBotStartsDay(now time.Time) (int, error) {
	entries, err := ReadBotStarts()
	if err != nil {
		return 0, err
	}
	return CountBotStartsDayFrom(entries, nil, now), nil
}

// BotStartRecord is the per-request idempotency record stored in bot-starts/<server-key>.json.
type BotStartRecord struct {
	RequestID     string  `json:"request_id"`
	Fingerprint   string  `json:"fingerprint"`
	Project       string  `json:"project"`
	Boss          string  `json:"boss"`
	ID            int     `json:"id"`
	UID           string  `json:"uid,omitempty"`
	Title         string  `json:"title"`
	ContentHash   string  `json:"content_hash"`
	Origin        *Origin `json:"origin,omitempty"`
	By            string  `json:"by"`
	Quote         string  `json:"quote"`
	StartedAt     int64   `json:"started_at"`
	Receiver      string  `json:"receiver"`
	BossClosed    bool    `json:"boss_closed"`
	DeliveryID    string  `json:"delivery_id"`
	Delivery      string  `json:"delivery"`
	Committed     bool    `json:"committed"`
	DailyUsed     int     `json:"daily_used"`
	TallyRecorded bool    `json:"tally_recorded,omitempty"`
	Notified      bool    `json:"notified,omitempty"`
}

type botStartFile struct {
	Records map[string]BotStartRecord `json:"records"`
}

// BotStartStore manages per-server idempotency state for dev bot todo start.
type BotStartStore struct {
	path string
}

// OpenBotStarts opens the bot-starts idempotency store for tmux socket.
func OpenBotStarts(socket string) (BotStartStore, error) {
	dir, err := config.StateDir()
	if err != nil {
		return BotStartStore{}, err
	}
	return BotStartStore{
		path: filepath.Join(dir, "bot-starts", config.ServerKey(socket)+".json"),
	}, nil
}

// BotStartFingerprint returns a deterministic SHA-256 hex digest of a start request's parameters.
func BotStartFingerprint(by, project string, id int, contentHash, quote string) string {
	data, err := json.Marshal(struct {
		By          string `json:"by"`
		Project     string `json:"project"`
		ID          int    `json:"id"`
		ContentHash string `json:"content_hash"`
		Quote       string `json:"quote"`
	}{by, project, id, contentHash, quote})
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// BotStartState provides locked access to the idempotency records inside WithLock.
type BotStartState struct {
	path    string
	records map[string]BotStartRecord
}

// UnresolvedDayTimestamps returns RequestID -> StartedAt for unresolved pending_commit/failed records.
func (st *BotStartState) UnresolvedDayTimestamps() map[string]int64 {
	out := make(map[string]int64)
	for id, rec := range st.records {
		if rec.Delivery == BotStartDeliveryPendingCommit || rec.Delivery == BotStartDeliveryFailed {
			out[id] = rec.StartedAt
		}
	}
	return out
}

// Get returns the record for requestID, if present.
func (st *BotStartState) Get(requestID string) (BotStartRecord, bool) {
	rec, ok := st.records[requestID]
	return rec, ok
}

// Put stores or updates rec in memory and persists the snapshot atomically.
func (st *BotStartState) Put(rec BotStartRecord, now time.Time) error {
	st.records[rec.RequestID] = rec
	return st.save(now)
}

// Delete removes requestID and persists the snapshot atomically.
func (st *BotStartState) Delete(requestID string, now time.Time) error {
	if _, ok := st.records[requestID]; !ok {
		return nil
	}
	delete(st.records, requestID)
	return st.save(now)
}

func (st *BotStartState) save(now time.Time) error {
	cutoff := now.Add(-BotStartRetention).Unix()
	for id, rec := range st.records {
		// Never prune unresolved pending_commit or failed records needed for crash recovery.
		if rec.Delivery == BotStartDeliveryPendingCommit || rec.Delivery == BotStartDeliveryFailed {
			continue
		}
		if rec.StartedAt > 0 && rec.StartedAt < cutoff {
			delete(st.records, id)
		}
	}
	data, err := json.Marshal(botStartFile{Records: st.records})
	if err != nil {
		return err
	}
	return openbot.WriteSnapshot(st.path, data, nil)
}

// WithLock acquires the per-server exclusive snapshot lock, loads existing records, and invokes fn.
func (s BotStartStore) WithLock(fn func(*BotStartState) error) error {
	lock, err := openbot.LockSnapshot(s.path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	st := &BotStartState{
		path:    s.path,
		records: map[string]BotStartRecord{},
	}
	data, err := os.ReadFile(s.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(bytes.TrimSpace(data)) > 0 {
		var f botStartFile
		if err := json.Unmarshal(data, &f); err != nil {
			return fmt.Errorf("bot-starts %s: %w", s.path, err)
		}
		if f.Records != nil {
			st.records = f.Records
		}
	}
	return fn(st)
}
