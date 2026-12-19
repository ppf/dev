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

// Delivery statuses persisted in BotStartRecord.Delivery.
const (
	BotStartDeliveryPendingCommit = "pending_commit"
	BotStartDeliveryQueued        = "queued"
	BotStartDeliveryPending       = "pending"
	BotStartDeliveryFailed        = "failed"
	BotStartDeliverySuperseded    = "superseded"
)

// Notification delivery states persisted in BotStartRecord.NoticeState.
const (
	BotStartNoticePending    = "pending"
	BotStartNoticeSent       = "sent"
	BotStartNoticeSuppressed = "suppressed"
)

const botStartStateVersion = 1

// hostLocaltimePath is overridable in tests to verify fail-closed behavior on missing or corrupt tzdata.
var hostLocaltimePath = "/etc/localtime"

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
	return fmt.Sprintf("start przez bota %s, niepotwierdzony przez dev", by)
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

// HostLocation reads /etc/localtime directly with time.LoadLocationFromTZData so process TZ and ZONEINFO
// environment variables cannot shift the calendar day window. Fails closed if /etc/localtime is unreadable or invalid.
func HostLocation() (*time.Location, error) {
	data, err := os.ReadFile(hostLocaltimePath)
	if err != nil {
		return nil, fmt.Errorf("read host timezone %s: %w", hostLocaltimePath, err)
	}
	loc, err := time.LoadLocationFromTZData("Local", data)
	if err != nil {
		return nil, fmt.Errorf("parse host timezone %s: %w", hostLocaltimePath, err)
	}
	return loc, nil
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

// BotStartRecord is the single durable state-wide record per bot start request in $XDG_STATE_HOME/dev/todo/bot-starts.json.
type BotStartRecord struct {
	RequestID            string  `json:"request_id"`
	Fingerprint          string  `json:"fingerprint"`
	Socket               string  `json:"socket"`
	Project              string  `json:"project"`
	Boss                 string  `json:"boss"`
	ID                   int     `json:"id"`
	UID                  string  `json:"uid,omitempty"`
	CardGen              string  `json:"card_gen,omitempty"`
	CardAdded            int64   `json:"card_added,omitempty"`
	PrevStartedAt        int64   `json:"prev_started_at,omitempty"`
	PrevStartedRequestID string  `json:"prev_started_request_id,omitempty"`
	Title                string  `json:"title"`
	ContentHash          string  `json:"content_hash"`
	Origin               *Origin `json:"origin,omitempty"`
	By                   string  `json:"by"`
	Quote                string  `json:"quote"`
	StartedAt            int64   `json:"started_at"`
	Receiver             string  `json:"receiver"`
	BossClosed           bool    `json:"boss_closed"`
	DeliveryID           string  `json:"delivery_id"`
	Delivery             string  `json:"delivery"`
	Committed            bool    `json:"committed"`
	DailyUsed            int     `json:"daily_used"`
	TallyRecorded        bool    `json:"tally_recorded,omitempty"`
	NoticeState          string  `json:"notice_state,omitempty"`
}

type botStartFile struct {
	Version int                       `json:"version"`
	Records map[string]BotStartRecord `json:"records"`
}

// BotStartStore manages the single state-wide lock, request state file (todo/bot-starts.json),
// and reconciled audit log (todo/bot-starts.jsonl) across all tmux servers.
type BotStartStore struct {
	lockPath    string
	statePath   string
	historyPath string
}

// OpenBotStarts opens the state-wide bot-starts store under $XDG_STATE_HOME/dev/todo.
func OpenBotStarts() (BotStartStore, error) {
	dir, err := config.StateDir()
	if err != nil {
		return BotStartStore{}, err
	}
	base := filepath.Join(dir, "todo")
	return BotStartStore{
		lockPath:    filepath.Join(base, "bot-starts.lock"),
		statePath:   filepath.Join(base, "bot-starts.json"),
		historyPath: filepath.Join(base, "bot-starts.jsonl"),
	}, nil
}

// StatePath returns the path to bot-starts.json.
func (s BotStartStore) StatePath() string { return s.statePath }

// HistoryPath returns the path to bot-starts.jsonl.
func (s BotStartStore) HistoryPath() string { return s.historyPath }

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

func isValidSHA256Hex(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isFinalizedDelivery(d string) bool {
	return d == BotStartDeliveryQueued || d == BotStartDeliveryPending
}

// signedByBot reports whether stored by is a signature as CheckBotBy gives it, whichever bot's.
func signedByBot(by string) bool {
	clean, err := CheckBotBy(by)
	return err == nil && clean == by
}

func validateBotStartRecord(key string, rec BotStartRecord) error {
	if err := openbot.CheckRequestID(rec.RequestID); err != nil {
		return fmt.Errorf("invalid request_id %q: %w", rec.RequestID, err)
	}
	if key != rec.RequestID {
		return fmt.Errorf("record key %q does not match request_id %q", key, rec.RequestID)
	}
	if rec.DeliveryID != "bot-start:"+rec.RequestID {
		return fmt.Errorf("record %q has invalid delivery_id %q", rec.RequestID, rec.DeliveryID)
	}
	if strings.TrimSpace(rec.Socket) == "" {
		return fmt.Errorf("record %q missing socket", rec.RequestID)
	}
	if rec.Project != "dev" || rec.Boss != "boss-dev" {
		return fmt.Errorf("record %q has unexpected project/boss %q/%q", rec.RequestID, rec.Project, rec.Boss)
	}
	if !signedByBot(rec.By) {
		return fmt.Errorf("record %q has invalid bot signature %q", rec.RequestID, rec.By)
	}
	if rec.ID < 1 {
		return fmt.Errorf("record %q has invalid card id %d", rec.RequestID, rec.ID)
	}
	if !isValidSHA256Hex(rec.ContentHash) {
		return fmt.Errorf("record %q has invalid content_hash", rec.RequestID)
	}
	if strings.TrimSpace(rec.Quote) == "" {
		return fmt.Errorf("record %q missing quote", rec.RequestID)
	}
	if rec.StartedAt <= 0 {
		return fmt.Errorf("record %q missing started_at", rec.RequestID)
	}
	wantFP := BotStartFingerprint(rec.By, rec.Project, rec.ID, rec.ContentHash, rec.Quote)
	if rec.Fingerprint != wantFP {
		return fmt.Errorf("record %q fingerprint mismatch (tampered or damaged record)", rec.RequestID)
	}
	switch rec.Delivery {
	case BotStartDeliveryPendingCommit, BotStartDeliveryFailed, BotStartDeliverySuperseded:
	case BotStartDeliveryQueued, BotStartDeliveryPending:
		if !rec.Committed {
			return fmt.Errorf("record %q is %s but committed=false", rec.RequestID, rec.Delivery)
		}
		if strings.TrimSpace(rec.Receiver) == "" {
			return fmt.Errorf("record %q is %s without receiver", rec.RequestID, rec.Delivery)
		}
	default:
		return fmt.Errorf("record %q has invalid delivery status %q", rec.RequestID, rec.Delivery)
	}
	switch rec.NoticeState {
	case "", BotStartNoticePending, BotStartNoticeSent, BotStartNoticeSuppressed:
	default:
		return fmt.Errorf("record %q has invalid notice_state %q", rec.RequestID, rec.NoticeState)
	}
	return nil
}

func validateBotStartHistoryEntry(e BotStartHistoryEntry) error {
	if e.At <= 0 {
		return errors.New("missing or non-positive at timestamp")
	}
	if err := openbot.CheckRequestID(e.RequestID); err != nil {
		return fmt.Errorf("invalid request_id: %w", err)
	}
	if e.Project != "dev" || e.Boss != "boss-dev" {
		return fmt.Errorf("unexpected project/boss %q/%q", e.Project, e.Boss)
	}
	if e.ID < 1 {
		return fmt.Errorf("invalid card id %d", e.ID)
	}
	if !isValidSHA256Hex(e.ContentHash) {
		return errors.New("invalid content_hash")
	}
	if e.StartedBy == nil || e.StartedBy.Kind != "bot" || !signedByBot(e.StartedBy.Name) {
		return errors.New("invalid started_by")
	}
	if e.Via != ViaBot || e.VerifiedByDev {
		return errors.New("invalid provenance")
	}
	if strings.TrimSpace(e.Label) == "" || strings.TrimSpace(e.Quote) == "" || strings.TrimSpace(e.Receiver) == "" {
		return errors.New("missing required audit text fields")
	}
	if !isFinalizedDelivery(e.Delivery) {
		return fmt.Errorf("invalid delivery %q", e.Delivery)
	}
	return nil
}

func readValidatedHistory(path string) (entries []BotStartHistoryEntry, exists bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, true, fmt.Errorf("bot-starts history %s is empty", path)
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	seen := map[string]bool{}
	n := 1
	for ; sc.Scan(); n++ {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if line[0] != '{' {
			return nil, true, fmt.Errorf("bot-starts history %s line %d: expected JSON object", path, n)
		}
		var e BotStartHistoryEntry
		if err := json.Unmarshal(line, &e); err != nil {
			return nil, true, fmt.Errorf("bot-starts history %s line %d: %w", path, n, err)
		}
		if err := validateBotStartHistoryEntry(e); err != nil {
			return nil, true, fmt.Errorf("bot-starts history %s line %d: %w", path, n, err)
		}
		if seen[e.RequestID] {
			return nil, true, fmt.Errorf("bot-starts history %s line %d: duplicate request_id %q", path, n, e.RequestID)
		}
		seen[e.RequestID] = true
		entries = append(entries, e)
	}
	if err := sc.Err(); err != nil {
		return nil, true, fmt.Errorf("bot-starts history %s line %d: %w", path, n, err)
	}
	if len(entries) == 0 {
		return nil, true, fmt.Errorf("bot-starts history %s contains no valid entries", path)
	}
	return entries, true, nil
}

func readValidatedStateFile(path string) (records map[string]BotStartRecord, exists bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]BotStartRecord{}, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, true, fmt.Errorf("bot-starts state %s is empty or damaged", path)
	}
	var f botStartFile
	if err := json.Unmarshal(trimmed, &f); err != nil {
		return nil, true, fmt.Errorf("bot-starts state %s: %w", path, err)
	}
	if f.Version != botStartStateVersion || f.Records == nil {
		return nil, true, fmt.Errorf("bot-starts state %s has invalid version (%d) or missing records map", path, f.Version)
	}
	for k, rec := range f.Records {
		if err := validateBotStartRecord(k, rec); err != nil {
			return nil, true, fmt.Errorf("bot-starts state %s: %w", path, err)
		}
	}
	return f.Records, true, nil
}

func reconcileBotStartStore(statePath, historyPath string) (map[string]BotStartRecord, []BotStartHistoryEntry, error) {
	records, stateExists, err := readValidatedStateFile(statePath)
	if err != nil {
		return nil, nil, err
	}
	entries, histExists, err := readValidatedHistory(historyPath)
	if err != nil {
		return nil, nil, err
	}
	if !stateExists && !histExists {
		// Genuinely new installation: neither file exists.
		return records, nil, nil
	}
	if !stateExists && histExists {
		return nil, nil, fmt.Errorf("bot-starts state %s is missing while history %s has %d entries", statePath, historyPath, len(entries))
	}
	histByID := make(map[string]BotStartHistoryEntry, len(entries))
	for _, e := range entries {
		histByID[e.RequestID] = e
		rec, ok := records[e.RequestID]
		if !ok {
			return nil, nil, fmt.Errorf("bot-starts state %s is missing history request_id %q", statePath, e.RequestID)
		}
		if rec.Delivery == BotStartDeliverySuperseded {
			return nil, nil, fmt.Errorf("bot-starts conflict: request_id %q is superseded in state but present in history", e.RequestID)
		}
		if rec.Project != e.Project || rec.Boss != e.Boss || rec.ID != e.ID || rec.UID != e.UID ||
			rec.ContentHash != e.ContentHash || rec.By != e.StartedBy.Name || rec.Quote != e.Quote {
			return nil, nil, fmt.Errorf("bot-starts mismatch between state and history for request_id %q", e.RequestID)
		}
		if isFinalizedDelivery(rec.Delivery) {
			if rec.StartedAt != e.At || rec.Receiver != e.Receiver || rec.BossClosed != e.BossClosed || rec.Delivery != e.Delivery {
				return nil, nil, fmt.Errorf("bot-starts finalized audit mismatch between state and history for request_id %q", e.RequestID)
			}
		}
	}
	for id, rec := range records {
		if isFinalizedDelivery(rec.Delivery) {
			if _, ok := histByID[id]; !ok {
				return nil, nil, fmt.Errorf("bot-starts history %s is missing finalized request_id %q (history moved, emptied, or truncated)", historyPath, id)
			}
		}
	}
	return records, entries, nil
}

// BotStartState provides locked access to the unified state-wide bot-start records and audit history.
type BotStartState struct {
	statePath   string
	historyPath string
	records     map[string]BotStartRecord
	entries     []BotStartHistoryEntry
	histByID    map[string]BotStartHistoryEntry
	writable    bool
}

// Entries returns a shallow copy of the validated history entries.
func (st *BotStartState) Entries() []BotStartHistoryEntry {
	out := make([]BotStartHistoryEntry, len(st.entries))
	copy(out, st.entries)
	return out
}

// HistoryEntry returns the recorded history entry for requestID, if present.
func (st *BotStartState) HistoryEntry(requestID string) (BotStartHistoryEntry, bool) {
	e, ok := st.histByID[requestID]
	return e, ok
}

// Get returns the record for requestID, if present.
func (st *BotStartState) Get(requestID string) (BotStartRecord, bool) {
	rec, ok := st.records[requestID]
	return rec, ok
}

// UnresolvedDayTimestamps returns RequestID -> StartedAt for unresolved pending_commit/failed records.
// Superseded records are excluded so obsolete intents do not consume quota indefinitely.
func (st *BotStartState) UnresolvedDayTimestamps() map[string]int64 {
	out := make(map[string]int64)
	for id, rec := range st.records {
		if rec.Delivery == BotStartDeliveryPendingCommit || rec.Delivery == BotStartDeliveryFailed {
			out[id] = rec.StartedAt
		}
	}
	return out
}

// DayCount counts unique committed and unresolved in-flight bot starts on now's local calendar day.
func (st *BotStartState) DayCount(now time.Time) int {
	return CountBotStartsDayFrom(st.entries, st.UnresolvedDayTimestamps(), now)
}

// HasNewerRecordForCard reports whether any non-superseded record other than exceptRequestID exists for the
// same card on socket with StartedAt >= sinceAt.
func (st *BotStartState) HasNewerRecordForCard(socket, boss string, id int, uid, gen, exceptRequestID string, sinceAt int64) bool {
	for reqID, rec := range st.records {
		if reqID == exceptRequestID || rec.Socket != socket || rec.Boss != boss || rec.Delivery == BotStartDeliverySuperseded {
			continue
		}
		sameCard := false
		switch {
		case uid != "" || rec.UID != "":
			sameCard = uid != "" && rec.UID == uid
		case gen != "" && rec.CardGen != "":
			sameCard = rec.CardGen == gen
		default:
			sameCard = rec.ID == id
		}
		if sameCard && rec.StartedAt >= sinceAt {
			return true
		}
	}
	return false
}

// PendingNotices returns finalized committed records on socket whose notification has not yet been sent or suppressed.
func (st *BotStartState) PendingNotices(socket string) []BotStartRecord {
	var out []BotStartRecord
	for _, rec := range st.records {
		if rec.Socket != socket || !rec.Committed || !isFinalizedDelivery(rec.Delivery) {
			continue
		}
		if rec.NoticeState == "" || rec.NoticeState == BotStartNoticePending {
			out = append(out, rec)
		}
	}
	return out
}

// Put validates rec, stores it in memory, and atomically persists bot-starts.json.
func (st *BotStartState) Put(rec BotStartRecord) error {
	if !st.writable {
		return errors.New("bot-starts state opened read-only")
	}
	if err := validateBotStartRecord(rec.RequestID, rec); err != nil {
		return err
	}
	if isFinalizedDelivery(rec.Delivery) {
		if _, ok := st.histByID[rec.RequestID]; !ok {
			return fmt.Errorf("cannot finalize record %q before history append", rec.RequestID)
		}
	}
	st.records[rec.RequestID] = rec
	return st.save()
}

// Delete removes requestID from state and persists bot-starts.json. Only valid for uncommitted records not in history.
func (st *BotStartState) Delete(requestID string) error {
	if !st.writable {
		return errors.New("bot-starts state opened read-only")
	}
	if _, inHist := st.histByID[requestID]; inHist {
		return fmt.Errorf("cannot delete request_id %q already recorded in history", requestID)
	}
	if _, ok := st.records[requestID]; !ok {
		return nil
	}
	delete(st.records, requestID)
	return st.save()
}

// AppendHistory appends entry to bot-starts.jsonl under the already-held state-wide exclusive lock.
// Idempotent when an identical entry with the same RequestID is already recorded.
func (st *BotStartState) AppendHistory(entry BotStartHistoryEntry) error {
	if !st.writable {
		return errors.New("bot-starts state opened read-only")
	}
	if err := validateBotStartHistoryEntry(entry); err != nil {
		return err
	}
	if existing, ok := st.histByID[entry.RequestID]; ok {
		if existing.Project != entry.Project || existing.Boss != entry.Boss || existing.ID != entry.ID ||
			existing.UID != entry.UID || existing.ContentHash != entry.ContentHash || existing.Quote != entry.Quote {
			return fmt.Errorf("bot-starts history conflict for request_id %q", entry.RequestID)
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(st.historyPath), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(st.historyPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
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
	if err := f.Close(); err != nil {
		return err
	}
	st.entries = append(st.entries, entry)
	st.histByID[entry.RequestID] = entry
	return nil
}

func (st *BotStartState) save() error {
	data, err := json.Marshal(botStartFile{
		Version: botStartStateVersion,
		Records: st.records,
	})
	if err != nil {
		return err
	}
	return openbot.WriteSnapshot(st.statePath, data, nil)
}

func (s BotStartStore) openLock(exclusive bool) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(s.lockPath), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func (s BotStartStore) withLock(exclusive bool, fn func(*BotStartState) error) error {
	lock, err := s.openLock(exclusive)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	records, entries, err := reconcileBotStartStore(s.statePath, s.historyPath)
	if err != nil {
		return err
	}
	histByID := make(map[string]BotStartHistoryEntry, len(entries))
	for _, e := range entries {
		histByID[e.RequestID] = e
	}
	st := &BotStartState{
		statePath:   s.statePath,
		historyPath: s.historyPath,
		records:     records,
		entries:     entries,
		histByID:    histByID,
		writable:    exclusive,
	}
	return fn(st)
}

// WithLock acquires the state-wide exclusive lock across all tmux servers, reconciles bot-starts.json
// and bot-starts.jsonl, and invokes fn.
func (s BotStartStore) WithLock(fn func(*BotStartState) error) error {
	return s.withLock(true, fn)
}

// WithReadLock acquires the state-wide shared lock, reconciles bot-starts.json and bot-starts.jsonl, and invokes fn.
func (s BotStartStore) WithReadLock(fn func(*BotStartState) error) error {
	return s.withLock(false, fn)
}

// ReadBotStarts returns all committed bot-start audit entries after validating and reconciling under the shared lock.
func ReadBotStarts() ([]BotStartHistoryEntry, error) {
	store, err := OpenBotStarts()
	if err != nil {
		return nil, err
	}
	var out []BotStartHistoryEntry
	err = store.WithReadLock(func(st *BotStartState) error {
		out = st.Entries()
		return nil
	})
	return out, err
}

// CountBotStartsDay counts unique committed and unresolved bot starts on now's local calendar day
// after validating and reconciling state under the shared lock.
func CountBotStartsDay(now time.Time) (int, error) {
	store, err := OpenBotStarts()
	if err != nil {
		return 0, err
	}
	var used int
	err = store.WithReadLock(func(st *BotStartState) error {
		used = st.DayCount(now)
		return nil
	})
	return used, err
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
