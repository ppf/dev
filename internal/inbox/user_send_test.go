package inbox

import (
	"path/filepath"
	"strings"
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

func TestClaimPageUserSendTextWithImage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	now := time.Now().Truncate(time.Second)

	t.Run("authenticated page text+image passes across kept-path, image-block, and marker forms + Pass 1 second boss", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			rawText string
			cleaned string
		}{
			{"kept path", "Napraw ten błąd\n\n/tmp/web-1.png", "Napraw ten błąd"},
			{"image block stripped path", "Napraw ten błąd", "Napraw ten błąd"},
			{"inline [Image #1] marker", "Napraw ten błąd\n\n[Image #1]", "Napraw ten błąd"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sock := filepath.Join(t.TempDir(), "tmux.sock")
				zero := int64(0)
				nonce, err := NewPageNonce()
				if err != nil {
					t.Fatal(err)
				}
				dev := PageDevice{ID: "dev-1", ManagerScope: true, BeforeOffset: &zero, PageNonce: nonce}
				if _, _, err := BeginUserSendFull(sock, "msg-img-1", "conv-1", "Napraw ten błąd", "Napraw ten błąd\n\n/tmp/web-1.png", []string{"abc123"}, "page", dev, now); err != nil {
					t.Fatal(err)
				}
				if err := FinishUserSend(sock, "msg-img-1", UserSendDispatched, false); err != nil {
					t.Fatal(err)
				}

				// --chat (AllowPageTextWithImage=false) MUST still refuse.
				if _, _, err := ClaimPageUserSend(sock, PageMatchInput{
					ConversationID:         "conv-1",
					RawText:                tc.rawText,
					CleanedText:            tc.cleaned,
					BaseUUID:               "u1",
					MsgAt:                  now.Add(time.Second),
					HasImage:               true,
					Offset:                 0,
					PageNonce:              nonce,
					RequirePageCorrelation: true,
					AllowPageTextWithImage: false,
				}); err == nil || !strings.Contains(err.Error(), "image/picture") {
					t.Fatalf("AllowPageTextWithImage=false err = %v, want image/picture refusal", err)
				}

				// --go/--command (AllowPageTextWithImage=true) MUST accept.
				rec, tok, err := ClaimPageUserSend(sock, PageMatchInput{
					ConversationID:         "conv-1",
					RawText:                tc.rawText,
					CleanedText:            tc.cleaned,
					BaseUUID:               "u1",
					MsgAt:                  now.Add(time.Second),
					HasImage:               true,
					Offset:                 0,
					PageNonce:              nonce,
					RequirePageCorrelation: true,
					AllowPageTextWithImage: true,
				})
				if err != nil || rec == nil || rec.ClientMsgID != "msg-img-1" || tok == "" {
					t.Fatalf("ClaimPageUserSend = (%v, %q, %v), want msg-img-1", rec, tok, err)
				}

				// Pass 1: second boss on the SAME BaseUUID (--command) MUST succeed.
				rec2, tok2, err := ClaimPageUserSend(sock, PageMatchInput{
					ConversationID:         "conv-1",
					RawText:                tc.rawText,
					CleanedText:            tc.cleaned,
					BaseUUID:               "u1",
					MsgAt:                  now.Add(time.Second),
					HasImage:               true,
					Offset:                 0,
					PageNonce:              nonce,
					RequirePageCorrelation: true,
					AllowPageTextWithImage: true,
				})
				if err != nil || rec2 == nil || rec2.ClientMsgID != "msg-img-1" || tok2 == "" || tok2 == tok {
					t.Fatalf("Pass 1 ClaimPageUserSend = (%v, %q, %v), want fresh token on msg-img-1", rec2, tok2, err)
				}

				// Pass 3: replay on a different BaseUUID MUST be refused.
				if _, _, err := ClaimPageUserSend(sock, PageMatchInput{
					ConversationID:         "conv-1",
					RawText:                tc.rawText,
					CleanedText:            tc.cleaned,
					BaseUUID:               "u2-replay",
					MsgAt:                  now.Add(2 * time.Second),
					HasImage:               true,
					Offset:                 500,
					PageNonce:              nonce,
					RequirePageCorrelation: true,
					AllowPageTextWithImage: true,
				}); err == nil || !strings.Contains(err.Error(), "replay refused") {
					t.Fatalf("replay err = %v, want replay refused", err)
				}
			})
		}
	})

	t.Run("image-only and missing-offset / bad-nonce page records stay refused", func(t *testing.T) {
		sock := filepath.Join(t.TempDir(), "tmux.sock")
		zero := int64(0)
		dev := PageDevice{ID: "dev-1", ManagerScope: true, BeforeOffset: &zero}
		if _, _, err := BeginUserSendFull(sock, "msg-img-only", "conv-1", "", "/tmp/web-only.png", []string{"abc"}, "page", dev, now); err != nil {
			t.Fatal(err)
		}
		if err := FinishUserSend(sock, "msg-img-only", UserSendDispatched, false); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ClaimPageUserSend(sock, PageMatchInput{
			ConversationID:         "conv-1",
			RawText:                "/tmp/web-only.png",
			CleanedText:            "",
			BaseUUID:               "u-only",
			MsgAt:                  now.Add(time.Second),
			HasImage:               true,
			Offset:                 0,
			AllowPageTextWithImage: true,
		}); err == nil || !strings.Contains(err.Error(), "image/picture") {
			t.Fatalf("image-only err = %v, want image/picture refusal", err)
		}

		// Missing BeforeOffset on picture record fails closed even on Claude (RequirePageCorrelation=false).
		sockNoOff := filepath.Join(t.TempDir(), "tmux-nooff.sock")
		devNoOff := PageDevice{ID: "dev-1", ManagerScope: true}
		if _, _, err := BeginUserSendFull(sockNoOff, "msg-nooff", "conv-1", "Napraw to", "Napraw to\n\n/tmp/web-2.png", []string{"def"}, "page", devNoOff, now); err != nil {
			t.Fatal(err)
		}
		if err := FinishUserSend(sockNoOff, "msg-nooff", UserSendDispatched, false); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ClaimPageUserSend(sockNoOff, PageMatchInput{
			ConversationID:         "conv-1",
			RawText:                "Napraw to\n\n/tmp/web-2.png",
			CleanedText:            "Napraw to",
			BaseUUID:               "u-nooff",
			MsgAt:                  now.Add(time.Second),
			HasImage:               true,
			Offset:                 10,
			AllowPageTextWithImage: true,
		}); err == nil {
			t.Fatal("missing BeforeOffset on picture record succeeded, want refusal")
		}
	})

	t.Run("earlier unclaimed page text+image row accounted in FIFO PriorHumans does not block later turn", func(t *testing.T) {
		sock := filepath.Join(t.TempDir(), "tmux.sock")
		off0 := int64(0)
		off1 := int64(250)
		nonce1, _ := NewPageNonce()
		nonce2, _ := NewPageNonce()
		if _, _, err := BeginUserSendFull(sock, "msg-pic-1", "conv-fifo", "Zobacz ten zrzut", "Zobacz ten zrzut\n\n/tmp/web-fifo.png", []string{"aaa"}, "page", PageDevice{ID: "dev-1", ManagerScope: true, BeforeOffset: &off0, PageNonce: nonce1}, now); err != nil {
			t.Fatal(err)
		}
		if err := FinishUserSend(sock, "msg-pic-1", UserSendDispatched, false); err != nil {
			t.Fatal(err)
		}
		if _, _, err := BeginUserSendWithDevice(sock, "msg-txt-2", "conv-fifo", "Dokończ teraz", "page", PageDevice{ID: "dev-1", ManagerScope: true, BeforeOffset: &off1, PageNonce: nonce2}, now.Add(5*time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := FinishUserSend(sock, "msg-txt-2", UserSendDispatched, false); err != nil {
			t.Fatal(err)
		}

		// Subsequent /manager text turn with prior text+image row in PriorHumans succeeds.
		prior := []HumanRowSummary{{
			UUID:               "conv-fifo:step:0",
			Offset:             0,
			At:                 now.Add(time.Second),
			TextSHA256:         ExactSum(CanonicalUserText("Zobacz ten zrzut\n\n/tmp/web-fifo.png")),
			StrippedTextSHA256: ExactSum(canonicalTextWithoutImages("Zobacz ten zrzut\n\n/tmp/web-fifo.png")),
			HasImage:           true,
			PageNonce:          nonce1,
		}}
		rec, tok, err := ClaimPageUserSend(sock, PageMatchInput{
			ConversationID:         "conv-fifo",
			RawText:                "Dokończ teraz",
			CleanedText:            "Dokończ teraz",
			BaseUUID:               "conv-fifo:step:2",
			MsgAt:                  now.Add(6 * time.Second),
			HasImage:               false,
			Offset:                 250,
			PriorHumans:            prior,
			PageNonce:              nonce2,
			RequirePageCorrelation: true,
			AllowPageTextWithImage: true,
		})
		if err != nil || rec == nil || rec.ClientMsgID != "msg-txt-2" || tok == "" {
			t.Fatalf("ClaimPageUserSend after prior text+image = (%v, %q, %v), want msg-txt-2", rec, tok, err)
		}
	})
}

// A /manager page send recorded with no device (paired before every pairing got a pair_id) is spent once an earlier
// transcript row shows it, refused with its own reason when it is this turn, and named with its window when unmatched.
func TestClaimPageUserSendNoDeviceRecord(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	sent := time.Now().Truncate(time.Second).Add(-18 * time.Minute)
	const pageText = "test if you start manager from web"
	record := func(t *testing.T) string {
		t.Helper()
		sock := filepath.Join(t.TempDir(), "tmux.sock")
		zero := int64(0)
		if _, _, err := BeginUserSendFull(sock, "web-nodev", "conv-1", pageText, pageText, nil, "page", PageDevice{BeforeOffset: &zero}, sent); err != nil {
			t.Fatal(err)
		}
		if err := FinishUserSend(sock, "web-nodev", UserSendDispatched, false); err != nil {
			t.Fatal(err)
		}
		return sock
	}
	terminal := PageMatchInput{ConversationID: "conv-1", RawText: "I znowu to samo", CleanedText: "I znowu to samo", BaseUUID: "u-term",
		MsgAt: sent.Add(18 * time.Minute), Offset: 400, AllowPageTextWithImage: true}

	t.Run("shown in an earlier row: a terminal turn passes", func(t *testing.T) {
		in := terminal
		in.PriorHumans = []HumanRowSummary{{UUID: "u-page", Offset: 0, At: sent.Add(time.Second), TextSHA256: ExactSum(CanonicalUserText(pageText))}}
		if rec, _, err := ClaimPageUserSend(record(t), in); rec != nil || err != nil {
			t.Fatalf("ClaimPageUserSend = (%v, %v), want terminal provenance", rec, err)
		}
	})
	t.Run("a text+picture send shown in an earlier image row: a terminal text turn passes", func(t *testing.T) {
		sock := filepath.Join(t.TempDir(), "tmux.sock")
		zero := int64(0)
		const words, delivered = "Zobacz to", "Zobacz to\n\n/tmp/web-pic.png"
		if _, _, err := BeginUserSendFull(sock, "web-pic", "conv-1", words, delivered, []string{"pic1"}, "page", PageDevice{BeforeOffset: &zero}, sent); err != nil {
			t.Fatal(err)
		}
		if err := FinishUserSend(sock, "web-pic", UserSendDispatched, false); err != nil {
			t.Fatal(err)
		}
		in := terminal
		in.PriorHumans = []HumanRowSummary{{UUID: "u-pic", Offset: 0, At: sent.Add(time.Second), HasImage: true,
			TextSHA256: ExactSum(CanonicalUserText(delivered)), StrippedTextSHA256: ExactSum(canonicalTextWithoutImages(delivered))}}
		if rec, _, err := ClaimPageUserSend(sock, in); rec != nil || err != nil {
			t.Fatalf("ClaimPageUserSend = (%v, %v), want terminal provenance", rec, err)
		}
	})
	t.Run("this turn: refused for no device", func(t *testing.T) {
		in := PageMatchInput{ConversationID: "conv-1", RawText: pageText, CleanedText: pageText, BaseUUID: "u-page",
			MsgAt: sent.Add(time.Second), Offset: 0, AllowPageTextWithImage: true}
		_, _, err := ClaimPageUserSend(record(t), in)
		if want := noDeviceRefusal + " (at " + sent.Format("15:04") + " from no paired device)"; err == nil || err.Error() != want {
			t.Fatalf("err = %v, want %q", err, want)
		}
	})
	t.Run("a row matching two records: the one sent closest to it is spent", func(t *testing.T) {
		sock := record(t)
		zero := int64(0)
		if _, _, err := BeginUserSendFull(sock, "web-dev", "conv-1", pageText, pageText, nil, "page", PageDevice{ID: "pair-1", Label: "iPad", ManagerScope: true, BeforeOffset: &zero}, sent.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := FinishUserSend(sock, "web-dev", UserSendDispatched, false); err != nil {
			t.Fatal(err)
		}
		in := terminal
		in.PriorHumans = []HumanRowSummary{{UUID: "u-page", Offset: 0, At: sent.Add(time.Minute + time.Second), TextSHA256: ExactSum(CanonicalUserText(pageText))}}
		if _, _, err := ClaimPageUserSend(sock, in); err == nil || !strings.Contains(err.Error(), "from no paired device is not matched") {
			t.Fatalf("err = %v, want the no-device record named", err)
		}
		// The row nearer the no-device send spends it instead, and the device's own later row claims its record
		in.PriorHumans[0].At = sent.Add(time.Second)
		if _, _, err := ClaimPageUserSend(sock, in); err == nil || !strings.Contains(err.Error(), "from iPad is not matched") {
			t.Fatalf("err = %v, want the iPad record named", err)
		}
		own := PageMatchInput{ConversationID: "conv-1", RawText: pageText, CleanedText: pageText, BaseUUID: "u-ipad",
			MsgAt: sent.Add(time.Minute + time.Second), Offset: 100, PriorHumans: in.PriorHumans, AllowPageTextWithImage: true}
		if rec, _, err := ClaimPageUserSend(sock, own); err != nil || rec == nil || rec.ClientMsgID != "web-dev" {
			t.Fatalf("ClaimPageUserSend = (%v, %v), want web-dev", rec, err)
		}
	})
	t.Run("not shown: a terminal turn is refused naming the record and its window", func(t *testing.T) {
		_, _, err := ClaimPageUserSend(record(t), terminal)
		want := "an earlier /manager page send at " + sent.Format("15:04") + " from no paired device is not matched to a turn yet"
		until := sent.Add(PageSendMaxSkew).Format("15:04") + " (30-minute window)"
		if err == nil || !strings.HasPrefix(err.Error(), want) || !strings.HasSuffix(err.Error(), until) {
			t.Fatalf("err = %v, want %q … %q", err, want, until)
		}
	})
}
