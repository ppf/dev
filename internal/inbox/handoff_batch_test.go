package inbox

import (
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
)

func TestRateNoCardUpgradesSameVerdictChatRating(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(agent.MarkerEnv, "")
	t.Setenv("CLAUDECODE", "")
	t.Setenv(agent.BotMarkerEnv, "")
	t.Setenv(agent.OpenBotMarkerEnv, "")

	s, err := OpenHandoffs("test-sock")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	added, err := s.AddRecord(Handoff{
		Kind:   TypedGo,
		Boss:   "boss-dev",
		At:     now.Unix(),
		Line:   "Przekazanie poprawki testu",
		Brief:  "Przekazanie poprawki testu bez karty",
		Go:     "rób",
		Source: "page",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Apply unverified chat "agree" rating.
	res, err := s.RateNoCardFromChatBatch(HandoffChatRatingInput{
		ID:                added.ID,
		ExpectedBoss:      "boss-dev",
		Verdict:           RatingAgree,
		BatchID:           "rb1",
		BatchHash:         "sha256:test",
		Mode:              "batch",
		Bot:               "Audytor Decyzji",
		UserQuote:         "zielone",
		ConfirmQuote:      "tak",
		ExpectedStateHash: HandoffStateHash(added),
	}, now.Add(time.Minute))
	if err != nil || res.Status != HandoffChatApplied {
		t.Fatalf("RateNoCardFromChatBatch: %+v, %v", res, err)
	}

	// 2. Personal rating with the SAME verdict ("agree") MUST upgrade it (not short-circuit).
	upgraded, err := s.RateNoCard(added.ID, RatingAgree, "", "user", "page", "Chrome on Mac", now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("RateNoCard upgrade: %v", err)
	}
	if !upgraded.Rating.IsPersonal() || upgraded.Rating.Unverified || upgraded.Rating.BatchID != "" {
		t.Fatalf("expected personal rating after upgrade, got %+v", upgraded.Rating)
	}
	if len(upgraded.Ratings) != 2 || !upgraded.Ratings[0].Unverified || !upgraded.Ratings[1].IsPersonal() {
		t.Fatalf("expected 2 append-only Ratings (chat then personal), got %+v", upgraded.Ratings)
	}

	// 3. Undo rb1 MUST keep the personal rating intact.
	undone, err := s.UndoChatBatch("rb1", "sha256:test", "boss-dev", []string{added.ID}, "oops", now.Add(3*time.Minute))
	if err != nil || len(undone) != 1 || undone[0].Status != HandoffUndoKeptPersonal {
		t.Fatalf("UndoChatBatch after personal upgrade: %+v, %v", undone, err)
	}
}

func TestHandoffChatBatchRateUndoAndGuards(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(agent.MarkerEnv, "")
	t.Setenv("CLAUDECODE", "")
	t.Setenv(agent.BotMarkerEnv, "")
	t.Setenv(agent.OpenBotMarkerEnv, "")

	s, err := OpenHandoffs("test-sock-2")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	hDev, err := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", At: now.Unix(), Line: "Dev handoff"})
	if err != nil {
		t.Fatal(err)
	}
	hVitay, err := s.AddRecord(Handoff{Kind: Command, Boss: "boss-vitay", At: now.Unix(), Line: "Vitay handoff"})
	if err != nil {
		t.Fatal(err)
	}

	// Wrong boss refused.
	if _, err := s.RateNoCardFromChatBatch(HandoffChatRatingInput{
		ID:           hVitay.ID,
		ExpectedBoss: "boss-dev",
		Verdict:      RatingAgree,
		BatchID:      "rb1",
		BatchHash:    "sha256:b1",
		Bot:          "Audytor Decyzji",
	}, now.Add(time.Minute)); err == nil {
		t.Fatal("expected refusal for wrong boss")
	}

	// Rate dev handoff, then repeat -> idempotent.
	res, err := s.RateNoCardFromChatBatch(HandoffChatRatingInput{
		ID:                hDev.ID,
		ExpectedBoss:      "boss-dev",
		Verdict:           RatingDisagree,
		WhyNot:            "too broad",
		BatchID:           "rb1",
		BatchHash:         "sha256:b1",
		Mode:              "individual",
		Bot:               "Audytor Decyzji",
		ExpectedStateHash: HandoffStateHash(hDev),
	}, now.Add(time.Minute))
	if err != nil || res.Status != HandoffChatApplied || res.AlreadyPresent {
		t.Fatalf("first apply: %+v, %v", res, err)
	}
	resAgain, err := s.RateNoCardFromChatBatch(HandoffChatRatingInput{
		ID:           hDev.ID,
		ExpectedBoss: "boss-dev",
		Verdict:      RatingDisagree,
		WhyNot:       "too broad",
		BatchID:      "rb1",
		BatchHash:    "sha256:b1",
		Mode:         "individual",
		Bot:          "Audytor Decyzji",
	}, now.Add(2*time.Minute))
	if err != nil || resAgain.Status != HandoffChatApplied || !resAgain.AlreadyPresent {
		t.Fatalf("repeat apply: %+v, %v", resAgain, err)
	}

	// Undo refused in agent session.
	t.Setenv(agent.MarkerEnv, agent.Codex)
	if _, err := s.UndoChatBatch("rb1", "sha256:b1", "boss-dev", []string{hDev.ID}, "r", now.Add(3*time.Minute)); err != ErrRatingUserOnly {
		t.Fatalf("UndoChatBatch in agent: got %v, want ErrRatingUserOnly", err)
	}
	t.Setenv(agent.MarkerEnv, "")

	// Undo as user clears Rating and keeps append-only history.
	undone, err := s.UndoChatBatch("rb1", "sha256:b1", "boss-dev", []string{hDev.ID}, "changed my mind", now.Add(4*time.Minute))
	if err != nil || len(undone) != 1 || undone[0].Status != HandoffUndoUndone {
		t.Fatalf("UndoChatBatch: %+v, %v", undone, err)
	}
	all, _, err := s.RecentNoCardPage(0)
	if err != nil || len(all) != 2 {
		t.Fatalf("RecentNoCardPage: %+v, %v", all, err)
	}
	for _, h := range all {
		if h.ID == hDev.ID {
			if h.Rating != nil {
				t.Fatalf("hDev still has effective Rating after undo: %+v", h.Rating)
			}
			if len(h.Ratings) != 2 || h.Ratings[1].Verdict != RatingCleared || h.Ratings[1].UndoesBatchID != "rb1" {
				t.Fatalf("hDev Ratings history unexpected: %+v", h.Ratings)
			}
		}
	}
}
