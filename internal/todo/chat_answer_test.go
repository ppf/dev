package todo

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestStoreAnswerChat(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	s, err := open("boss-vitay")
	if err != nil {
		t.Fatal(err)
	}
	s.boss = "boss-vitay"
	t0 := time.Unix(1_700_000_000, 0)

	id, err := s.Add(Item{Text: "Wysłać ten tekst?", Options: []string{"Ten tekst (Recommended)", "Popraw"}, Type: "people"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	orig, ok, err := s.OpenItem(id, t0)
	if err != nil || !ok {
		t.Fatalf("OpenItem: %v, %v", ok, err)
	}

	// Card newer than or equal to message timestamp is refused.
	if _, err := s.AnswerChat(id, ChatAnswer{
		Question: orig.Text, Answer: "Ten tekst", Quote: "ten tekst", Channel: "typed",
		Before: t0.Unix(), ExpectAdded: orig.Added, ExpectOpts: orig.Options,
	}, t0.Add(5*time.Second)); err == nil || !strings.Contains(err.Error(), "opened or edited at or after") {
		t.Fatalf("same-second card err = %v", err)
	}

	// Card edited via ReplaceAsk (same question text keeps Asked=t0, bumps Added to t0+10!) is refused for a message at t0+5.
	editAt := t0.Add(10 * time.Second)
	if _, err := s.ReplaceAsk(id, Item{Text: orig.Text, Options: []string{"Ten tekst (Recommended)", "Popraw", "Później"}}, editAt); err != nil {
		t.Fatal(err)
	}
	edited, _, err := s.OpenItem(id, editAt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerChat(id, ChatAnswer{
		Question: edited.Text, Answer: "Ten tekst", Quote: "ten tekst", Channel: "typed",
		Before: t0.Add(5 * time.Second).Unix(), ExpectAdded: edited.Added, ExpectOpts: edited.Options,
	}, editAt.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "opened or edited at or after") {
		t.Fatalf("edited card after message err = %v", err)
	}

	// Concurrent edit (ExpectAdded mismatch) is refused.
	if _, err := s.AnswerChat(id, ChatAnswer{
		Question: edited.Text, Answer: "Ten tekst", Quote: "ten tekst", Channel: "typed",
		Before: editAt.Add(10 * time.Second).Unix(), ExpectAdded: orig.Added, ExpectOpts: edited.Options,
	}, editAt.Add(12*time.Second)); err == nil || !strings.Contains(err.Error(), "changed since it was read") {
		t.Fatalf("concurrent edit err = %v", err)
	}

	// Question text mismatch is refused (even if earlier text was in Was).
	renameAt := editAt.Add(5 * time.Second)
	if _, err := s.ReplaceAsk(id, Item{Text: "Wysłać wersję v2?", Options: edited.Options}, renameAt); err != nil {
		t.Fatal(err)
	}
	renamed, _, err := s.OpenItem(id, renameAt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerChat(id, ChatAnswer{
		Question: orig.Text, Answer: "Ten tekst", Quote: "ten tekst", Channel: "typed",
		Before: renameAt.Add(10 * time.Second).Unix(), ExpectAdded: renamed.Added, ExpectOpts: renamed.Options,
	}, renameAt.Add(12*time.Second)); err == nil || !strings.Contains(err.Error(), "changed since it was opened") {
		t.Fatalf("renamed card err = %v", err)
	}

	// Blocker 5: Ready callback refusal under lock aborts without ticking the item.
	if _, err := s.AnswerChat(id, ChatAnswer{
		Question: renamed.Text, Answer: "Ten tekst", Quote: "ten tekst", Channel: "page",
		Before: renameAt.Add(15 * time.Second).Unix(), ExpectAdded: renamed.Added, ExpectOpts: renamed.Options,
		Ready: func() error { return errors.New("newer withdrawal arrived") },
	}, renameAt.Add(16*time.Second)); err == nil || !strings.Contains(err.Error(), "newer withdrawal arrived") {
		t.Fatalf("Ready refusal err = %v", err)
	}
	if stillOpen, ok, err := s.OpenItem(id, renameAt.Add(17*time.Second)); err != nil || !ok || stillOpen.Done != 0 {
		t.Fatalf("item should remain open after Ready refusal: ok=%v err=%v", ok, err)
	}
	// Review-4 Finding 1: a post-write AfterCommit refusal reverts the card AND MUST leave ZERO TallyAnswered events.
	if _, err := s.AnswerChat(id, ChatAnswer{
		Question: renamed.Text, Answer: "Ten tekst", Quote: "ten tekst, wyślij", Channel: "page",
		Before:      renameAt.Add(15 * time.Second).Unix(),
		ExpectAdded: renamed.Added, ExpectOpts: renamed.Options,
		AfterCommit: func() error { return errors.New("late withdrawal arrived") },
	}, renameAt.Add(18*time.Second)); err == nil || !strings.Contains(err.Error(), "late withdrawal arrived") {
		t.Fatalf("AfterCommit refusal err = %v", err)
	}
	if stillOpen, ok, err := s.OpenItem(id, renameAt.Add(19*time.Second)); err != nil || !ok || stillOpen.Done != 0 {
		t.Fatalf("item should remain open after AfterCommit revert: ok=%v err=%v", ok, err)
	}
	if evs, err := ReadEvents(); err != nil || len(evs) != 0 {
		t.Fatalf("tally events after AfterCommit revert = (%+v, %v), want 0 events", evs, err)
	}

	// Valid chat answer ticks the card and records Via=manager, ViaChannel=page, ChatDelivery, and tally Channel=page.
	ansAt := renameAt.Add(20 * time.Second)
	it, err := s.AnswerChat(id, ChatAnswer{
		Question: renamed.Text, Answer: "Ten tekst", Quote: "ten tekst, wyślij", Channel: "page",
		MsgUUID: "u-page-1", PageMsgID: "p-1",
		Before: renameAt.Add(15 * time.Second).Unix(), ExpectAdded: renamed.Added, ExpectOpts: renamed.Options,
		AfterCommit: func() error { return nil },
	}, ansAt)
	if err != nil {
		t.Fatalf("valid AnswerChat: %v", err)
	}
	if it.Answer != "Ten tekst" || it.Via != ViaManager || it.ViaChannel != "page" || it.Done == 0 || it.ChatDelivery == nil || it.ChatDelivery.Delivered || it.ChatDelivery.MsgUUID != "u-page-1" {
		t.Fatalf("answered item = %+v", it)
	}
	if err := s.MarkChatDelivered(id, renamed.Text, "u-page-1", ansAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if afterDel, ok, err := s.AnsweredItem(id, renamed.Text, ansAt.Add(2*time.Second)); err != nil || !ok || afterDel.ChatDelivery == nil || !afterDel.ChatDelivery.Delivered {
		t.Fatalf("after MarkChatDelivered = (%+v, %v, %v)", afterDel, ok, err)
	}
	l, err := s.Read(ansAt)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Items) != 1 || l.Items[0].ViaChannel != "page" {
		t.Fatalf("Shown items = %+v, want ViaChannel=page", l.Items)
	}
	events, err := ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Kind != TallyAnswered || events[0].Channel != "page" {
		t.Fatalf("tally events = %+v, want answered with channel=page", events)
	}

	// Answering again with the same answer returns Answered{Same: true} naming the channel.
	if _, err := s.AnswerChat(id, ChatAnswer{
		Question: renamed.Text, Answer: "Ten tekst", Quote: "ten tekst", Channel: "typed",
		Before: ansAt.Add(5 * time.Second).Unix(),
	}, ansAt.Add(6*time.Second)); err == nil {
		t.Fatal("expected already answered error")
	} else {
		var already Answered
		if !errors.As(err, &already) || !already.Same || !strings.Contains(err.Error(), "via manager (page)") {
			t.Fatalf("already err = %v, want Answered{Same:true} with via manager (page)", err)
		}
	}

	// Reopening clears ViaChannel.
	reopened, err := s.Reopen(id, renamed.Text, ansAt.Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if reopened.ViaChannel != "" || reopened.Via != "" {
		t.Fatalf("reopened item kept Via=%q ViaChannel=%q", reopened.Via, reopened.ViaChannel)
	}
}

func TestStoreAnswerChatExclusions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	s, err := open("boss-dev")
	if err != nil {
		t.Fatal(err)
	}
	s.boss = "boss-dev"
	t0 := time.Unix(1_700_000_000, 0)
	later := t0.Add(30 * time.Second)

	for _, tc := range []struct {
		name   string
		item   Item
		handOn func(Item) bool
		want   string
	}{
		{
			name: "Blocker 3: untyped card refused",
			item: Item{Text: "Buy a license?", Options: []string{"Buy", "Skip"}},
			want: "no decision --type",
		},
		{
			name: "Review-2: author-set other type refused",
			item: Item{Text: "Unclear decision?", Options: []string{"Yes", "No"}, Type: "other"},
			want: "(other) cannot be closed from chat",
		},
		{
			name: "hand-on spec card refused",
			item: Item{
				Text:    "Hand on to boss-dev: fix?",
				Options: []string{"Hand it on", "Drop it"},
				Type:    "work_order",
				HandOn:  &HandOnSpec{TargetBoss: "boss-dev", Brief: "fix", BriefSHA256: "abc", Revision: 1},
			},
			want: ErrHandOnRelay.Error(),
		},
		{
			name:   "hand-on callback card refused",
			item:   Item{Text: "Hand on to boss-dev: fix?", Options: []string{"Hand it on", "Drop it"}, Type: "work_order"},
			handOn: func(Item) bool { return true },
			want:   ErrHandOnRelay.Error(),
		},
		{
			name: "clear offer refused",
			item: Item{Text: "Clear the manager's context?", Options: []string{"Clear it", "Not now"}, Type: "local_check", ClearOffer: true},
			want: "offers to clear the manager",
		},
		{
			name: "permission text refused",
			item: Item{Text: "Permission: dev, run rm?", Options: []string{"Allow", "Deny"}, Type: "local_check"},
			want: "permission prompt",
		},
		{
			name: "money type refused",
			item: Item{Text: "Upgrade plan?", Options: []string{"Yes", "No"}, Type: "money"},
			want: "(money) cannot be closed from chat",
		},
		{
			name: "access_secrets type refused",
			item: Item{Text: "Rotate API key?", Options: []string{"Yes", "No"}, Type: "access_secrets"},
			want: "(access_secrets) cannot be closed from chat",
		},
		{
			name: "irreversible type refused",
			item: Item{Text: "Delete prod DB?", Options: []string{"Yes", "No"}, Type: "irreversible"},
			want: "(irreversible) cannot be closed from chat",
		},
		{
			name: "permission type refused",
			item: Item{Text: "Allow bash?", Options: []string{"Yes", "No"}, Type: "permission"},
			want: "(permission) cannot be closed from chat",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, err := s.Add(tc.item, t0)
			if err != nil {
				t.Fatal(err)
			}
			orig, _, _ := s.OpenItem(id, t0)
			_, err = s.AnswerChat(id, ChatAnswer{
				Question: orig.Text, Answer: orig.Options[0], Quote: orig.Options[0], Channel: "typed",
				Before: later.Unix(), ExpectAdded: orig.Added, ExpectOpts: orig.Options, HandOn: tc.handOn,
			}, later)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}
