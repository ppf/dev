package todo

import (
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/sidebar"
)

func TestChatRatingsExcludedFromStreakBothDirections(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	opts := []DecisionOption{
		{Label: "Retry CI", Recommended: true},
		{Label: "Stop"},
	}

	// (a) 5 unverified chat "agree" ratings -> streak 0/5, SkippedUnrated == 5, VerifyEvidenceRefs refuses.
	var chatRecords []DecisionRecord
	var chatRefs []DecisionRef
	for i := uint64(1); i <= 5; i++ {
		chatRecords = append(chatRecords, DecisionRecord{
			Project:  "dev",
			Seq:      i,
			At:       base.Add(time.Duration(i) * time.Minute),
			Kind:     "decision",
			Question: "Retry?",
			Options:  opts,
			Pick:     "Retry CI",
			Type:     "local_check",
			Rating: &DecisionRating{
				Seq:         100 + i,
				At:          base.Add(time.Duration(i)*time.Minute + 30*time.Second),
				Verdict:     "agree",
				Actor:       "bot:Audytor Decyzji",
				Via:         ViaOpenBotChat,
				Unverified:  true,
				SourceLabel: ChatUnverifiedLabelPL,
				BatchID:     "rb1",
			},
		})
		chatRefs = append(chatRefs, DecisionRef{Project: "dev", Seq: i})
	}
	rep := EvaluateStreak(chatRecords, StreakOptions{Project: "dev", Type: "local_check"})
	if rep.Total != 0 || rep.AgreeRatings != 0 || rep.Met || rep.SkippedUnrated != 5 {
		t.Fatalf("5 chat agrees: got total=%d agree=%d met=%v skipped=%d, want 0/0/false/5",
			rep.Total, rep.AgreeRatings, rep.Met, rep.SkippedUnrated)
	}
	if _, err := VerifyEvidenceRefs(chatRecords, chatRefs, StreakOptions{Project: "dev", Type: "local_check"}); err == nil {
		t.Fatal("VerifyEvidenceRefs accepted unverified chat agree ratings")
	}

	// (b) 4 personal agrees + 1 unverified chat disagree -> streak stays 4/5 (NOT reset), then 5th personal agree meets 5/5.
	var mixed []DecisionRecord
	for i := uint64(1); i <= 4; i++ {
		mixed = append(mixed, DecisionRecord{
			Project:  "dev",
			Seq:      i,
			At:       base.Add(time.Duration(i) * time.Minute),
			Kind:     "decision",
			Question: "Retry?",
			Options:  opts,
			Pick:     "Retry CI",
			Type:     "local_check",
			Rating: &DecisionRating{
				Seq:     200 + i,
				At:      base.Add(time.Duration(i)*time.Minute + 10*time.Second),
				Verdict: "agree",
				Actor:   "user",
				Via:     "cli",
			},
		})
	}
	mixed = append(mixed, DecisionRecord{
		Project:  "dev",
		Seq:      5,
		At:       base.Add(5 * time.Minute),
		Kind:     "decision",
		Question: "Retry?",
		Options:  opts,
		Pick:     "Retry CI",
		Type:     "local_check",
		Rating: &DecisionRating{
			Seq:         205,
			At:          base.Add(5*time.Minute + 10*time.Second),
			Verdict:     "disagree",
			WhyNot:      "chat disagreement",
			Actor:       "bot:Audytor Decyzji",
			Via:         ViaOpenBotChat,
			Unverified:  true,
			SourceLabel: ChatUnverifiedLabelPL,
			BatchID:     "rb2",
		},
	})
	rep = EvaluateStreak(mixed, StreakOptions{Project: "dev", Type: "local_check"})
	if rep.Total != 4 || rep.AgreeRatings != 4 || rep.LastReset != nil || rep.SkippedUnrated != 1 {
		t.Fatalf("4 personal + 1 chat disagree: got total=%d reset=%+v skipped=%d, want 4/nil/1",
			rep.Total, rep.LastReset, rep.SkippedUnrated)
	}
	mixed = append(mixed, DecisionRecord{
		Project:  "dev",
		Seq:      6,
		At:       base.Add(6 * time.Minute),
		Kind:     "decision",
		Question: "Retry?",
		Options:  opts,
		Pick:     "Retry CI",
		Type:     "local_check",
		Rating: &DecisionRating{
			Seq:     206,
			At:      base.Add(6*time.Minute + 10*time.Second),
			Verdict: "agree",
			Actor:   "user",
			Via:     "cli",
		},
	})
	rep = EvaluateStreak(mixed, StreakOptions{Project: "dev", Type: "local_check"})
	if !rep.Met || rep.Total != 5 || rep.AgreeRatings != 5 {
		t.Fatalf("after 5th personal agree: got total=%d met=%v, want 5/true", rep.Total, rep.Met)
	}
}

func TestChatDisagreeDoesNotPauseRule(t *testing.T) {
	s, enable := botProjectFixture(t, "dev")
	enable(false)
	rs, rulesDir := setupRulesStore(t)
	sha := writeAndApproveRule(t, rs, rulesDir, "dev", "1.md", sampleDraftRuleText("draft"), true)

	own := s.WithJournalActor("boss:boss-dev", "cli").WithRulesStore(rs)
	mgr := s.WithJournalActor(sidebar.Manager, "cli").WithRulesStore(rs)
	now := time.Now().Add(time.Minute)
	opts := []string{"Save draft | to drafts (Recommended)", "Ask user | manual"}

	id1, err := own.Add(Item{Text: "Draft reply 1?", Options: opts, Type: "draft"}, now)
	if err != nil {
		t.Fatal(err)
	}
	noHandOn := func(Item) bool { return false }
	if _, err := mgr.SettleWithRule(id1, "Draft reply 1?", "Save draft", testReason("matches rule"), 1, noHandOn, now.Add(time.Second)); err != nil {
		t.Fatalf("SettleWithRule #1: %v", err)
	}

	recs, err := s.ReadDecisions(DecisionReadOptions{}, now.Add(2*time.Second))
	if err != nil || len(recs) != 1 || recs[0].Rule == nil || recs[0].Rule.ID != 1 {
		t.Fatalf("ReadDecisions: recs=%+v err=%v", recs, err)
	}
	dseq := recs[0].Seq

	// Apply an unverified chat disagree on the rule-settled decision.
	res, err := s.RateFromChatBatch(ChatRatingInput{
		DecisionSeq:  dseq,
		Verdict:      "disagree",
		WhyNot:       "chat thinks it should have asked",
		BatchID:      "rb1",
		BatchHash:    "sha256:abc",
		Mode:         "individual",
		Bot:          "Audytor Decyzji",
		UserQuote:    "czerwone dev:1",
		ConfirmQuote: "tak",
	}, now.Add(3*time.Second))
	if err != nil || res.Status != ChatRatingApplied {
		t.Fatalf("RateFromChatBatch: res=%+v err=%v", res, err)
	}

	// Rule #1 must still be active in approvals AND hasRuleFeedbackPause must remain false!
	matched, err := rs.Find(1)
	if err != nil || len(matched) != 1 || !matched[0].Usable() {
		t.Fatalf("rule #1 should stay usable after chat disagree, got %+v err=%v", matched, err)
	}
	paused, why, err := s.hasRuleFeedbackPause(1, sha, now.Add(-time.Hour))
	if err != nil || paused {
		t.Fatalf("hasRuleFeedbackPause = (%v, %q, %v), want false", paused, why, err)
	}

	// Settling a second draft under rule #1 must still succeed!
	id2, err := own.Add(Item{Text: "Draft reply 2?", Options: opts, Type: "draft"}, now.Add(4*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SettleWithRule(id2, "Draft reply 2?", "Save draft", testReason("still active"), 1, noHandOn, now.Add(5*time.Second)); err != nil {
		t.Fatalf("SettleWithRule #2 after chat disagree failed: %v", err)
	}

	// Contrast: a personal user disagree DOES pause the rule immediately AND triggers hasRuleFeedbackPause.
	if _, err := own.Rate(dseq, "disagree", "personal disagree", "", "cli", nil, now.Add(6*time.Second)); err != nil {
		t.Fatalf("personal Rate: %v", err)
	}
	matched, err = rs.Find(1)
	if err != nil || len(matched) != 1 || matched[0].Usable() {
		t.Fatalf("rule #1 should be paused after personal disagree, got %+v err=%v", matched, err)
	}
	paused, _, err = s.hasRuleFeedbackPause(1, sha, now.Add(-time.Hour))
	if err != nil || !paused {
		t.Fatalf("hasRuleFeedbackPause after personal disagree = (%v, %v), want true", paused, err)
	}
}

func TestChatBatchRateUndoAndPersonalWins(t *testing.T) {
	s, enable := botProjectFixture(t, "dev")
	enable(true)
	own := s.WithJournalActor("boss:boss-dev", "cli")
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	opts := []string{"--format (Recommended)", "--fmt"}

	if _, err := own.Decide(Item{Text: "Flag name?", Options: opts, Type: "local_check"}, testReason("CLI convention"), now); err != nil {
		t.Fatal(err)
	}
	if _, err := own.Decide(Item{Text: "Timeout?", Options: []string{"30s (Recommended)", "60s"}, Type: "local_check"}, testReason("safe"), now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	events, err := s.ReadJournalReadOnly(now.Add(2 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	recs := BuildDecisionRecords(events, DecisionReadOptions{}, now.Add(2*time.Second))
	if len(recs) != 2 {
		t.Fatalf("want 2 decisions, got %d", len(recs))
	}
	seq1 := recs[1].Seq // older
	seq2 := recs[0].Seq // newer
	hash1, ok := DecisionStateHash(events, "dev", seq1)
	if !ok {
		t.Fatal("missing state hash for seq1")
	}

	// Rate seq1 via chat batch, then retry -> idempotent (no duplicate row).
	res1, err := s.RateFromChatBatch(ChatRatingInput{
		DecisionSeq:       seq1,
		Verdict:           "agree",
		BatchID:           "rb1",
		BatchHash:         "sha256:batch1",
		Mode:              "batch",
		Bot:               "Audytor Decyzji",
		UserQuote:         "zielone",
		ConfirmQuote:      "tak",
		ExpectedStateHash: hash1,
	}, now.Add(3*time.Second))
	if err != nil || res1.Status != ChatRatingApplied || res1.AlreadyPresent {
		t.Fatalf("first apply seq1: %+v, %v", res1, err)
	}
	res1Again, err := s.RateFromChatBatch(ChatRatingInput{
		DecisionSeq:       seq1,
		Verdict:           "agree",
		BatchID:           "rb1",
		BatchHash:         "sha256:batch1",
		Mode:              "batch",
		Bot:               "Audytor Decyzji",
		UserQuote:         "zielone",
		ConfirmQuote:      "tak",
		ExpectedStateHash: hash1,
	}, now.Add(4*time.Second))
	if err != nil || res1Again.Status != ChatRatingApplied || !res1Again.AlreadyPresent || res1Again.RatingSeq != res1.RatingSeq {
		t.Fatalf("retry apply seq1: %+v, %v", res1Again, err)
	}

	// Rate seq2 personally first, then chat batch must skip with skipped_personal_rating.
	if _, err := s.Rate(seq2, "agree", "", "", "cli", nil, now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	res2, err := s.RateFromChatBatch(ChatRatingInput{
		DecisionSeq: seq2,
		Verdict:     "disagree",
		WhyNot:      "bad",
		BatchID:     "rb1",
		BatchHash:   "sha256:batch1",
		Mode:        "individual",
		Bot:         "Audytor Decyzji",
	}, now.Add(6*time.Second))
	if err != nil || res2.Status != ChatRatingSkippedPersonal {
		t.Fatalf("chat batch on personally rated seq2: %+v, %v", res2, err)
	}

	// Undo rb1: refused in agent session!
	t.Setenv(agent.MarkerEnv, agent.Claude)
	if _, err := s.UndoChatBatch("rb1", "sha256:batch1", []uint64{seq1, seq2}, "test", now.Add(7*time.Second)); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("UndoChatBatch in agent session: got %v, want refusal", err)
	}
	t.Setenv(agent.MarkerEnv, "")
	t.Setenv("CLAUDECODE", "")
	t.Setenv(agent.BotMarkerEnv, "")
	t.Setenv(agent.OpenBotMarkerEnv, "")

	// Undo rb1 as user: clears seq1 back to unrated while keeping history.
	undone, err := s.UndoChatBatch("rb1", "sha256:batch1", []uint64{seq1, seq2}, "re-check manually", now.Add(8*time.Second))
	if err != nil || len(undone) != 1 || undone[0].Status != ChatUndoUndone || undone[0].DecisionSeq != seq1 {
		t.Fatalf("UndoChatBatch: %+v, %v", undone, err)
	}
	// Repeat undo -> idempotent already_undone.
	undone2, err := s.UndoChatBatch("rb1", "sha256:batch1", []uint64{seq1, seq2}, "again", now.Add(9*time.Second))
	if err != nil || len(undone2) != 1 || undone2[0].Status != ChatUndoAlreadyUndone {
		t.Fatalf("repeat UndoChatBatch: %+v, %v", undone2, err)
	}

	// Verify raw append-only journal rows preserve BOTH the original bot: rating and the user "cleared" undo row.
	rawAfterUndo, err := s.ReadJournalReadOnly(now.Add(10 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var sawBotRow, sawClearRow bool
	for _, ev := range rawAfterUndo {
		if ev.Type != "rating" {
			continue
		}
		if ev.Actor == "bot:Audytor Decyzji" && ev.Via == ViaOpenBotChat && strings.Contains(string(ev.Data), `"batch_id":"rb1"`) {
			sawBotRow = true
		}
		if ev.Actor == "user" && strings.Contains(string(ev.Data), `"verdict":"cleared"`) &&
			strings.Contains(string(ev.Data), `"undoes_batch_id":"rb1"`) &&
			strings.Contains(string(ev.Data), `"undo_reason":"re-check manually"`) {
			sawClearRow = true
		}
	}
	if !sawBotRow || !sawClearRow {
		t.Fatalf("expected append-only journal history with bot rating (%v) and user cleared row (%v)", sawBotRow, sawClearRow)
	}

	// Finding 5: sanitizeBotEvents strips rating/undo prose from bot-facing events without touching disk.
	sanitized, err := sanitizeBotEvents(rawAfterUndo)
	if err != nil {
		t.Fatalf("sanitizeBotEvents: %v", err)
	}
	for _, ev := range sanitized {
		if ev.Type != "rating" {
			continue
		}
		if strings.Contains(string(ev.Data), "re-check manually") || strings.Contains(string(ev.Data), "zielone") {
			t.Fatalf("sanitizeBotEvents leaked rating/undo prose: %s", string(ev.Data))
		}
	}

	// Verify seq1 is back to unrated in projection, and seq2 still has personal rating.
	after, err := s.ReadDecisions(DecisionReadOptions{}, now.Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range after {
		if r.Seq == seq1 && r.Rating != nil {
			t.Errorf("seq1 still rated after undo: %+v", r.Rating)
		}
		if r.Seq == seq2 && !r.Rating.IsPersonal() {
			t.Errorf("seq2 lost personal rating: %+v", r.Rating)
		}
	}

	// Overrule beats unverified chat rating even with an earlier timestamp (clock skew).
	skewEvents := []openbot.Event{
		{Seq: 1, At: now, Type: "settle", Project: "dev", Actor: "boss:boss-dev", Data: []byte(`{"pick":"A","snapshot":{"question":"Q?","options":[{"label":"A","recommended":true},{"label":"B"}]}}`)},
		{Seq: 2, At: now.Add(5 * time.Minute), Type: "rating", Project: "dev", Actor: "bot:Audytor Decyzji", Via: ViaOpenBotChat, Data: []byte(`{"decision_seq":1,"verdict":"agree","unverified":true,"batch_id":"rb9"}`)},
		{Seq: 3, At: now.Add(1 * time.Minute), Type: "overrule", Project: "dev", Actor: "user", Via: "cli", Data: []byte(`{"decision_seq":1,"pick":"B","reason":"want B"}`)},
	}
	skewRecs := BuildDecisionRecords(skewEvents, DecisionReadOptions{}, now.Add(10*time.Minute))
	if len(skewRecs) != 1 || !skewRecs[0].Rating.IsPersonal() || skewRecs[0].Rating.Verdict != "disagree" {
		t.Fatalf("overrule did not beat skewed chat rating: %+v", skewRecs)
	}
}
