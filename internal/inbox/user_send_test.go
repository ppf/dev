package inbox

import (
	"testing"
	"time"
)

func TestUserSendLaneIdempotencyAndProvenance(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-100/default"
	now := time.Unix(1700000000, 0)

	rec, created, err := BeginUserSend(sock, "msg-1", "conv-a", "Please check boss-dev status", "page", now)
	if err != nil || !created || rec.State != UserSendQueued {
		t.Fatalf("BeginUserSend = %+v, %v, %v", rec, created, err)
	}

	// Duplicate client_msg_id with identical text is idempotent; different text conflicts
	again, created2, err := BeginUserSend(sock, "msg-1", "conv-a", "Please check boss-dev status", "page", now.Add(time.Second))
	if err != nil || created2 || again.ClientMsgID != "msg-1" {
		t.Fatalf("duplicate BeginUserSend = %+v, %v, %v", again, created2, err)
	}
	if _, _, err := BeginUserSend(sock, "msg-1", "conv-a", "Different text", "page", now.Add(time.Second)); err != ErrUserSendConflict {
		t.Fatalf("conflicting reuse err = %v, want ErrUserSendConflict", err)
	}

	if err := FinishUserSend(sock, "msg-1", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}

	// TypedGo exclusion: app-originated messages match across normalized markers and conversation scope
	ok, err := IsAppUserSend(sock, "conv-a", "Please   check boss-dev status")
	if err != nil || !ok {
		t.Fatalf("IsAppUserSend = %v, %v; want true", ok, err)
	}
	diffConv, err := IsAppUserSend(sock, "conv-b", "Please check boss-dev status")
	if err != nil || diffConv {
		t.Fatalf("IsAppUserSend(conv-b) = %v, %v; want false", diffConv, err)
	}
	other, err := IsAppUserSend(sock, "conv-a", "Something typed directly in tmux")
	if err != nil || other {
		t.Fatalf("IsAppUserSend(other) = %v, %v; want false", other, err)
	}

	// Image/pasted placeholders normalized identically to typedgo
	if _, _, err := BeginUserSend(sock, "msg-img", "conv-a", "run it [Image #1]", "page", now); err != nil {
		t.Fatal(err)
	}
	if matched, err := IsAppUserSend(sock, "conv-a", "run it"); err != nil || !matched {
		t.Fatalf("normalized image strip match = %v, %v; want true", matched, err)
	}

	// Rolling back a failed unsent draft removes its record cleanly
	if _, _, err := BeginUserSend(sock, "msg-2", "conv-a", "Will be rolled back", "page", now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "msg-2", "", true); err != nil {
		t.Fatal(err)
	}
	removed, err := IsAppUserSend(sock, "conv-a", "Will be rolled back")
	if err != nil || removed {
		t.Fatalf("IsAppUserSend after remove = %v, %v; want false", removed, err)
	}
}

func TestWebPictureProvenanceAndReview645Findings(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-100/pic-prov"
	now := time.Unix(1700000000, 0)
	dev := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true}

	// Finding 2: ordinary prose naming an image file or HTTP URL must NOT set Picture=true.
	for i, prose := range []string{
		"Is report.png ready?",
		"Rename assets/logo.webp to assets/logo-v2.webp",
		"See https://example.com/screen.png for reference",
	} {
		rec, created, err := BeginUserSendWithDevice(sock, "prose-"+string(rune('a'+i)), "conv-prose", prose, "page", dev, now)
		if err != nil || !created {
			t.Fatalf("prose %q: %+v, %v, %v", prose, rec, created, err)
		}
		if rec.Picture {
			t.Fatalf("prose %q unexpectedly marked Picture=true", prose)
		}
		if err := FinishUserSend(sock, rec.ClientMsgID, UserSendDispatched, false); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := sentPicture(sock, "conv-prose"); err != nil || got {
		t.Fatalf("sentPicture(conv-prose) = %v, %v; want false", got, err)
	}

	// Real image paths (including quoted, escaped spaces, ~/, file://, multi-path, apostrophe in prose) DO set Picture=true.
	for i, pathMsg := range []string{
		`'/tmp/invented\ chat.png'`,
		"~/Desktop/chat.JPG",
		"file:///tmp/chat.jpeg",
		"/tmp/a.webp /tmp/b.png",
		"don't touch /tmp/my\\ shot.png",
		"draft reply for /tmp/chat.png",
	} {
		conv := "conv-path-" + string(rune('a'+i))
		rec, _, err := BeginUserSendWithDevice(sock, "path-"+string(rune('a'+i)), conv, pathMsg, "page", dev, now)
		if err != nil {
			t.Fatalf("path %q: %v", pathMsg, err)
		}
		if !rec.Picture {
			t.Fatalf("path %q did not set Picture=true", pathMsg)
		}
	}

	// Uploaded images (with or without text) ALWAYS set Picture=true, and idempotency covers image hashes.
	imgHashes := []string{"aaaa", "bbbb"}
	rec, created, err := BeginUserSendFull(sock, "up-1", "conv-up", "Fix this", "Fix this\n\n/s/web-1.png\n/s/web-2.png", imgHashes, "page", dev, now)
	if err != nil || !created || !rec.Picture || len(rec.ImageHashes) != 2 {
		t.Fatalf("BeginUserSendFull = %+v, %v, %v", rec, created, err)
	}
	// Idempotent retry with identical text + image hashes returns existing record.
	again, created2, err := BeginUserSendFull(sock, "up-1", "conv-up", "Fix this", "Fix this\n\n/s/web-1.png\n/s/web-2.png", imgHashes, "page", dev, now.Add(time.Second))
	if err != nil || created2 || again.ClientMsgID != "up-1" {
		t.Fatalf("idempotent image retry = %+v, %v, %v", again, created2, err)
	}
	// Reusing client_msg_id with different image bytes conflicts.
	if _, _, err := BeginUserSendFull(sock, "up-1", "conv-up", "Fix this", "Fix this\n\n/s/web-1.png", []string{"cccc"}, "page", dev, now.Add(time.Second)); err != ErrUserSendConflict {
		t.Fatalf("different image bytes err = %v, want ErrUserSendConflict", err)
	}
	// Finalizing records durable conversation provenance.
	if err := FinishUserSend(sock, "up-1", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}

	// Rejected web picture send BEFORE paste does NOT falsely taint a clean conversation.
	if _, _, err := BeginUserSendFull(sock, "rej-clean", "conv-clean", "", "/s/web-x-1.png", []string{"dddd"}, "page", dev, now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "rej-clean", "", true); err != nil {
		t.Fatal(err)
	}
	if got, err := sentPicture(sock, "conv-clean"); err != nil || got {
		t.Fatalf("clean conv after rolled-back picture send: sentPicture = %v, %v; want false", got, err)
	}

	// Finding 1: an >7-day-old web picture survives a later rejected web send that prunes user-sends.
	eightDaysAgo := now.Add(-8 * 24 * time.Hour)
	if _, _, err := BeginUserSendFull(sock, "old-pic", "conv-old", "", "/s/web-old-1.png", []string{"eeee"}, "page", dev, eightDaysAgo); err != nil {
		t.Fatal(err)
	}
	// Even without calling FinishUserSend on old-pic, a new send 8 days later that prunes old-pic and then gets rolled back
	// MUST preserve conv-old's web-picture mark!
	if _, _, err := BeginUserSendWithDevice(sock, "later-draft", "conv-old", "status?", "page", dev, now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "later-draft", "", true); err != nil {
		t.Fatal(err)
	}
	if got, err := sentPicture(sock, "conv-old"); err != nil || !got {
		t.Fatalf("sentPicture(conv-old) after 8d prune + rejected send = %v, %v; want true", got, err)
	}
	// ClaimPageUserSend Pass 0 also fails closed on HasImage=true for conv-old.
	if _, _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-old", RawText: "run tests", CleanedText: "run tests",
		BaseUUID: "u-old", MsgAt: now.Add(time.Minute), HasImage: true, Offset: 100, PrevHumanOffset: -1,
	}); err == nil {
		t.Fatal("ClaimPageUserSend accepted HasImage on conv-old after 8d prune")
	}

	// Blocker 1 (review-441): path-form captioned web picture (HasImage=false) also fails closed after 8d prune.
	const capText = "Please fix spacing"
	const capDeliv = capText + "\n\n/s/web-oldcap-1.png"
	if _, _, err := BeginUserSendFull(sock, "old-cap", "conv-old-cap", capText, capDeliv, []string{"ffff"}, "page", dev, eightDaysAgo); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BeginUserSendWithDevice(sock, "prune-trigger", "conv-old-cap", "status?", "page", dev, now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "prune-trigger", "", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-old-cap", RawText: capDeliv, CleanedText: capDeliv,
		BaseUUID: "u-old-cap", MsgAt: now.Add(time.Minute), HasImage: false, Offset: 100, PrevHumanOffset: -1,
	}); err == nil {
		t.Fatal("ClaimPageUserSend allowed pruned path-form captioned web picture to fall through")
	}
	// Fresh text-only repeat of capText (no image, no path) after prune must NOT be blocked by the aged picture entry.
	sockRepeat := "/tmp/tmux-100/pic-repeat"
	if _, _, err := BeginUserSendFull(sockRepeat, "old-cap-r", "conv-r", capText, capDeliv, []string{"ffff"}, "page", dev, eightDaysAgo); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BeginUserSendWithDevice(sockRepeat, "prune-r", "conv-r", "status?", "page", dev, now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sockRepeat, "prune-r", "", true); err != nil {
		t.Fatal(err)
	}
	if rec, tok, err := ClaimPageUserSend(sockRepeat, PageMatchInput{
		ConversationID: "conv-r", RawText: capText, CleanedText: capText,
		BaseUUID: "u-term-repeat", MsgAt: now.Add(time.Minute), HasImage: false, Offset: 300, PrevHumanOffset: 100,
	}); err != nil || rec != nil || tok != "" {
		t.Fatalf("fresh text-only repeat after prune = (%+v, %q, %v); want (nil, \"\", nil)", rec, tok, err)
	}

	// Should-fix 4: RedactImagePaths redacts parsed local paths while preserving prose and URLs.
	for _, tc := range []struct {
		in, want string
	}{
		{"Is report.png ready?", "Is report.png ready?"},
		{"See https://example.com/a.png", "See https://example.com/a.png"},
		{"Check (/tmp/shot.png), please", "Check ([image]), please"},
		{"Look at '/tmp/invented\\ chat.png' and ~/Desktop/chat.JPG", "Look at [image] and [image]"},
		{"file:///tmp/a.webp /tmp/b.png", "[image] [image]"},
	} {
		if got := RedactImagePaths(tc.in, "[image]"); got != tc.want {
			t.Errorf("RedactImagePaths(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
