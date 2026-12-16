package todo

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/sidebar"
)

func TestBotStartHistoryAndDailyCount(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	if got := BotStartLabel("Szef"); got != "start przez Szefa, niepotwierdzony przez dev" {
		t.Fatalf("BotStartLabel(Szef) = %q", got)
	}
	if got := BotStartLabel("Inny"); got != "start przez Inny, niepotwierdzony przez dev" {
		t.Fatalf("BotStartLabel(Inny) = %q", got)
	}
	if got := AddedByLabel(&Origin{Kind: "bot", Name: "Planista"}); got != "bot:Planista" {
		t.Fatalf("AddedByLabel(bot) = %q", got)
	}
	if got := AddedByLabel(nil); got != "user/boss" {
		t.Fatalf("AddedByLabel(nil) = %q", got)
	}

	loc := time.FixedZone("CET", 3600)
	day1 := time.Date(2026, 12, 16, 10, 0, 0, 0, loc)
	day1Late := time.Date(2026, 12, 16, 23, 59, 0, 0, loc)
	day2 := time.Date(2026, 12, 17, 0, 0, 1, 0, loc)

	for i := 1; i <= 5; i++ {
		e := BotStartHistoryEntry{
			At:            day1.Add(time.Duration(i) * time.Minute).Unix(),
			RequestID:     "req-" + string(rune('0'+i)),
			Project:       "dev",
			Boss:          "boss-dev",
			ID:            i,
			Title:         "Task",
			ContentHash:   strings.Repeat("a", 64),
			AddedBy:       "bot:Planista",
			StartedBy:     &Origin{Kind: "bot", Name: "Szef"},
			Via:           ViaBot,
			VerifiedByDev: false,
			Label:         BotStartLabel("Szef"),
			Quote:         "Zacznij kartę",
			Receiver:      "boss-dev",
			Delivery:      BotStartDeliveryQueued,
		}
		if err := AppendBotStart(e); err != nil {
			t.Fatalf("AppendBotStart #%d: %v", i, err)
		}
	}
	// Duplicate RequestID must not double-append or double-count.
	if err := AppendBotStart(BotStartHistoryEntry{
		At:        day1.Unix(),
		RequestID: "req-1",
		Project:   "dev",
		Label:     BotStartLabel("Szef"),
	}); err != nil {
		t.Fatalf("AppendBotStart duplicate: %v", err)
	}

	entries, err := ReadBotStarts()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 5 {
		t.Fatalf("entries = %d, want 5", len(entries))
	}
	if entries[0].Label != "start przez Szefa, niepotwierdzony przez dev" || entries[0].VerifiedByDev {
		t.Errorf("unexpected entry[0]: %+v", entries[0])
	}

	if n, err := CountBotStartsDay(day1Late); err != nil || n != 5 {
		t.Fatalf("CountBotStartsDay(day1Late) = %d, %v, want 5", n, err)
	}
	if n, err := CountBotStartsDay(day2); err != nil || n != 0 {
		t.Fatalf("CountBotStartsDay(day2) = %d, %v, want 0", n, err)
	}
}

func TestBotStartStoreIdempotencyAndRetention(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	st, err := OpenBotStarts("/tmp/test-sock")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	fp1 := BotStartFingerprint("Szef", "dev", 1, strings.Repeat("a", 64), "start #1")
	fp2 := BotStartFingerprint("Szef", "dev", 1, strings.Repeat("a", 64), "start #2")
	if fp1 == fp2 {
		t.Fatal("different quote produced same fingerprint")
	}

	if err := st.WithLock(func(s *BotStartState) error {
		old := BotStartRecord{
			RequestID: "old-done",
			StartedAt: now.Add(-31 * 24 * time.Hour).Unix(),
			Delivery:  BotStartDeliveryQueued,
			Committed: true,
		}
		if err := s.Put(old, now.Add(-31*24*time.Hour)); err != nil {
			return err
		}
		oldUnresolved := BotStartRecord{
			RequestID: "old-failed",
			StartedAt: now.Add(-31 * 24 * time.Hour).Unix(),
			Delivery:  BotStartDeliveryFailed,
			Committed: true,
		}
		if err := s.Put(oldUnresolved, now); err != nil {
			return err
		}
		fresh := BotStartRecord{
			RequestID:   "fresh-1",
			Fingerprint: fp1,
			StartedAt:   now.Unix(),
			Delivery:    BotStartDeliveryQueued,
			Committed:   true,
		}
		return s.Put(fresh, now)
	}); err != nil {
		t.Fatal(err)
	}

	if err := st.WithLock(func(s *BotStartState) error {
		if _, ok := s.Get("old-done"); ok {
			t.Error("old completed record was not pruned")
		}
		if _, ok := s.Get("old-failed"); !ok {
			t.Error("unresolved failed record must never be pruned")
		}
		if rec, ok := s.Get("fresh-1"); !ok || rec.Fingerprint != fp1 {
			t.Errorf("fresh record = %+v, %v", rec, ok)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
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

	t.Run("Review column card refused as not_startable", func(t *testing.T) {
		s, sh := seed(t, Item{Text: "PR in review", On: Boss, Link: "https://github.com/ppf/dev/pull/999"})
		sh.Column = sidebar.ColumnReview
		_, _, err := s.StartWith(sh, StartCheck{
			ContentHash: sh.ContentHash(),
			Bot:         &BotStartMeta{By: "Szef", Quote: "start #1", RequestID: "r-rev"},
		}, "boss-dev", now)
		var sr StartRefusal
		if !errors.As(err, &sr) || sr.Code != StartErrNotStartable {
			t.Fatalf("Review column got %v, want StartRefusal(not_startable)", err)
		}
	})

	t.Run("HostLocation ignores TZ override", func(t *testing.T) {
		t.Setenv("TZ", "UTC")
		loc := HostLocation()
		if loc == nil {
			t.Fatal("HostLocation returned nil")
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
			"r2": day.Unix(), // deduped with entries
			"r3": day.Unix(), // unresolved pending_commit counts
		}
		if got := CountBotStartsDayFrom(entries, extra, day); got != 3 {
			t.Fatalf("CountBotStartsDayFrom = %d, want 3", got)
		}
	})

	// Successful bot start + quote truncation + Shown.line wording + TallyBotStarted.
	t.Run("bot start success, Shown.line, and tally", func(t *testing.T) {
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
		// Shown.line must carry bot-start scope warning, not "the user asked to start it".
		l := read(t, s, now)
		l.SetStatus(live)
		line := l.Items[0].line(now)
		if !strings.Contains(line, "start requested via bot Szef, unverified by dev, card scope only") {
			t.Errorf("Shown.line missing bot-start wording: %s", line)
		}
		if strings.Contains(line, "the user asked to start it") {
			t.Errorf("Shown.line must not say user asked: %s", line)
		}
		// RecordBotStarted writes TallyBotStarted (even for Quiet) without affecting Tally() ask counts.
		if err := s.RecordBotStarted(it, now); err != nil {
			t.Fatal(err)
		}
		evs, err := ReadEvents()
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) != 1 || evs[0].Kind != TallyBotStarted || evs[0].Origin == nil || evs[0].Origin.Name != "Szef" {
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
