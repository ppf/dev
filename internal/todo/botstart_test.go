package todo

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/sidebar"
)

func makeValidRecord(reqID, sock string, id int, at int64, delivery string) BotStartRecord {
	hash := strings.Repeat("a", 64)
	quote := "Zacznij kartę"
	return BotStartRecord{
		RequestID:   reqID,
		Fingerprint: BotStartFingerprint("Szef", "dev", id, hash, quote),
		Socket:      sock,
		Project:     "dev",
		Boss:        "boss-dev",
		ID:          id,
		Title:       "Task",
		ContentHash: hash,
		By:          "Szef",
		Quote:       quote,
		StartedAt:   at,
		Receiver:    "boss-dev",
		DeliveryID:  "bot-start:" + reqID,
		Delivery:    delivery,
		Committed:   delivery == BotStartDeliveryQueued || delivery == BotStartDeliveryPending || delivery == BotStartDeliveryFailed,
		NoticeState: BotStartNoticePending,
	}
}

func TestSignedByBot(t *testing.T) {
	for by, want := range map[string]bool{"Szef": true, "Any bot": true, "": false, "a\nb": false, " x": false, "a  b": false, strings.Repeat("x", 41): false} {
		if got := signedByBot(by); got != want {
			t.Errorf("signedByBot(%q) = %t, want %t", by, got, want)
		}
	}
}

func makeValidHistory(rec BotStartRecord) BotStartHistoryEntry {
	return BotStartHistoryEntry{
		At:            rec.StartedAt,
		RequestID:     rec.RequestID,
		Project:       rec.Project,
		Boss:          rec.Boss,
		ID:            rec.ID,
		UID:           rec.UID,
		Title:         rec.Title,
		ContentHash:   rec.ContentHash,
		AddedBy:       AddedByLabel(rec.Origin),
		StartedBy:     &Origin{Kind: "bot", Name: rec.By},
		Via:           ViaBot,
		VerifiedByDev: false,
		Label:         BotStartLabel(rec.By),
		Quote:         rec.Quote,
		Receiver:      rec.Receiver,
		BossClosed:    rec.BossClosed,
		Delivery:      rec.Delivery,
	}
}

func TestBotStartHistoryAndDailyCount(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	if got := BotStartLabel("Szef"); got != "start przez bota Szef, niepotwierdzony przez dev" {
		t.Fatalf("BotStartLabel(Szef) = %q", got)
	}
	if got := BotStartLabel("Inny"); got != "start przez bota Inny, niepotwierdzony przez dev" {
		t.Fatalf("BotStartLabel(Inny) = %q", got)
	}
	if got := AddedByLabel(&Origin{Kind: "bot", Name: "Planista"}); got != "bot:Planista" {
		t.Fatalf("AddedByLabel(bot) = %q", got)
	}
	if got := AddedByLabel(nil); got != "user/boss" {
		t.Fatalf("AddedByLabel(nil) = %q", got)
	}

	// Genuinely new installation: neither state nor history exists -> 0 used, nil entries, no error.
	loc := time.FixedZone("CET", 3600)
	day1 := time.Date(2026, 12, 16, 10, 0, 0, 0, loc)
	day1Late := time.Date(2026, 12, 16, 23, 59, 0, 0, loc)
	day2 := time.Date(2026, 12, 17, 0, 0, 1, 0, loc)

	if entries, err := ReadBotStarts(); err != nil || len(entries) != 0 {
		t.Fatalf("fresh install ReadBotStarts = (%d, %v), want (0, nil)", len(entries), err)
	}
	if n, err := CountBotStartsDay(day1); err != nil || n != 0 {
		t.Fatalf("fresh install CountBotStartsDay = (%d, %v), want (0, nil)", n, err)
	}

	st, err := OpenBotStarts()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.WithLock(func(s *BotStartState) error {
		for i := 1; i <= 5; i++ {
			rec := makeValidRecord("req-"+string(rune('0'+i)), "/tmp/sock-a", i, day1.Add(time.Duration(i)*time.Minute).Unix(), BotStartDeliveryQueued)
			if err := s.AppendHistory(makeValidHistory(rec)); err != nil {
				return err
			}
			if err := s.Put(rec); err != nil {
				return err
			}
		}
		// Identical AppendHistory for same RequestID is idempotent.
		rec1, _ := s.Get("req-1")
		return s.AppendHistory(makeValidHistory(rec1))
	}); err != nil {
		t.Fatal(err)
	}

	entries, err := ReadBotStarts()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 5 {
		t.Fatalf("entries = %d, want 5", len(entries))
	}
	if entries[0].Label != "start przez bota Szef, niepotwierdzony przez dev" || entries[0].VerifiedByDev {
		t.Errorf("unexpected entry[0]: %+v", entries[0])
	}
	if n, err := CountBotStartsDay(day1Late); err != nil || n != 5 {
		t.Fatalf("CountBotStartsDay(day1Late) = %d, %v, want 5", n, err)
	}
	if n, err := CountBotStartsDay(day2); err != nil || n != 0 {
		t.Fatalf("CountBotStartsDay(day2) = %d, %v, want 0", n, err)
	}
}

func TestBotStartStoreIntegrityAndReconciliation(t *testing.T) {
	loc := time.FixedZone("CET", 3600)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, loc)

	seedFive := func(t *testing.T) BotStartStore {
		t.Helper()
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		st, err := OpenBotStarts()
		if err != nil {
			t.Fatal(err)
		}
		if err := st.WithLock(func(s *BotStartState) error {
			for i := 1; i <= 5; i++ {
				rec := makeValidRecord("req-"+string(rune('0'+i)), "/tmp/sock-1", i, now.Unix()+int64(i), BotStartDeliveryQueued)
				if err := s.AppendHistory(makeValidHistory(rec)); err != nil {
					return err
				}
				if err := s.Put(rec); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return st
	}

	// Finding 6: replacing a history line with {}, null, or a duplicate row must refuse.
	for _, tc := range []struct {
		name string
		edit func(t *testing.T, st BotStartStore)
	}{
		{
			name: "history line replaced with {}",
			edit: func(t *testing.T, st BotStartStore) {
				raw, _ := os.ReadFile(st.HistoryPath())
				lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
				lines[0] = "{}"
				_ = os.WriteFile(st.HistoryPath(), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
			},
		},
		{
			name: "history line replaced with null",
			edit: func(t *testing.T, st BotStartStore) {
				raw, _ := os.ReadFile(st.HistoryPath())
				lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
				lines[0] = "null"
				_ = os.WriteFile(st.HistoryPath(), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
			},
		},
		{
			name: "history line replaced with duplicate row",
			edit: func(t *testing.T, st BotStartStore) {
				raw, _ := os.ReadFile(st.HistoryPath())
				lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
				lines[0] = lines[1]
				_ = os.WriteFile(st.HistoryPath(), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
			},
		},
		{
			name: "state record signed with a malformed name, fingerprint matching",
			edit: func(t *testing.T, st BotStartStore) {
				raw, _ := os.ReadFile(st.StatePath())
				var f botStartFile
				if err := json.Unmarshal(raw, &f); err != nil {
					t.Fatal(err)
				}
				rec := f.Records["req-1"]
				rec.By = "a\nb"
				rec.Fingerprint = BotStartFingerprint(rec.By, rec.Project, rec.ID, rec.ContentHash, rec.Quote)
				f.Records["req-1"] = rec
				out, _ := json.Marshal(f)
				_ = os.WriteFile(st.StatePath(), out, 0o600)
			},
		},
		{
			name: "history row started by a 41-character name",
			edit: func(t *testing.T, st BotStartStore) {
				raw, _ := os.ReadFile(st.HistoryPath())
				_ = os.WriteFile(st.HistoryPath(), []byte(strings.Replace(string(raw), `"name":"Szef"`, `"name":"`+strings.Repeat("x", 41)+`"`, 1)), 0o600)
			},
		},
		{
			name: "history emptied",
			edit: func(t *testing.T, st BotStartStore) {
				_ = os.WriteFile(st.HistoryPath(), nil, 0o600)
			},
		},
		{
			name: "history moved aside while finalized records exist",
			edit: func(t *testing.T, st BotStartStore) {
				_ = os.Remove(st.HistoryPath())
			},
		},
		{
			name: "history shortened by removing a row",
			edit: func(t *testing.T, st BotStartStore) {
				raw, _ := os.ReadFile(st.HistoryPath())
				lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
				_ = os.WriteFile(st.HistoryPath(), []byte(strings.Join(lines[:4], "\n")+"\n"), 0o600)
			},
		},
		{
			name: "state file missing while history exists",
			edit: func(t *testing.T, st BotStartStore) {
				_ = os.Remove(st.StatePath())
			},
		},
		{
			name: "state file emptied",
			edit: func(t *testing.T, st BotStartStore) {
				_ = os.WriteFile(st.StatePath(), nil, 0o600)
			},
		},
		{
			name: "state file replaced with {}",
			edit: func(t *testing.T, st BotStartStore) {
				_ = os.WriteFile(st.StatePath(), []byte("{}"), 0o600)
			},
		},
		{
			name: "state record card ID tampered to 777",
			edit: func(t *testing.T, st BotStartStore) {
				raw, _ := os.ReadFile(st.StatePath())
				var f botStartFile
				if err := json.Unmarshal(raw, &f); err != nil {
					t.Fatal(err)
				}
				rec := f.Records["req-1"]
				rec.ID = 777
				f.Records["req-1"] = rec
				out, _ := json.Marshal(f)
				_ = os.WriteFile(st.StatePath(), out, 0o600)
			},
		},
		{
			name: "pending record ID tampered",
			edit: func(t *testing.T, st BotStartStore) {
				raw, _ := os.ReadFile(st.StatePath())
				var f botStartFile
				if err := json.Unmarshal(raw, &f); err != nil {
					t.Fatal(err)
				}
				p := makeValidRecord("req-pending", "/tmp/sock-1", 9, now.Unix(), BotStartDeliveryPendingCommit)
				p.ID = 999
				f.Records["req-pending"] = p
				out, _ := json.Marshal(f)
				_ = os.WriteFile(st.StatePath(), out, 0o600)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := seedFive(t)
			tc.edit(t, st)
			if _, err := ReadBotStarts(); err == nil {
				t.Fatalf("ReadBotStarts succeeded on %s, want error", tc.name)
			}
			if _, err := CountBotStartsDay(now); err == nil {
				t.Fatalf("CountBotStartsDay succeeded on %s, want error", tc.name)
			}
			if err := st.WithLock(func(*BotStartState) error { return nil }); err == nil {
				t.Fatalf("WithLock succeeded on %s, want error", tc.name)
			}
		})
	}

	// Legitimate Crash Cut B (history appended, state still pending_commit) must be allowed to reconcile.
	t.Run("crash cut B reconciles cleanly", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		st, err := OpenBotStarts()
		if err != nil {
			t.Fatal(err)
		}
		if err := st.WithLock(func(s *BotStartState) error {
			rec := makeValidRecord("req-cut-b", "/tmp/sock-1", 1, now.Unix(), BotStartDeliveryPendingCommit)
			if err := s.Put(rec); err != nil {
				return err
			}
			hist := makeValidHistory(rec)
			hist.Delivery = BotStartDeliveryQueued
			return s.AppendHistory(hist)
		}); err != nil {
			t.Fatal(err)
		}
		if n, err := CountBotStartsDay(now); err != nil || n != 1 {
			t.Fatalf("Crash Cut B CountBotStartsDay = (%d, %v), want (1, nil)", n, err)
		}
	})
}

func TestHostLocationDirectAndFailClosed(t *testing.T) {
	// Finding 7 first half: ZONEINFO pointing host's zone name at Pacific/Kiritimati tzdata (+14) must not shift HostLocation.
	rawHost, err := os.ReadFile("/etc/localtime")
	if err != nil {
		t.Skip("/etc/localtime unreadable on this host")
	}
	wantLoc, err := time.LoadLocationFromTZData("Local", rawHost)
	if err != nil {
		t.Fatal(err)
	}
	if resolved, rerr := filepath.EvalSymlinks("/etc/localtime"); rerr == nil {
		if _, zone, ok := strings.Cut(resolved, "zoneinfo/"); ok && zone != "" {
			if kiritimatiBytes, kerr := os.ReadFile("/usr/share/zoneinfo/Pacific/Kiritimati"); kerr == nil {
				fakeZoneDir := t.TempDir()
				spoofPath := filepath.Join(fakeZoneDir, filepath.FromSlash(zone))
				if err := os.MkdirAll(filepath.Dir(spoofPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(spoofPath, kiritimatiBytes, 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("ZONEINFO", fakeZoneDir)
				t.Setenv("TZ", "Pacific/Kiritimati")
				// Sanity check: time.LoadLocation(zone) IS fooled by ZONEINFO (what pre-fix HostLocation did).
				spoofedLoc, serr := time.LoadLocation(zone)
				if serr != nil {
					t.Fatalf("sanity time.LoadLocation(%q) under fake ZONEINFO: %v", zone, serr)
				}
				probe := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
				_, spoofOff := probe.In(spoofedLoc).Zone()
				_, wantOff := probe.In(wantLoc).Zone()
				if spoofOff == wantOff && zone != "Pacific/Kiritimati" {
					t.Fatalf("expected fake ZONEINFO to shift %q offset (both %d)", zone, spoofOff)
				}
				loc, err := HostLocation()
				if err != nil {
					t.Fatalf("HostLocation with spoofed ZONEINFO: %v", err)
				}
				_, gotOff := probe.In(loc).Zone()
				if gotOff != wantOff {
					t.Fatalf("Finding 7: HostLocation offset = %d, want /etc/localtime offset %d (spoofed=%d)", gotOff, wantOff, spoofOff)
				}
			}
		}
	}

	// Missing or corrupt /etc/localtime must fail closed (never silently fall back to time.Local).
	orig := hostLocaltimePath
	t.Cleanup(func() { hostLocaltimePath = orig })

	hostLocaltimePath = filepath.Join(t.TempDir(), "missing-localtime")
	if _, err := HostLocation(); err == nil {
		t.Fatal("missing localtime must fail closed")
	}
	corrupt := filepath.Join(t.TempDir(), "corrupt-localtime")
	_ = os.WriteFile(corrupt, []byte("not-tzif-data"), 0o600)
	hostLocaltimePath = corrupt
	if _, err := HostLocation(); err == nil {
		t.Fatal("corrupt localtime must fail closed")
	}
}

func TestStrictBossOwnershipAndChecks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Unix(1_800_000_000, 0)

	// Finding 3: list owned by boss-DEV refused when opened as boss-dev with WithStrictBoss.
	sDEV, err := BotStore("DEV", "/tmp/sock-case")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sDEV.Add(Item{Text: "Foreign card", Details: "d"}, now); err != nil {
		t.Fatal(err)
	}
	sDev, err := BotStore("dev", "/tmp/sock-case")
	if err != nil {
		t.Fatal(err)
	}
	sDevStrict := sDev.WithStrictBoss().WithStrictChecks()
	if _, err := os.Stat(sDevStrict.path); err == nil {
		// On case-insensitive volumes (macOS APFS), sDev.path aliases sDEV.path and MUST be refused.
		if _, rerr := sDevStrict.Read(now); rerr == nil {
			t.Fatal("Finding 3: strict boss-dev read succeeded against boss-DEV list file")
		}
	}

	// Explicit foreign f.Boss inside a matching-case file must also be refused on every OS.
	sOther, err := BotStore("dev", "/tmp/sock-foreign-boss")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(sOther.path), 0o700); err != nil {
		t.Fatal(err)
	}
	foreignJSON := `{"boss":"boss-DEV","next":2,"items":[{"id":1,"text":"Foreign","added":1800000000}]}`
	if err := os.WriteFile(sOther.path, []byte(foreignJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := sOther.WithStrictBoss().Read(now); err == nil || !strings.Contains(err.Error(), `belongs to "boss-DEV"`) {
		t.Fatalf("foreign f.Boss read = %v, want belongs to boss-DEV error", err)
	}

	// Corrupt checks cache must fail closed under WithStrictChecks without deleting the file.
	sChk, err := BotStore("dev", "/tmp/sock-strict-checks")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sChk.Add(Item{Text: "Card", Details: "d"}, now); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(sChk.checksPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sChk.checksPath(), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := sChk.WithStrictChecks().Read(now); err == nil {
		t.Fatal("WithStrictChecks must fail closed on corrupt checks cache")
	}
	if _, err := os.Stat(sChk.checksPath()); err != nil {
		t.Fatalf("WithStrictChecks must not delete corrupt checks cache: %v", err)
	}
}

func TestStartWithBotGuardsAndShownLine(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Unix(1_800_000_000, 0)
	live := Owner{
		Name:    "boss-dev",
		Workers: []sidebar.Session{{Name: "w-live", ID: "w-live", Agent: "Claude", State: agent.Working}},
	}
	link := func(n string) *Session { return &Session{ID: n, Name: n} }

	seed := func(t *testing.T, it Item) (Store, Shown) {
		t.Helper()
		s := store(t)
		if err := s.update(now, func(f *file) error {
			it.ID = 1
			it.Added = now.Unix()
			it.Created = now.Unix()
			f.Items = []Item{it}
			f.Next = 2
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return s, placed(t, s, live, 1, now)
	}

	refusedCases := []struct {
		name     string
		it       Item
		hash     string // "" means use sh.ContentHash()
		wantCode string
	}{
		{
			name:     "hand-on card with options",
			it:       Item{Text: "Hand on?", Options: []string{"Hand it on", "Drop it"}, HandOn: &HandOnSpec{TargetBoss: "boss-dev", BriefSHA256: "abc", Revision: 1}},
			wantCode: "is_hand_on",
		},
		{
			name:     "hand-on card even without options",
			it:       Item{Text: "Hand on bare", HandOn: &HandOnSpec{TargetBoss: "boss-dev", BriefSHA256: "abc", Revision: 1}},
			wantCode: "is_hand_on",
		},
		{
			name:     "ask with options",
			it:       Item{Text: "Proceed?", Options: []string{"Yes", "No"}},
			wantCode: "is_ask",
		},
		{
			name:     "clear offer consent card",
			it:       Item{Text: "Clear manager?", ClearOffer: true},
			wantCode: "is_ask",
		},
		{
			name:     "wrong content hash",
			it:       Item{Text: "Regular card", On: Boss},
			hash:     strings.Repeat("0", 64),
			wantCode: "content_changed",
		},
		{
			name:     "already started under 10m",
			it:       Item{Text: "Started card", On: Boss, Started: &Started{At: now.Add(-2 * time.Minute).Unix(), To: "boss-dev"}},
			wantCode: "already_started",
		},
		{
			name:     "live worker card not startable",
			it:       Item{Text: "Live worker", On: "w-live", Session: link("w-live")},
			wantCode: "not_startable",
		},
		{
			name:     "doing card not startable",
			it:       Item{Text: "Boss doing", On: Boss, Doing: &Doing{Text: "working", At: now.Unix()}},
			wantCode: "not_startable",
		},
		{
			name:     "waiting on person not startable",
			it:       Item{Text: "Waiting", On: "Marek"},
			wantCode: "not_startable",
		},
	}

	for _, tc := range refusedCases {
		t.Run(tc.name, func(t *testing.T) {
			s, sh := seed(t, tc.it)
			h := tc.hash
			if h == "" {
				h = sh.ContentHash()
			}
			_, _, err := s.StartWith(sh, StartCheck{
				ContentHash: h,
				Bot:         &BotStartMeta{By: "Szef", Quote: "start #1", RequestID: "r1"},
			}, "boss-dev", now)
			var sr StartRefusal
			if !errors.As(err, &sr) {
				t.Fatalf("err = %v, want StartRefusal(%q)", err, tc.wantCode)
			}
			if sr.Code != tc.wantCode {
				t.Errorf("code = %q, want %q (err=%v)", sr.Code, tc.wantCode, err)
			}
			if !errors.As(err, new(Refused)) {
				t.Errorf("StartRefusal must unwrap to todo.Refused")
			}
		})
	}

	// Finding 4: open ask with For:1 blocks StartWith even when hash matches, and StartLate + live worker is refused.
	t.Run("Finding 4: WaitsOn ask and StartLate live worker refused", func(t *testing.T) {
		s, sh := seed(t, Item{Text: "Parked card", On: Boss})
		if _, err := s.Add(Item{Text: "Start #1?", Options: []string{"Start", "Decline"}, For: 1}, now); err != nil {
			t.Fatal(err)
		}
		_, _, err := s.StartWith(sh, StartCheck{
			ContentHash: sh.ContentHash(),
			Bot:         &BotStartMeta{By: "Szef", Quote: "start #1", RequestID: "r-ask"},
			EvalOwner:   func(time.Time) (Owner, error) { return live, nil },
		}, "boss-dev", now)
		var sr StartRefusal
		if !errors.As(err, &sr) || sr.Code != StartErrNotStartable {
			t.Fatalf("WaitsOn ask got %v, want StartRefusal(not_startable)", err)
		}

		// StartLate + live worker must be refused by BotStartEligibility and StartWith.
		s2, sh2 := seed(t, Item{
			Text:    "Late active worker",
			On:      "w-live",
			Session: link("w-live"),
			Started: &Started{At: now.Add(-11 * time.Minute).Unix(), To: "boss-dev"},
		})
		if code, eerr := BotStartEligibility(sh2, live, now); eerr == nil || code != StartErrNotStartable {
			t.Fatalf("BotStartEligibility(late+live) = (%q, %v), want not_startable", code, eerr)
		}
		_, _, err = s2.StartWith(sh2, StartCheck{
			ContentHash: sh2.ContentHash(),
			Bot:         &BotStartMeta{By: "Szef", Quote: "start #1", RequestID: "r-late-live"},
			EvalOwner:   func(time.Time) (Owner, error) { return live, nil },
		}, "boss-dev", now)
		if !errors.As(err, &sr) || sr.Code != StartErrNotStartable {
			t.Fatalf("StartLate+live got %v, want StartRefusal(not_startable)", err)
		}

		// Closed boss's own stale Doing stays eligible (matching page To do behavior).
		closedOwner := Owner{Name: "boss-dev", Closed: true}
		_, shClosed := seed(t, Item{Text: "Closed boss stale doing", On: Boss, Doing: &Doing{Text: "old", At: now.Unix()}})
		shClosed.Status, shClosed.StatusOn = closedOwner.Status(shClosed)
		shClosed.Placement = closedOwner.place(shClosed)
		if code, eerr := BotStartEligibility(shClosed, closedOwner, now); eerr != nil {
			t.Fatalf("closed boss stale Doing refused: (%q, %v)", code, eerr)
		}
	})

	// Content changes via SetContext / SetSchedule must be caught under the list lock.
	t.Run("SetContext and SetSchedule invalidate content hash", func(t *testing.T) {
		s, sh := seed(t, Item{Text: "Card", On: Boss, Details: "d"})
		origHash := sh.ContentHash()
		if err := s.SetContext(1, "Card", []string{"added context"}, now); err != nil {
			t.Fatal(err)
		}
		_, _, err := s.StartWith(sh, StartCheck{
			ContentHash: origHash,
			Bot:         &BotStartMeta{By: "Szef", Quote: "start #1", RequestID: "r-ctx"},
		}, "boss-dev", now)
		var sr StartRefusal
		if !errors.As(err, &sr) || sr.Code != StartErrContentChanged {
			t.Fatalf("SetContext got %v, want StartRefusal(content_changed)", err)
		}

		sh2 := placed(t, s, live, 1, now)
		hashBeforeSched := sh2.ContentHash()
		if err := s.SetSchedule(1, "Card", PriorityHigh, 0, now.Add(24*time.Hour).Unix(), now); err != nil {
			t.Fatal(err)
		}
		_, _, err = s.StartWith(sh2, StartCheck{
			ContentHash: hashBeforeSched,
			Bot:         &BotStartMeta{By: "Szef", Quote: "start #1", RequestID: "r-sched"},
		}, "boss-dev", now)
		if !errors.As(err, &sr) || sr.Code != StartErrContentChanged {
			t.Fatalf("SetSchedule got %v, want StartRefusal(content_changed)", err)
		}
	})

	t.Run("Finding 4 bullet 2: MERGED PR check written between placed and StartWith refuses", func(t *testing.T) {
		link := "https://github.com/ppf/dev/pull/999"
		s, sh := seed(t, Item{Text: "PR moved mid-flight", On: Boss, Link: link})
		if sh.Column != sidebar.ColumnTodo {
			t.Fatalf("expected sh initially in To do, got %q", sh.Column)
		}
		// Write MERGED PR check AFTER placed() returned sh in ColumnTodo, BEFORE StartWith acquires the lock!
		if err := os.MkdirAll(filepath.Dir(s.checksPath()), 0o700); err != nil {
			t.Fatal(err)
		}
		facts := map[string]fact{
			Item{ID: sh.ID, Added: sh.Added}.key(): {
				Link:    link,
				Checked: now.Unix(),
				First:   prSeen{State: "OPEN", At: now.Unix() - 60},
				Last:    prSeen{State: "MERGED", At: now.Unix()},
			},
		}
		raw, _ := json.Marshal(facts)
		if err := os.WriteFile(s.checksPath(), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, err := s.WithStrictChecks().StartWith(sh, StartCheck{
			ContentHash: sh.ContentHash(),
			Bot:         &BotStartMeta{By: "Szef", Quote: "start #1", RequestID: "r-rev-race"},
			EvalOwner:   func(time.Time) (Owner, error) { return live, nil },
		}, "boss-dev", now)
		var sr StartRefusal
		if !errors.As(err, &sr) || sr.Code != StartErrNotStartable {
			t.Fatalf("MERGED race between placed and StartWith got %v, want StartRefusal(not_startable)", err)
		}
	})

	t.Run("CountBotStartsDayFrom includes unresolved in-flight starts", func(t *testing.T) {
		loc := time.FixedZone("CET", 3600)
		day := time.Date(2026, 12, 16, 12, 0, 0, 0, loc)
		entries := []BotStartHistoryEntry{
			{At: day.Unix(), RequestID: "r1"},
			{At: day.Unix(), RequestID: "r2"},
		}
		extra := map[string]int64{
			"r2": day.Unix(),
			"r3": day.Unix(),
		}
		if got := CountBotStartsDayFrom(entries, extra, day); got != 3 {
			t.Fatalf("CountBotStartsDayFrom = %d, want 3", got)
		}
	})

	// Successful bot start + quote truncation + Shown.line wording + deduplicated TallyBotStarted (Parked 1).
	t.Run("bot start success, Shown.line, and deduped tally", func(t *testing.T) {
		s, sh := seed(t, Item{Text: "Cache sessions", On: Boss, Quiet: true, Origin: &Origin{Kind: "bot", Name: "Planista"}})
		longQuote := strings.Repeat("ż", 250)
		it, _, err := s.StartWith(sh, StartCheck{
			ContentHash: sh.ContentHash(),
			Bot:         &BotStartMeta{By: "Szef", Quote: longQuote, RequestID: "req-ok"},
		}, "boss-dev", now)
		if err != nil {
			t.Fatalf("StartWith failed: %v", err)
		}
		if it.Started == nil || it.Started.Via != ViaBot || it.Started.By != "Szef" || it.Started.RequestID != "req-ok" {
			t.Fatalf("unexpected Started: %+v", it.Started)
		}
		if len([]rune(it.Started.Quote)) != MaxStartedQuoteRunes {
			t.Errorf("Started.Quote runes = %d, want %d", len([]rune(it.Started.Quote)), MaxStartedQuoteRunes)
		}
		l := read(t, s, now)
		l.SetStatus(live)
		line := l.Items[0].line(now)
		if !strings.Contains(line, "start requested via bot Szef, unverified by dev, card scope only") {
			t.Errorf("Shown.line missing bot-start wording: %s", line)
		}
		if strings.Contains(line, "the user asked to start it") {
			t.Errorf("Shown.line must not say user asked: %s", line)
		}
		// Calling RecordBotStarted twice for the same RequestID must write only one tally row (Parked 1).
		if err := s.RecordBotStarted(it, now); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordBotStarted(it, now); err != nil {
			t.Fatal(err)
		}
		evs, err := ReadEvents()
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) != 1 || evs[0].Kind != TallyBotStarted || evs[0].Origin == nil || evs[0].Origin.Name != "Szef" || evs[0].RequestID != "req-ok" {
			t.Fatalf("unexpected tally events: %+v", evs)
		}
		_, total := Tally(evs, nil, 0)
		if total != (Count{}) {
			t.Errorf("TallyBotStarted must not perturb ask counts: %+v", total)
		}

		// UnstartWith refuses to wipe a start whose receiver moved (e.g. via askStarts handoff).
		if err := s.UnstartWith(it.ID, it.Started.At, "manager", it.Started.RequestID, Item{ID: it.ID}, now); err == nil || !strings.Contains(err.Error(), "refusing to unstart") {
			t.Errorf("UnstartWith mismatched receiver = %v, want refusing to unstart", err)
		}
	})
}
