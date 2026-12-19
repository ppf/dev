package inbox

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

// Stop safety (m1910): only explicit /stop or /stop <id> matches; "stop", "anuluj", "cofnij" alone or inside an
// ordinary sentence MUST NEVER match and stop another running task.
func TestParseStopCommandSafety(t *testing.T) {
	for _, tc := range []struct {
		in     string
		wantID string
		wantOK bool
	}{
		{"/stop", "", true},
		{"  /stop  ", "", true},
		{"/STOP", "", true},
		{"/stop H42", "H42", true},
		{"/stop #H42", "H42", true},
		{"/stop h7", "H7", true},
		{"/stop 12", "H12", true},
		// Must NEVER match plain words or ordinary sentences (m1910)
		{"stop", "", false},
		{"anuluj", "", false},
		{"cofnij", "", false},
		{"Don't stop the build", "", false},
		{"Please stop and check the logs", "", false},
		{"Nie anuluj tego zadania, tylko dodaj test", "", false},
		{"Cofnijmy ten commit z wczoraj", "", false},
		{"Możesz ustawić stop-loss w tym PR?", "", false},
		{"If anything goes wrong use /stop H42 later", "", false},
		{"/stop H42 and then start another task", "", false},
		{"/stop H0", "", false},
		{"/stop all", "", false},
		{"wracamy do kart", "", false},
	} {
		id, ok := ParseStopCommand(tc.in)
		if ok != tc.wantOK || id != tc.wantID {
			t.Errorf("ParseStopCommand(%q) = (%q, %v), want (%q, %v)", tc.in, id, ok, tc.wantID, tc.wantOK)
		}
	}
}

func int64Ptr(v int64) *int64 { return &v }
func intPtr(v int) *int       { return &v }

func TestClaimPageUserSendProvenanceAndReplay(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Unix(1700000000, 0)

	// Subtest 1: Authenticated page send, per-attempt claimTokens (Finding #2: refused duplicate for SAME boss NEVER
	// releases Caller 1's UUID binding), newer identical send never shadows bound UUID, and full unclaim works.
	t.Run("authenticated and per-attempt tokens", func(t *testing.T) {
		sock := "/tmp/tmux-200/auth"
		dev := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true, BeforeOffset: int64Ptr(100)}
		if _, _, err := BeginUserSendWithDevice(sock, "m1", "conv-1", "zrób PR\r\n", "page", dev, now); err != nil {
			t.Fatal(err)
		}
		if err := FinishUserSend(sock, "m1", UserSendDispatched, false); err != nil {
			t.Fatal(err)
		}
		rec1, tok1, err := ClaimPageUserSend(sock, PageMatchInput{
			ConversationID: "conv-1", RawText: "zrób PR", CleanedText: "zrób PR",
			BaseUUID: "u1", MsgAt: now.Add(2 * time.Second),
			Offset: 150, PrevHumanOffset: 50,
		})
		if err != nil || rec1 == nil || tok1 == "" || rec1.ClientMsgID != "m1" {
			t.Fatalf("first claim = %+v, tok=%q, err=%v", rec1, tok1, err)
		}
		// Newer identical page send cannot shadow m1 already bound to u1.
		devNewer := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true, BeforeOffset: int64Ptr(300)}
		if _, _, err := BeginUserSendWithDevice(sock, "m1-newer", "conv-1", "zrób PR", "page", devNewer, now.Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := FinishUserSend(sock, "m1-newer", UserSendDispatched, false); err != nil {
			t.Fatal(err)
		}
		// Finding #2: duplicate attempt for the SAME boss on u1 gets its OWN tok2; when ClaimGo refuses it and it
		// calls UnclaimPageUserSend(..., tok2), m1 MUST stay bound to u1 because tok1 still owns it!
		rec2, tok2, err := ClaimPageUserSend(sock, PageMatchInput{
			ConversationID: "conv-1", RawText: "zrób PR", CleanedText: "zrób PR",
			BaseUUID: "u1", MsgAt: now.Add(3 * time.Second),
			Offset: 150, PrevHumanOffset: 50,
		})
		if err != nil || rec2 == nil || tok2 == "" || tok2 == tok1 || rec2.ClientMsgID != "m1" {
			t.Fatalf("duplicate attempt claim = %+v, tok2=%q (tok1=%q), err=%v", rec2, tok2, tok1, err)
		}
		if err := UnclaimPageUserSend(sock, "m1", "u1", tok2); err != nil {
			t.Fatal(err)
		}
		// Replay on u2 at offset 150 (before m1-newer's 300) MUST still be refused as replay!
		if _, _, err := ClaimPageUserSend(sock, PageMatchInput{
			ConversationID: "conv-1", RawText: "zrób PR", CleanedText: "zrób PR",
			BaseUUID: "u2", MsgAt: now.Add(4 * time.Second),
			Offset: 150, PrevHumanOffset: 50,
		}); err == nil || !strings.Contains(err.Error(), "replay refused") {
			t.Fatalf("replay after refused duplicate unclaim err = %v, want replay refused", err)
		}
		// Only after tok1 ALSO unclaims is m1 unbound.
		if err := UnclaimPageUserSend(sock, "m1", "u1", tok1); err != nil {
			t.Fatal(err)
		}
		if rec3, tok3, err := ClaimPageUserSend(sock, PageMatchInput{
			ConversationID: "conv-1", RawText: "zrób PR", CleanedText: "zrób PR",
			BaseUUID: "u2", MsgAt: now.Add(5 * time.Second),
			Offset: 150, PrevHumanOffset: 50,
		}); err != nil || rec3 == nil || tok3 == "" || rec3.ClientMsgID != "m1" {
			t.Fatalf("after full unclaim = %+v, %q, %v", rec3, tok3, err)
		}
	})

	// Subtest 2 (Finding #1): Two asynchronous page sends sharing BeforeOffset=100 before Claude writes row 1!
	// Both must bind cleanly in order without rejecting send 2.
	t.Run("async sends sharing BeforeOffset", func(t *testing.T) {
		sock := "/tmp/tmux-200/async"
		dev := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true, BeforeOffset: int64Ptr(100)}
		if _, _, err := BeginUserSendWithDevice(sock, "m-a", "conv-1", "task A", "page", dev, now); err != nil {
			t.Fatal(err)
		}
		_ = FinishUserSend(sock, "m-a", UserSendDispatched, false)
		if _, _, err := BeginUserSendWithDevice(sock, "m-b", "conv-1", "task B", "page", dev, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		_ = FinishUserSend(sock, "m-b", UserSendDispatched, false)

		recA, _, err := ClaimPageUserSend(sock, PageMatchInput{
			ConversationID: "conv-1", RawText: "task A", CleanedText: "task A",
			BaseUUID: "uA", MsgAt: now.Add(2 * time.Second),
			Offset: 100, PrevHumanOffset: 50,
		})
		if err != nil || recA == nil || recA.ClientMsgID != "m-a" {
			t.Fatalf("async send 1 = %+v, %v", recA, err)
		}
		recB, _, err := ClaimPageUserSend(sock, PageMatchInput{
			ConversationID: "conv-1", RawText: "task B", CleanedText: "task B",
			BaseUUID: "uB", MsgAt: now.Add(3 * time.Second),
			Offset: 250, PrevHumanOffset: 100,
			PriorHumans: []HumanRowSummary{{UUID: "uA", Offset: 100, TextSHA256: ExactSum("task A")}},
		})
		if err != nil || recB == nil || recB.ClientMsgID != "m-b" {
			t.Fatalf("async send 2 sharing BeforeOffset = %+v, %v; want m-b", recB, err)
		}
	})

	// Subtest 3 (Finding #1): Fail-closed on different conversation, missing offset with rewritten text, changed text,
	// stale send, unscoped device, uncertain state, and captioned web images — NONE may fall through to SourceTyped!
	t.Run("fail closed on all unverified web sends", func(t *testing.T) {
		dev := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true}

		// Different conversation within delivery window (even with rewritten text!) MUST fail closed, never SourceTyped.
		sockDiffConv := "/tmp/tmux-200/diff-conv"
		_, _, _ = BeginUserSendWithDevice(sockDiffConv, "m-other", "conv-OLD", "original text", "page", dev, now)
		_ = FinishUserSend(sockDiffConv, "m-other", UserSendDispatched, false)
		if rec, _, err := ClaimPageUserSend(sockDiffConv, PageMatchInput{
			ConversationID: "conv-NEW", RawText: "rewritten text", CleanedText: "rewritten text",
			BaseUUID: "u-dc", MsgAt: now.Add(2 * time.Second), Offset: 100, PrevHumanOffset: -1,
		}); err == nil || rec != nil {
			t.Fatalf("different-conversation web send fell through: rec=%+v err=%v", rec, err)
		}

		// Missing BeforeOffset + rewritten text within window MUST fail closed, never SourceTyped.
		sockNoOff := "/tmp/tmux-200/no-offset"
		_, _, _ = BeginUserSendWithDevice(sockNoOff, "m-nooff", "conv-1", "do X", "page", dev, now)
		_ = FinishUserSend(sockNoOff, "m-nooff", UserSendDispatched, false)
		if rec, _, err := ClaimPageUserSend(sockNoOff, PageMatchInput{
			ConversationID: "conv-1", RawText: "do Y", CleanedText: "do Y",
			BaseUUID: "u-no", MsgAt: now.Add(2 * time.Second), Offset: 100, PrevHumanOffset: -1,
		}); err == nil || rec != nil {
			t.Fatalf("missing-offset rewritten web send fell through: rec=%+v err=%v", rec, err)
		}

		// Fix #1 (review-436-fixes2): with BeforeOffset == nil, an OLDER terminal row in PriorHumans sharing the same
		// digest ("do X") MUST NOT account away the later web send and let a rewritten web row ("do Y") fall through!
		if rec, _, err := ClaimPageUserSend(sockNoOff, PageMatchInput{
			ConversationID: "conv-1", RawText: "do Y", CleanedText: "do Y",
			BaseUUID: "u-no-2", MsgAt: now.Add(2 * time.Second), Offset: 400, PrevHumanOffset: 50,
			PriorHumans: []HumanRowSummary{{UUID: "u-old-term", Offset: 50, At: now.Add(-5 * time.Minute), TextSHA256: ExactSum("do X")}},
		}); err == nil || rec != nil {
			t.Fatalf("offset-less web send was wrongly accounted away by older terminal row: rec=%+v err=%v", rec, err)
		}

		// Stale page send beyond PageSendMaxSkew MUST fail closed.
		sockStale := "/tmp/tmux-200/stale"
		_, _, _ = BeginUserSendWithDevice(sockStale, "m-stale", "conv-1", "stale order", "page", dev, now)
		_ = FinishUserSend(sockStale, "m-stale", UserSendDispatched, false)
		if _, _, err := ClaimPageUserSend(sockStale, PageMatchInput{
			ConversationID: "conv-1", RawText: "stale order", CleanedText: "stale order",
			BaseUUID: "u-st", MsgAt: now.Add(PageSendMaxSkew + time.Minute), Offset: -1, PrevHumanOffset: -1,
		}); err == nil || !strings.Contains(err.Error(), "delivery window") {
			t.Fatalf("stale page send err = %v, want delivery window refusal", err)
		}

		// Unscoped device MUST fail closed.
		sockUnscoped := "/tmp/tmux-200/unscoped"
		_, _, _ = BeginUserSend(sockUnscoped, "m-no-scope", "conv-1", "unscoped order", "page", now)
		_ = FinishUserSend(sockUnscoped, "m-no-scope", UserSendDispatched, false)
		if _, _, err := ClaimPageUserSend(sockUnscoped, PageMatchInput{
			ConversationID: "conv-1", RawText: "unscoped order", CleanedText: "unscoped order",
			BaseUUID: "u-us", MsgAt: now.Add(time.Second), Offset: -1, PrevHumanOffset: -1,
		}); err == nil || !strings.Contains(err.Error(), "manager scope") {
			t.Fatalf("unscoped err = %v, want manager scope refusal", err)
		}

		// Uncertain delivery state MUST fail closed.
		sockUnc := "/tmp/tmux-200/uncertain"
		_, _, _ = BeginUserSendWithDevice(sockUnc, "m-unc", "conv-1", "uncertain order", "page", dev, now)
		_ = FinishUserSend(sockUnc, "m-unc", UserSendUncertain, false)
		if _, _, err := ClaimPageUserSend(sockUnc, PageMatchInput{
			ConversationID: "conv-1", RawText: "uncertain order", CleanedText: "uncertain order",
			BaseUUID: "u-un", MsgAt: now.Add(time.Second), Offset: -1, PrevHumanOffset: -1,
		}); err == nil || !strings.Contains(err.Error(), "uncertain") {
			t.Fatalf("uncertain err = %v, want uncertain refusal", err)
		}

		// Captioned web image (path rewritten to image block leaving only caption) MUST fail closed.
		sockPic := "/tmp/tmux-200/picture"
		devPic := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true, BeforeOffset: int64Ptr(100)}
		_, _, _ = BeginUserSendWithDevice(sockPic, "m-pic", "conv-1", "fix this /tmp/screen.png", "page", devPic, now)
		_ = FinishUserSend(sockPic, "m-pic", UserSendDispatched, false)
		if _, _, err := ClaimPageUserSend(sockPic, PageMatchInput{
			ConversationID: "conv-1", RawText: "fix this", CleanedText: "fix this",
			BaseUUID: "u-pic", MsgAt: now.Add(time.Second), HasImage: true, Offset: 150, PrevHumanOffset: 50,
		}); err == nil || !strings.Contains(err.Error(), "picture") {
			t.Fatalf("captioned web image err = %v, want picture refusal", err)
		}
	})

	// Subtest 4: Genuine terminal command after an earlier conversational /manager send accounted for in PriorHumans
	// cleanly returns (nil, "", nil) -> SourceTyped!
	t.Run("genuine terminal send after accounted earlier page chat", func(t *testing.T) {
		sock := "/tmp/tmux-200/terminal"
		dev := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true, BeforeOffset: int64Ptr(100)}
		_, _, _ = BeginUserSendWithDevice(sock, "m-chat", "conv-1", "status?", "page", dev, now)
		_ = FinishUserSend(sock, "m-chat", UserSendDispatched, false)
		rec, tok, err := ClaimPageUserSend(sock, PageMatchInput{
			ConversationID: "conv-1", RawText: "terminal only command", CleanedText: "terminal only command",
			BaseUUID: "u-term", MsgAt: now.Add(10 * time.Second), Offset: 400, PrevHumanOffset: 100,
			PriorHumans: []HumanRowSummary{{UUID: "u-chat", Offset: 100, At: now.Add(time.Second), TextSHA256: ExactSum("status?")}},
		})
		if err != nil || rec != nil || tok != "" {
			t.Fatalf("genuine terminal message = (%+v, %q, %v); want (nil, \"\", nil)", rec, tok, err)
		}
	})

	// Subtest 5 (Fix #2, review-436-fixes2): pre-upgrade records with claimed_uuid + legacy claim_keys (or neither
	// claim_keys nor claim_tokens) MUST preserve their spent binding when a refused duplicate adds & removes its token.
	t.Run("upgrade preserves legacy claimed_uuid holds on rollback", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			sock string
			raw  string
		}{
			{
				name: "legacy claim_keys without claim_tokens",
				sock: "/tmp/tmux-200/legacy-keys",
				raw:  `[{"client_msg_id":"m-leg","conversation_id":"conv-1","text_sha256":"` + ExactSum("zrób PR") + `","text_sum":"` + TextSum("zrób PR") + `","via":"page","state":"dispatched","at":1700000000,"device_id":"pair-1","manager_scope":true,"claimed_uuid":"u1","claim_keys":["u1 boss-a"]}]`,
			},
			{
				name: "bare legacy claimed_uuid without claim_keys or claim_tokens",
				sock: "/tmp/tmux-200/legacy-bare",
				raw:  `[{"client_msg_id":"m-leg","conversation_id":"conv-1","text_sha256":"` + ExactSum("zrób PR") + `","text_sum":"` + TextSum("zrób PR") + `","via":"page","state":"dispatched","at":1700000000,"device_id":"pair-1","manager_scope":true,"claimed_uuid":"u1"}]`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p, err := userSendsPath(tc.sock)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(p[:strings.LastIndex(p, "/")], 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(tc.raw), 0o600); err != nil {
					t.Fatal(err)
				}
				rec, tok, err := ClaimPageUserSend(tc.sock, PageMatchInput{
					ConversationID: "conv-1", RawText: "zrób PR", CleanedText: "zrób PR",
					BaseUUID: "u1", MsgAt: now.Add(2 * time.Second), Offset: 100, PrevHumanOffset: -1,
				})
				if err != nil || rec == nil || tok == "" {
					t.Fatalf("duplicate claim on legacy record = %+v, %q, %v", rec, tok, err)
				}
				// Refused duplicate rolls back its own token -> legacy hold MUST keep claimed_uuid == "u1"!
				if err := UnclaimPageUserSend(tc.sock, "m-leg", "u1", tok); err != nil {
					t.Fatal(err)
				}
				if _, _, err := ClaimPageUserSend(tc.sock, PageMatchInput{
					ConversationID: "conv-1", RawText: "zrób PR", CleanedText: "zrób PR",
					BaseUUID: "u2", MsgAt: now.Add(3 * time.Second), Offset: 200, PrevHumanOffset: 100,
				}); err == nil || !strings.Contains(err.Error(), "replay refused") {
					t.Fatalf("replay after legacy rollback err = %v, want replay refused", err)
				}
			})
		}
	})
}

func TestAutoFallbackConsecutiveAndWindow(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := OpenHandoffs("/tmp/tmux-300/default")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)

	addNoCard := func(line string) Handoff {
		t.Helper()
		h, err := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: line, Go: "go", Source: SourceTyped, At: now.Unix()})
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
		return h
	}

	// Should-Fix 3: 2 adjacent false starts anywhere in the window (e.g. H1 & H2 stopped by ID after H3 already exists)
	// MUST trigger the 2-consecutive auto-fallback, not only the newest suffix!
	h1 := addNoCard("task 1")
	h2 := addNoCard("task 2")
	_ = addNoCard("task 3 still ok")
	if h1.ID != "H1" || h2.ID != "H2" {
		t.Fatalf("ids = %s, %s; want H1, H2", h1.ID, h2.ID)
	}
	_, _, fb1, pol1, err := s.MarkFalseStart("H1", "/stop", now)
	if err != nil || fb1 || pol1.RequireCards {
		t.Fatalf("after 1 false start: fb=%v pol=%+v err=%v", fb1, pol1, err)
	}
	if _, err := s.setCancelState("H1", CancelConfirmed); err != nil {
		t.Fatal(err)
	}
	_, already, fbDup, _, err := s.MarkFalseStart("H1", "/stop", now)
	if err != nil || !already || fbDup {
		t.Fatalf("duplicate stop: already=%v fb=%v err=%v", already, fbDup, err)
	}
	_, _, fb2, pol2, err := s.MarkFalseStart("H2", "/stop", now)
	if err != nil || !fb2 || !pol2.RequireCards || !strings.Contains(pol2.Reason, "2 consecutive") {
		t.Fatalf("after 2 adjacent older false starts [H1(F), H2(F), H3(ok)]: fb=%v pol=%+v err=%v", fb2, pol2, err)
	}

	polReset, err := s.SetRequireCards(false, "manual", "cli", now)
	if err != nil || polReset.RequireCards || polReset.EpochID != 3 {
		t.Fatalf("reset policy = %+v, %v", polReset, err)
	}

	var ids []string
	for i := range 6 {
		ids = append(ids, addNoCard("batch "+string(rune('a'+i))).ID)
	}
	if _, _, fb, _, err := s.MarkFalseStart(ids[0], "page", now); err != nil || fb {
		t.Fatalf("stop 1/6: fb=%v err=%v", fb, err)
	}
	if _, _, fb, _, err := s.MarkFalseStart(ids[2], "page", now); err != nil || fb {
		t.Fatalf("stop 2/6: fb=%v err=%v", fb, err)
	}
	if _, _, fb, pol, err := s.MarkFalseStart(ids[4], "page", now); err != nil || !fb || !pol.RequireCards || !strings.Contains(pol.Reason, "3/6") {
		t.Fatalf("stop 3/6: fb=%v pol=%+v err=%v", fb, pol, err)
	}
}

// Finding #3: stop cancels queued messages directly, requires explicit @dev_active_handoff + exact @agent_prompts
// (unchanged prompt count NEVER qualifies!), and targets child workers ONLY by explicit @dev_handoff_id == h.ID
// (never by parent session + creation time).
func TestStopHandoffSafetyAndAttribution(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	sock := r.boss.socket
	now := time.Unix(1700000000, 0)
	s, err := OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: Queued inbox handoff (via message or queued prompt routed to inbox) is removed directly (CancelConfirmed).
	placeQueuedHandoff(t, r, "handoff:H1", "H1")
	hq, err := s.AddRecord(Handoff{
		Kind: TypedGo, Boss: r.boss.Name, Line: "ship it", Go: "ship it", Source: SourceTyped,
		Session: r.boss.Box.session, Delivery: "message", MessageID: "handoff:H1", At: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	resQ, err := StopHandoff(nil, sock, hq.ID, "/stop", now.Add(time.Second))
	if err != nil || resQ.CancelState != CancelConfirmed || !resQ.CancelledQueued || len(resQ.Interrupted) != 0 || resQ.NoteSent {
		t.Fatalf("queued cancel = %+v, %v", resQ, err)
	}
	if !strings.Contains(resQ.Message, "Anulowano oczekujące #"+hq.ID) {
		t.Errorf("queued stop message = %q", resQ.Message)
	}
	r.must(r.boss.pull(r.now))
	bt, err := r.boss.Box.Take()
	if err != nil || len(bt.Notes) != 0 {
		t.Fatalf("queued note still in boss inbox after stop: %+v, %v", bt.Notes, err)
	}

	origSendKeys, origResolve, origList, origStartedBy, origReadStatus, origRecipient, origReadActive, origReadWorker :=
		stopSendKeys, stopResolve, stopList, stopStartedBy, stopReadStatus, stopRecipient, stopReadActiveHandoffs, stopReadWorkerHandoffs
	t.Cleanup(func() {
		stopSendKeys, stopResolve, stopList, stopStartedBy, stopReadStatus, stopRecipient, stopReadActiveHandoffs, stopReadWorkerHandoffs =
			origSendKeys, origResolve, origList, origStartedBy, origReadStatus, origRecipient, origReadActive, origReadWorker
	})

	var escPanes []string
	var stopStatus control.Status
	var liveWorkers []control.Agent
	var activeHIDs []string
	var activePrompt int
	workerHIDs := map[string][]string{}
	var listErr error
	sessionOut := "$2-100"
	var sessionErr error

	stopSendKeys = func(_ *tmux.Client, pane string, keys []string) error {
		if slices.Contains(keys, "esc") {
			escPanes = append(escPanes, pane)
		}
		return nil
	}
	stopResolve = func(_ *tmux.Client, target string) (control.Agent, error) {
		return control.Agent{Session: target, Pane: "%2", Label: "Claude", State: stopStatus.Trusted()}, nil
	}
	stopReadStatus = func(_ *tmux.Client, _ string) (control.Status, error) { return stopStatus, nil }
	stopList = func(_ *tmux.Client) ([]control.Agent, error) { return liveWorkers, listErr }
	stopStartedBy = func(_ *tmux.Client, agents []control.Agent, _ string) ([]control.Agent, error) { return agents, nil }
	stopRecipient = func(_ *tmux.Client, name string) (Boss, error) {
		b, err := Open(sock, sessionOut)
		return Boss{Name: name, Box: b}, err
	}
	stopReadActiveHandoffs = func(_ *tmux.Client, _ string) ([]string, int, bool) {
		return activeHIDs, activePrompt, len(activeHIDs) > 0 && activePrompt > 0
	}
	stopReadWorkerHandoffs = func(_ *tmux.Client, session string) ([]string, error) {
		return workerHIDs[session], nil
	}

	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" && args[len(args)-1] == "#{session_id}-#{session_created}" {
			return sessionOut, sessionErr
		}
		return "", nil
	})
	_, _ = s.SetRequireCards(false, "test", "cli", now)

	// Case 2: session lookup error fails closed (NEVER defaults sameSession=true).
	hSessErr, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "a", Go: "a", Session: "$2-100", BossPrompts: intPtr(5), At: now.Unix()})
	sessionErr = errors.New("tmux socket busy")
	escPanes = nil
	res, err := StopHandoff(c, sock, hSessErr.ID, "/stop", now.Add(time.Second))
	if err != nil || res.CancelState != CancelUnverified || len(escPanes) != 0 {
		t.Fatalf("session lookup err = %+v, esc=%v, err=%v; want unverified and no Escape", res, escPanes, err)
	}
	sessionErr = nil

	// Case 3 (Finding #3): recent working stretch with UNCHANGED prompt count (Prompts=5, expected=6) MUST NOT qualify!
	hUnchanged, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "unchanged", Go: "u", Session: "$2-100", BossPrompts: intPtr(5), At: now.Unix()})
	activeHIDs, activePrompt = []string{hUnchanged.ID}, 6
	stopStatus = control.Status{Command: "claude", State: agent.Working, StateCmd: "claude", Prompts: "5", Since: strconv.FormatInt(now.Unix(), 10)}
	escPanes = nil
	res, err = StopHandoff(c, sock, hUnchanged.ID, "/stop", now.Add(2*time.Second))
	if err != nil || res.CancelState != CancelUnverified || len(escPanes) != 0 {
		t.Fatalf("unchanged prompt count = %+v, esc=%v, err=%v; want unverified and NO Escape", res, escPanes, err)
	}

	// Case 4 (Finding #3): boss moved on to a different turn (Prompts=7 > expected=6) -> CancelInactive, no Escape!
	hOldTurn, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "b", Go: "b", Session: "$2-100", BossPrompts: intPtr(5), At: now.Unix()})
	activeHIDs, activePrompt = []string{hOldTurn.ID}, 6
	stopStatus = control.Status{Command: "claude", State: agent.Working, StateCmd: "claude", Prompts: "7", Since: strconv.FormatInt(now.Unix()+10, 10)}
	escPanes = nil
	res, err = StopHandoff(c, sock, hOldTurn.ID, "/stop", now.Add(15*time.Second))
	if err != nil || res.CancelState != CancelInactive || len(escPanes) != 0 {
		t.Fatalf("newer prompt turn = %+v, esc=%v, err=%v; want inactive and no Escape", res, escPanes, err)
	}

	// Case 5 (Finding #3): child worker attribution uses ONLY explicit @dev_handoff_id containing h.ID.
	// Even when the boss already moved on to another handoff/turn, w-tagged (with @dev_handoff_id containing hChild.ID)
	// IS interrupted, while w-untagged and w-other (different handoff ID) are NEVER interrupted!
	hChild, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "child task", Go: "c", Session: "$2-100", BossPrompts: intPtr(8), At: now.Unix()})
	activeHIDs, activePrompt = []string{"H99"}, 10 // boss moved on to a totally different handoff H99!
	stopStatus = control.Status{Command: "claude", State: agent.Working, StateCmd: "claude", Prompts: "10", Since: strconv.FormatInt(now.Unix()+20, 10)}
	liveWorkers = []control.Agent{
		{Session: "w-untagged", Pane: "%10", State: agent.Working},
		{Session: "w-other", Pane: "%11", State: agent.Working},
		{Session: "w-tagged", Pane: "%12", State: agent.Working},
		{Session: "w-unknown-state", Pane: "%13", State: ""},
	}
	workerHIDs = map[string][]string{
		"w-untagged":      nil,
		"w-other":         {"H99"},
		"w-tagged":        {hChild.ID, "H77"},
		"w-unknown-state": {hChild.ID},
	}
	escPanes = nil
	res, err = StopHandoff(c, sock, hChild.ID, "/stop", now.Add(25*time.Second))
	if err != nil || res.CancelState != CancelConfirmed || !res.NoteSent {
		t.Fatalf("explicitly tagged worker stop = %+v, %v", res, err)
	}
	if !slices.Equal(escPanes, []string{"%12"}) {
		t.Fatalf("escPanes = %v, want ONLY tagged working child %%12", escPanes)
	}

	// Case 6 (Fix #3, review-436-fixes2): multi-handoff batch delivers [hBatch1, hBatch2] together on turn 11.
	// Stopping the EARLIER handoff hBatch1 MUST interrupt BOTH the active boss turn AND the batched child worker!
	hBatch1, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "batched 1", Go: "b1", Session: "$2-100", BossPrompts: intPtr(10), At: now.Unix()})
	hBatch2, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "batched 2", Go: "b2", Session: "$2-100", BossPrompts: intPtr(10), At: now.Unix()})
	batchIDs := BatchHandoffIDs(Batch{Notes: []Note{{HandoffID: hBatch1.ID}, {HandoffID: hBatch2.ID}}})
	if !slices.Equal(batchIDs, []string{hBatch1.ID, hBatch2.ID}) {
		t.Fatalf("BatchHandoffIDs = %v, want [%s %s]", batchIDs, hBatch1.ID, hBatch2.ID)
	}
	activeHIDs, activePrompt = batchIDs, 11
	stopStatus = control.Status{Command: "claude", State: agent.Working, StateCmd: "claude", Prompts: "11", Since: strconv.FormatInt(now.Unix()+1, 10)}
	liveWorkers = []control.Agent{{Session: "w-batch", Pane: "%14", State: agent.Working}}
	workerHIDs = map[string][]string{"w-batch": batchIDs}
	escPanes = nil
	res, err = StopHandoff(c, sock, hBatch1.ID, "/stop", now.Add(30*time.Second))
	if err != nil || res.CancelState != CancelConfirmed || !res.NoteSent || !slices.Contains(escPanes, "%2") || !slices.Contains(escPanes, "%14") {
		t.Fatalf("earlier batched handoff stop = %+v, esc=%v, err=%v; want confirmed + boss %%2 + worker %%14", res, escPanes, err)
	}

	// Case 7 (Fix #5, review-436-fixes2): worker lookup error MUST stay retryable (CancelRequested + ErrStopDelivery),
	// NEVER masked as CancelConfirmed even if escaping the boss succeeded!
	hLookupErr, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "lookup fail", Go: "lf", Session: "$2-100", BossPrompts: intPtr(11), At: now.Unix()})
	activeHIDs, activePrompt = []string{hLookupErr.ID}, 12
	stopStatus = control.Status{Command: "claude", State: agent.Working, StateCmd: "claude", Prompts: "12", Since: strconv.FormatInt(now.Unix()+2, 10)}
	listErr = errors.New("tmux list-panes transient failure")
	escPanes = nil
	res, err = StopHandoff(c, sock, hLookupErr.ID, "/stop", now.Add(35*time.Second))
	if !errors.Is(err, ErrStopDelivery) || res.CancelState != CancelRequested {
		t.Fatalf("worker lookup failure = %+v, %v; want ErrStopDelivery + CancelRequested", res, err)
	}
	listErr = nil
}

// ActiveHandoffID must only return the handoff ID when @agent_prompts matches expectedPrompt.
func TestActiveHandoffIDExactPromptMatch(t *testing.T) {
	prompts := "6"
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[len(args)-1] {
		case "#{" + OptActiveHandoff + "}":
			return "H41,H42:6", nil
		case "#{@agent_prompts}":
			return prompts, nil
		}
		return "", nil
	})
	if got := ActiveHandoffIDs(c, "%2"); !slices.Equal(got, []string{"H41", "H42"}) {
		t.Fatalf("ActiveHandoffIDs on exact prompt 6 = %v, want [H41 H42]", got)
	}
	prompts = "5"
	if got := ActiveHandoffIDs(c, "%2"); len(got) != 0 {
		t.Fatalf("ActiveHandoffIDs on unchanged prompt 5 = %v, want empty", got)
	}
	prompts = "7"
	if got := ActiveHandoffIDs(c, "%2"); len(got) != 0 {
		t.Fatalf("ActiveHandoffIDs on newer prompt 7 = %v, want empty", got)
	}
}

// Finding #4: StopRequestID is persisted atomically inside handoffs.json together with FalseStart=true, so retrying
// bare /stop with the same request_id NEVER stops a second handoff or loses its retry target across two files.
func TestStopHandoffRequestIDIdempotency(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-402/default"
	now := time.Unix(1700000000, 0)
	s, err := OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	h1, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-a", Line: "first", Go: "first", Source: SourcePage, At: now.Unix()})
	h2, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-b", Line: "second", Go: "second", Source: SourcePage, At: now.Add(time.Second).Unix()})

	res1, err := StopHandoffWithRequestID(nil, sock, "req-1", "", "/stop", now.Add(2*time.Second))
	if err != nil || res1.Handoff.ID != h2.ID || res1.AlreadyStopped || res1.Handoff.StopRequestID != "req-1" {
		t.Fatalf("first bare /stop = %+v, %v; want %s with StopRequestID=req-1", res1, err, h2.ID)
	}
	// Retry bare /stop with the SAME request_id -> must return h2 as AlreadyStopped and NEVER touch h1!
	// Also verifies Fix #2 (review-436-fixes3): an unverified replay uses the unverified message (NEVER "was already stopped").
	res2, err := StopHandoffWithRequestID(nil, sock, "req-1", "", "/stop", now.Add(3*time.Second))
	if err != nil || res2.Handoff.ID != h2.ID || !res2.AlreadyStopped || res2.CancelState != CancelUnverified {
		t.Fatalf("retried bare /stop = %+v, %v; want already stopped unverified %s", res2, err, h2.ID)
	}
	if strings.Contains(res2.Message, "was already stopped") || !strings.Contains(res2.Message, "nie udało się potwierdzić") {
		t.Fatalf("unverified replay message = %q, want unverified message (not 'was already stopped')", res2.Message)
	}
	hs, err := s.RecentNoCard(5)
	if err != nil || len(hs) != 2 {
		t.Fatalf("recent = %+v, %v", hs, err)
	}
	if hs[1].ID != h1.ID || hs[1].FalseStart {
		t.Fatalf("H1 was wrongly stopped by retried bare /stop: %+v", hs[1])
	}
	stats, err := s.Stats(now.Add(4 * time.Second))
	if err != nil || stats.WindowFalseStarts != 1 || stats.RequireCards {
		t.Fatalf("stats after idempotent retry = %+v, %v; want 1 false start and RequireCards=false", stats, err)
	}
	if _, err := StopHandoffWithRequestID(nil, sock, "req-1", h1.ID, "/stop", now.Add(5*time.Second)); !errors.Is(err, ErrStopConflict) {
		t.Fatalf("different target with same req-1 err = %v, want ErrStopConflict", err)
	}

	// Fix #1 (review-436-fixes3): a fresh explicit stop ("req-explicit") targeting an ALREADY completed handoff (h2)
	// MUST persist its request ID binding on h2 before returning, so reusing "req-explicit" with a bare /stop later
	// still resolves h2 and NEVER selects a newer unstopped handoff (h3)!
	if _, err := s.setCancelState(h2.ID, CancelConfirmed); err != nil {
		t.Fatal(err)
	}
	resExp, err := StopHandoffWithRequestID(nil, sock, "req-explicit", h2.ID, "/stop", now.Add(6*time.Second))
	if err != nil || resExp.Handoff.ID != h2.ID || !resExp.AlreadyStopped {
		t.Fatalf("fresh explicit stop on completed %s = %+v, %v", h2.ID, resExp, err)
	}
	h3, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-c", Line: "third", Go: "third", Source: SourcePage, At: now.Add(7 * time.Second).Unix()})
	resReuse, err := StopHandoffWithRequestID(nil, sock, "req-explicit", "", "/stop", now.Add(8*time.Second))
	if err != nil || resReuse.Handoff.ID != h2.ID || !resReuse.AlreadyStopped {
		t.Fatalf("reusing req-explicit as bare /stop = %+v, %v; want already stopped %s (NOT %s)", resReuse, err, h2.ID, h3.ID)
	}
	recentAfter, _ := s.RecentNoCard(5)
	if len(recentAfter) == 0 || recentAfter[0].ID != h3.ID || recentAfter[0].FalseStart {
		t.Fatalf("newer handoff %s was wrongly stopped by reusing req-explicit: %+v", h3.ID, recentAfter[0])
	}
}

// Finding #5: failed policy write at threshold enforces RequireCards durably from handoffs.json; failed Escape OR
// failed final cancel-state write returns ErrStopDelivery with CancelState="requested" instead of reporting success.
func TestStopHandoffPartialFailureAndDurablePolicy(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-403/default"
	now := time.Unix(1700000000, 0)
	s, err := OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}

	origSendKeys, origResolve, origList, origStartedBy, origReadStatus, origRecipient, origReadActive, origReadWorker :=
		stopSendKeys, stopResolve, stopList, stopStartedBy, stopReadStatus, stopRecipient, stopReadActiveHandoffs, stopReadWorkerHandoffs
	t.Cleanup(func() {
		stopSendKeys, stopResolve, stopList, stopStartedBy, stopReadStatus, stopRecipient, stopReadActiveHandoffs, stopReadWorkerHandoffs =
			origSendKeys, origResolve, origList, origStartedBy, origReadStatus, origRecipient, origReadActive, origReadWorker
	})

	failEsc := true
	breakStateSave := false
	escCalls := 0
	stopSendKeys = func(_ *tmux.Client, _ string, _ []string) error {
		escCalls++
		if failEsc {
			return errors.New("tmux send-keys transient error")
		}
		if breakStateSave {
			// Sabotage handoffs.json.tmp right before setCancelState writes the final cancel_state!
			_ = os.MkdirAll(s.path+".tmp", 0o700)
		}
		return nil
	}
	stopResolve = func(_ *tmux.Client, target string) (control.Agent, error) {
		return control.Agent{Session: target, Pane: "%2", Label: "Claude", State: agent.Working}, nil
	}
	stopReadStatus = func(_ *tmux.Client, _ string) (control.Status, error) {
		return control.Status{Command: "claude", State: agent.Working, StateCmd: "claude", Prompts: "4", Since: strconv.FormatInt(now.Unix()+1, 10)}, nil
	}
	stopList = func(_ *tmux.Client) ([]control.Agent, error) { return nil, nil }
	stopStartedBy = func(_ *tmux.Client, _ []control.Agent, _ string) ([]control.Agent, error) { return nil, nil }
	stopRecipient = func(_ *tmux.Client, name string) (Boss, error) {
		b, err := Open(sock, "$2-100")
		return Boss{Name: name, Box: b}, err
	}
	stopReadActiveHandoffs = func(_ *tmux.Client, _ string) ([]string, int, bool) { return []string{"H2"}, 4, true }
	stopReadWorkerHandoffs = func(_ *tmux.Client, _ string) ([]string, error) { return nil, nil }
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" && args[len(args)-1] == "#{session_id}-#{session_created}" {
			return "$2-100", nil
		}
		return "", nil
	})

	h1, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "one", Go: "one", Session: "$2-100", BossPrompts: intPtr(1), At: now.Unix()})
	h2, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "two", Go: "two", Session: "$2-100", BossPrompts: intPtr(3), At: now.Add(time.Second).Unix()})

	failEsc = false
	if _, err := StopHandoff(nil, sock, h1.ID, "/stop", now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Sabotage policy.json.tmp so policy cache write fails, AND make Escape fail on first attempt for H2.
	if err := os.MkdirAll(s.policyPath()+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	failEsc = true
	resFail, err := StopHandoffWithRequestID(c, sock, "req-h2", "", "/stop", now.Add(3*time.Second))
	if !errors.Is(err, ErrStopDelivery) || resFail.CancelState != CancelRequested || resFail.Handoff.ID != h2.ID {
		t.Fatalf("failed Escape = %+v, %v; want ErrStopDelivery + CancelRequested on %s", resFail, err, h2.ID)
	}
	if _, statErr := os.Stat(s.policyPath()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected policy.json not to be written when .tmp write fails, statErr = %v", statErr)
	}
	effPol, effStats, err := s.EffectivePolicy(now.Add(4 * time.Second))
	if err != nil || !effPol.RequireCards || !effStats.RequireCards || effStats.ConsecutiveFalse != 2 {
		t.Fatalf("durable fallback failed: pol=%+v stats=%+v err=%v", effPol, effStats, err)
	}

	// Finding #5: Escape succeeds, but saving final cancel_state fails -> MUST return ErrStopDelivery + CancelRequested!
	failEsc = false
	breakStateSave = true
	resSaveFail, err := StopHandoffWithRequestID(c, sock, "req-h2", "", "/stop", now.Add(5*time.Second))
	if !errors.Is(err, ErrStopDelivery) || resSaveFail.CancelState != CancelRequested {
		t.Fatalf("failed final cancel_state save = %+v, %v; want ErrStopDelivery + CancelRequested", resSaveFail, err)
	}
	_ = os.RemoveAll(s.path + ".tmp")
	breakStateSave = false

	// Retry once disk is healthy: completes cleanly -> CancelConfirmed on H2 without double-counting!
	resRetry, err := StopHandoffWithRequestID(c, sock, "req-h2", "", "/stop", now.Add(6*time.Second))
	if err != nil || resRetry.AlreadyStopped || resRetry.CancelState != CancelConfirmed || resRetry.Handoff.ID != h2.ID || !resRetry.NoteSent {
		t.Fatalf("retry after recovery = %+v, %v; want confirmed on %s", resRetry, err, h2.ID)
	}
	if escCalls != 3 {
		t.Errorf("escCalls = %d, want 3 (1 failed Esc + 1 failed state save + 1 clean retry)", escCalls)
	}

	// Fix #4 (review-436-fixes2): a SECOND bare request ("req-second") selecting a still-pending handoff (h3) MUST
	// ALSO persist its own request ID on h3 so if h4 arrives later, retrying "req-second" NEVER retargets h4!
	_, _ = s.SetRequireCards(false, "reset", "cli", now.Add(7*time.Second))
	_ = os.RemoveAll(s.policyPath() + ".tmp")
	h3, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "three", Go: "three", Session: "$2-100", BossPrompts: intPtr(5), At: now.Add(8 * time.Second).Unix()})
	stopReadActiveHandoffs = func(_ *tmux.Client, _ string) ([]string, int, bool) { return []string{h3.ID}, 6, true }
	stopReadStatus = func(_ *tmux.Client, _ string) (control.Status, error) {
		return control.Status{Command: "claude", State: agent.Working, StateCmd: "claude", Prompts: "6", Since: strconv.FormatInt(now.Unix()+9, 10)}, nil
	}
	failEsc = true
	if _, err := StopHandoffWithRequestID(c, sock, "req-first", "", "/stop", now.Add(9*time.Second)); !errors.Is(err, ErrStopDelivery) {
		t.Fatalf("req-first on h3 err = %v, want ErrStopDelivery", err)
	}
	// Second bare request also selects pending h3 and fails -> MUST record "req-second" on h3!
	if _, err := StopHandoffWithRequestID(c, sock, "req-second", "", "/stop", now.Add(10*time.Second)); !errors.Is(err, ErrStopDelivery) {
		t.Fatalf("req-second on h3 err = %v, want ErrStopDelivery", err)
	}
	// Now a newer handoff h4 arrives!
	h4, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "four", Go: "four", Session: "$2-100", BossPrompts: intPtr(7), At: now.Add(11 * time.Second).Unix()})
	// Retry "req-second" once Escape recovers -> MUST still target h3 and NEVER touch h4!
	failEsc = false
	resSecond, err := StopHandoffWithRequestID(c, sock, "req-second", "", "/stop", now.Add(12*time.Second))
	if err != nil || resSecond.Handoff.ID != h3.ID || resSecond.CancelState != CancelConfirmed {
		t.Fatalf("retried req-second = %+v, %v; want confirmed on %s (NOT %s)", resSecond, err, h3.ID, h4.ID)
	}
	recent, _ := s.RecentNoCard(5)
	if len(recent) == 0 || recent[0].ID != h4.ID || recent[0].FalseStart {
		t.Fatalf("newer handoff %s was wrongly stopped by retried req-second: %+v", h4.ID, recent[0])
	}
}

func TestStopHandoffAndHookStopSafety(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-400/default"
	s, err := OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	h, err := s.AddRecord(Handoff{
		Kind: Command, Boss: "boss-dev", Line: "parallel work", Go: "parallel",
		Source: SourcePage, Session: "$2-100", BossPrompts: intPtr(2), At: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}

	activeOpt := h.ID + ":3"
	workerOpt := h.ID
	var sentEsc []string
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			fmtStr := args[len(args)-1]
			target := ""
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-t" {
					target = args[i+1]
				}
			}
			switch {
			case fmtStr == "#{socket_path}":
				return sock, nil
			case fmtStr == "#{"+OptActiveHandoff+"}":
				return activeOpt, nil
			case fmtStr == "#{"+OptWorkerHandoff+"}":
				return workerOpt, nil
			case strings.Contains(fmtStr, "#{@agent_prompts}"):
				vals := map[string]string{
					"#{pane_current_command}": "claude",
					"#{@agent_state}":         "working",
					"#{@agent_cmd}":           "claude",
					"#{@agent_prompts}":       "3",
					"#{@agent_waiting_for}":   "",
					"#{@agent_since}":         strconv.FormatInt(now.Unix()+1, 10),
					"#{@agent_session}":       "boss-conv-1",
					"#{@agent_active}":        "",
				}
				var row []string
				for _, f := range strings.Split(fmtStr, tmux.Sep) {
					row = append(row, vals[f])
				}
				return tmux.FormatRow(row[:len(row)-1]...), nil
			case strings.Contains(fmtStr, "#{session_id}-#{session_created}"):
				if strings.Contains(target, "boss-dev") {
					return "$2-100", nil
				}
				return "$1-100", nil
			case strings.Contains(fmtStr, "#{session_id}") && strings.Contains(fmtStr, "#{socket_path}"):
				if target == "%1" {
					return tmux.FormatRow("$1", "100", "manager", "1", "", sock), nil
				}
				return tmux.FormatRow("$2", "100", "boss-dev", "1", "", sock), nil
			case fmtStr == "#{@dev_boss_pane}":
				return "coordinator", nil
			case fmtStr == "#{session_name}":
				if target == "%2" {
					return "boss-dev", nil
				}
				return "manager", nil
			case fmtStr == "#{@dev_started_by}":
				return "boss-dev", nil
			default:
				return "", nil
			}
		case "list-panes":
			fmtStr := args[len(args)-1]
			mk := func(m map[string]string) string {
				var row []string
				for _, f := range strings.Split(fmtStr, tmux.Sep) {
					row = append(row, m[f])
				}
				return tmux.FormatRow(row[:len(row)-1]...)
			}
			rMgr := mk(map[string]string{
				"#{pane_id}": "%1", "#{session_name}": "manager", "#{session_id}": "$1", "#{session_created}": "100",
				"#{window_index}": "1", "#{pane_current_command}": "claude", "#{@agent_cmd}": "claude", "#{@agent_state}": "idle", "#{@dev_herd}": "1",
			})
			rBoss := mk(map[string]string{
				"#{pane_id}": "%2", "#{session_name}": "boss-dev", "#{session_id}": "$2", "#{session_created}": "100",
				"#{window_index}": "1", "#{pane_current_command}": "claude", "#{@agent_cmd}": "claude", "#{@agent_state}": "working", "#{@dev_herd}": "1",
			})
			rWorker := mk(map[string]string{
				"#{pane_id}": "%3", "#{session_name}": "w-fix", "#{session_id}": "$3", "#{session_created}": strconv.FormatInt(now.Unix()+1, 10),
				"#{window_index}": "1", "#{pane_current_command}": "claude", "#{@agent_cmd}": "claude", "#{@agent_state}": "working", "#{@dev_started_by}": "boss-dev",
			})
			return rMgr + rBoss + rWorker, nil
		case "send-keys":
			if slices.Contains(args, "Escape") {
				for i := 0; i < len(args)-1; i++ {
					if args[i] == "-t" {
						sentEsc = append(sentEsc, args[i+1])
					}
				}
			}
			return "", nil
		}
		return "", nil
	})

	// m1910 stop safety in UserPromptSubmit hook: ordinary sentences containing "stop", "anuluj", "cofnij" NEVER stop!
	for _, msg := range []string{"stop", "anuluj", "cofnij", "Don't stop the build", "Nie anuluj tego PR", "Cofnijmy tamten commit"} {
		payload, _ := json.Marshal(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": msg, "session_id": "s1"})
		if _, _, err := BossHook(c, "%1", payload, nil); err != nil {
			t.Fatalf("BossHook(%q): %v", msg, err)
		}
	}
	if len(sentEsc) != 0 {
		t.Fatalf("ordinary sentences triggered Escape on panes %v!", sentEsc)
	}
	hs, err := s.RecentNoCard(5)
	if err != nil || len(hs) != 1 || hs[0].FalseStart {
		t.Fatalf("ordinary sentences mutated handoff state: %+v, %v", hs, err)
	}

	// Explicit /stop H1 in UserPromptSubmit hook stops H1, interrupts tagged worker %3 and active boss %2!
	payload, _ := json.Marshal(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "/stop " + h.ID, "session_id": "s1"})
	out, _, err := BossHook(c, "%1", payload, nil)
	if err != nil {
		t.Fatalf("BossHook(/stop): %v", err)
	}
	if !strings.Contains(out, "[dev stop]") || !strings.Contains(out, "#H1") {
		t.Errorf("BossHook(/stop) output = %q, want [dev stop] and #H1", out)
	}
	if !slices.Contains(sentEsc, "%2") || !slices.Contains(sentEsc, "%3") {
		t.Errorf("sentEsc = %v, want boss %%2 and tagged worker %%3 interrupted", sentEsc)
	}
	hs, _ = s.RecentNoCard(5)
	if len(hs) != 1 || !hs[0].FalseStart || hs[0].StoppedBy != "/stop" || hs[0].CancelState != CancelConfirmed {
		t.Fatalf("handoff after /stop = %+v, want FalseStart=true StoppedBy=/stop CancelState=confirmed", hs)
	}

	// Also verify AgyBossHook PreInvocation stop safety (m1910): ordinary sentences never stop; explicit "/stop H2" stops cleanly.
	h2, err := s.AddRecord(Handoff{
		Kind: TypedGo, Boss: "boss-dev", Line: "agy stop test", Go: "go",
		Source: SourceTyped, Session: "$2-100", BossPrompts: intPtr(2), At: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	activeOpt = h2.ID + ":3"
	workerOpt = ""
	sentEsc = nil
	for _, msg := range []string{"stop", "anuluj", "cofnij", "Don't stop the server"} {
		ev, _ := json.Marshal(map[string]any{"hookEventName": "PreInvocation", "invocationNum": 0, "lastUserInput": msg, "conversationId": ""})
		if _, _, err := AgyBossHook(c, "%1", ev, nil); err != nil {
			t.Fatalf("AgyBossHook(%q): %v", msg, err)
		}
	}
	if len(sentEsc) != 0 {
		t.Fatalf("AgyBossHook ordinary sentences triggered Escape: %v", sentEsc)
	}
	evStop, _ := json.Marshal(map[string]any{"hookEventName": "PreInvocation", "invocationNum": 0, "lastUserInput": "/stop " + h2.ID, "conversationId": ""})
	agyOut, _, err := AgyBossHook(c, "%1", evStop, nil)
	if err != nil {
		t.Fatalf("AgyBossHook(/stop): %v", err)
	}
	if !strings.Contains(agyOut, "[dev stop]") || !strings.Contains(agyOut, "#"+h2.ID) {
		t.Errorf("AgyBossHook(/stop) output = %q, want [dev stop] and #%s", agyOut, h2.ID)
	}
	if !slices.Contains(sentEsc, "%2") {
		t.Errorf("AgyBossHook(/stop) sentEsc = %v, want boss %%2 interrupted", sentEsc)
	}
}

func placeQueuedHandoff(t *testing.T, r *sureRig, key, id string) {
	t.Helper()
	n := Note{Key: key, HandoffID: id, Kind: Message, Worker: Manager, Text: "handoff " + id}
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" {
			format := args[len(args)-1]
			switch {
			case strings.Contains(format, "@dev_resume_at"):
				return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
			case strings.Contains(format, "@agent_socket"):
				return tmux.FormatRow("", ""), nil
			case strings.Contains(format, "@agent_state"):
				return tmux.FormatRow("working", "1", "claude", "", "", "", "1700000000", ""), nil
			}
		}
		return r.c.Run(args...)
	})
	// On the rig's clock: a note stamped a wall-clock second after r.now is not due at r.now plus the collect window.
	clk := control.Clock{Now: func() time.Time { return r.now }, Sleep: func(time.Duration) {}}
	if f, err := r.boss.Place(c, clk, n); err != nil || !f.Queued || f.Waits == "" || f.Waits == keptForNext {
		t.Fatalf("Place(%s) = %+v, %v", id, f, err)
	}
}

func TestStopHandoffAfterPendingTransfer(t *testing.T) {
	for _, stage := range []string{"queued", "held", "in flight", "received"} {
		t.Run(stage, func(t *testing.T) {
			r := newSureRig(t, agent.Claude)
			sock := r.boss.socket
			store, err := OpenHandoffs(sock)
			r.must(err)
			h, err := store.AddRecord(Handoff{
				Kind: TypedGo, Boss: r.boss.Name, Session: r.boss.Box.session, Line: "ship it",
				Delivery: "message", MessageID: "handoff:H1", At: r.now.Unix(),
			})
			r.must(err)
			placeQueuedHandoff(t, r, h.MessageID, h.ID)
			old := r.boss.Box
			r.restart()
			r.must(r.boss.pull(r.now))
			if queued, err := old.HasPendingNote(h.ID); err != nil || !queued || len(r.state().Notes) != 1 {
				t.Fatalf("expected a stale copy and a transferred note: %v, %v", queued, err)
			}
			switch stage {
			case "queued":
				placeQueuedHandoff(t, r, "m10", "H10")
			case "in flight":
				_, err := r.boss.Box.TakeForPaste(r.now.Add(2*time.Minute), false)
				r.must(err)
			case "held", "received":
				bt, err := r.boss.Box.Take()
				r.must(err)
				if stage == "received" {
					r.must(r.boss.Box.got(bt.id))
					r.must(r.boss.pull(r.now))
				}
			}
			c := tmux.NewFake(func(args []string) (string, error) {
				if args[0] == "display-message" {
					return r.boss.Box.session, nil
				}
				return "", errors.New("unexpected tmux call")
			})
			wantQueued := stage == "queued"
			wantTaken := stage == "held" || stage == "in flight"
			wantStoppable := wantQueued || wantTaken
			pending, err := readPending(r.path)
			r.must(err)
			if wantQueued {
				if len(pending) != 2 || pending[0].HandoffID != h.ID || pending[1].HandoffID != "H10" {
					t.Fatalf("unexpected pending records: %+v", pending)
				}
				pending = pending[1:]
			} else if wantTaken {
				pending = nil
			}
			if got := StoppableHandoffs(c, sock, []Handoff{h})[h.ID]; got != wantStoppable {
				t.Errorf("stoppable = %v, want %v", got, wantStoppable)
			}
			res, err := StopHandoff(c, sock, h.ID, "/stop", r.now)
			r.must(err)
			if res.CancelledQueued != wantQueued || (res.CancelState == CancelConfirmed) != wantQueued {
				t.Errorf("stop = %s, queued = %v, want %v", res.Message, res.CancelledQueued, wantQueued)
			}
			if wantTaken && (res.CancelState != CancelUnverified || !res.NoteSent) {
				t.Errorf("taken stop = %+v, want CancelUnverified + NoteSent=true", res)
			}
			if got, err := readPending(r.path); err != nil || !slices.Equal(got, pending) {
				t.Errorf("pending after stop = %+v, %v, want %+v", got, err, pending)
			}
			r.must(r.boss.pull(r.now))
			s := r.state()
			if wantQueued && (len(s.Notes) != 1 || s.Notes[0].HandoffID != "H10") {
				t.Errorf("remaining queue = %+v, want only H10", s.Notes)
			}
			if wantTaken && (len(s.Notes) != 1 || s.Notes[0].Key != "stop:"+h.ID) {
				t.Errorf("taken stop queue = %+v, want stop note only", s.Notes)
			}
			if !wantQueued && !wantTaken && len(s.Notes) != 0 {
				t.Errorf("unexpected redelivery: %+v", s.Notes)
			}
			if stage == "held" && (s.Held == nil || len(s.Held.Notes) != 1 || s.Held.Notes[0].HandoffID != h.ID || !s.Held.Notes[0].Gone) {
				t.Errorf("held batch not marked Gone: %+v", s.Held)
			}
			if stage == "in flight" && (s.InFlight == nil || len(s.InFlight.Notes) != 1 || s.InFlight.Notes[0].HandoffID != h.ID || !s.InFlight.Notes[0].Gone) {
				t.Errorf("in-flight batch not marked Gone: %+v", s.InFlight)
			}
		})
	}
}

func TestStoppableHandoffs(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	sock, now := r.boss.socket, r.now

	placeQueuedHandoff(t, r, "m1", "H1")
	oldSession := r.boss.Box.session
	r.restart()
	placeQueuedHandoff(t, r, "m2", "H2")

	c := tmux.NewFake(func(args []string) (string, error) {
		if len(args) >= 4 && args[0] == "display-message" && args[1] == "-p" && args[2] == "-t" {
			switch args[3] {
			case tmux.SessionTarget(r.boss.Name):
				return r.boss.Box.session + "\n", nil
			case tmux.SessionTarget("boss-active"):
				return "$3-100\n", nil
			case tmux.SessionTarget("boss-idle"):
				return "$4-100\n", nil
			case tmux.SessionTarget("boss-worker"):
				return "$5-100\n", nil
			}
		}
		return "", errors.New("can't find session")
	})

	origResolve, origStatus, origActive, origList, origStartedBy, origWorker := stopResolve, stopReadStatus, stopReadActiveHandoffs, stopList, stopStartedBy, stopReadWorkerHandoffs
	t.Cleanup(func() {
		stopResolve, stopReadStatus, stopReadActiveHandoffs, stopList, stopStartedBy, stopReadWorkerHandoffs = origResolve, origStatus, origActive, origList, origStartedBy, origWorker
	})
	stopResolve = func(_ *tmux.Client, name string) (control.Agent, error) {
		switch name {
		case "boss-active":
			return control.Agent{Session: name, Pane: "%3"}, nil
		case "boss-idle":
			return control.Agent{Session: name, Pane: "%4"}, nil
		case "boss-worker":
			return control.Agent{Session: name, Pane: "%5"}, nil
		default:
			return control.Agent{}, errors.New("no agent")
		}
	}
	stopReadStatus = func(_ *tmux.Client, pane string) (control.Status, error) {
		switch pane {
		case "%3":
			return control.Status{Command: "claude", State: agent.Working, StateCmd: "claude", Session: "conv-3", Prompts: "6"}, nil
		case "%4":
			return control.Status{Command: "claude", State: agent.Idle, StateCmd: "claude", Session: "conv-4", Prompts: "9"}, nil
		case "%5":
			return control.Status{Command: "claude", State: agent.Idle, StateCmd: "claude", Session: "conv-5", Prompts: "10"}, nil
		default:
			return control.Status{}, errors.New("no pane")
		}
	}
	stopReadActiveHandoffs = func(_ *tmux.Client, pane string) ([]string, int, bool) {
		if pane == "%3" {
			return []string{"H3"}, 6, true
		}
		return nil, 0, false
	}
	stopList = func(_ *tmux.Client) ([]control.Agent, error) {
		return []control.Agent{
			{Session: "w-live", Pane: "%51", State: agent.Working},
			{Session: "w-idle", Pane: "%52", State: agent.Idle},
		}, nil
	}
	stopStartedBy = func(_ *tmux.Client, agents []control.Agent, pane string) ([]control.Agent, error) {
		if pane == "%5" {
			return agents, nil
		}
		return nil, nil
	}
	stopReadWorkerHandoffs = func(_ *tmux.Client, session string) ([]string, error) {
		switch session {
		case "w-live":
			return []string{"H6"}, nil
		case "w-idle":
			return []string{"H7"}, nil
		default:
			return nil, nil
		}
	}

	hs := []Handoff{
		{ID: "", Kind: TypedGo, Boss: "boss-active", Line: "pre-v0.126 legacy", Session: "$3-100", At: now.Unix()},
		{ID: "H1", Kind: TypedGo, Boss: r.boss.Name, Line: "transferred queue", Session: oldSession, Delivery: "message", MessageID: "m1", At: now.Unix()},
		{ID: "H2", Kind: TypedGo, Boss: r.boss.Name, Line: "queued live", Session: r.boss.Box.session, Delivery: "message", MessageID: "m2", At: now.Unix()},
		{ID: "H3", Kind: TypedGo, Boss: "boss-active", Line: "active boss turn", Session: "$3-100", BossConv: "conv-3", At: now.Unix()},
		{ID: "H4", Kind: TypedGo, Boss: "boss-active", Line: "wrong conv", Session: "$3-100", BossConv: "conv-old", At: now.Unix()},
		{ID: "H5", Kind: TypedGo, Boss: "boss-idle", Line: "completed turn", Session: "$4-100", BossConv: "conv-4", At: now.Unix()},
		{ID: "H6", Kind: Command, Boss: "boss-worker", Line: "working child worker", Session: "$5-100", BossConv: "conv-5", At: now.Unix()},
		{ID: "H7", Kind: Command, Boss: "boss-worker", Line: "idle child worker", Session: "$5-100", BossConv: "conv-5", At: now.Unix()},
		{ID: "H8", Kind: TypedGo, Boss: "boss-idle", Line: "retryable requested", FalseStart: true, CancelState: CancelRequested, At: now.Unix()},
		{ID: "H9", Kind: TypedGo, Boss: "boss-idle", Line: "confirmed stop", FalseStart: true, CancelState: CancelConfirmed, At: now.Unix()},
		{ID: "H10", Kind: TypedGo, Boss: "boss-idle", Line: "inactive stop", FalseStart: true, CancelState: CancelInactive, At: now.Unix()},
		{ID: "H11", Kind: TypedGo, Boss: "boss-idle", Line: "unverified stop", FalseStart: true, CancelState: CancelUnverified, At: now.Unix()},
	}

	got := StoppableHandoffs(c, sock, hs)
	wantTrue := []string{"H1", "H2", "H3", "H6", "H8"}
	wantFalse := []string{"", "H4", "H5", "H7", "H9", "H10", "H11"}
	for _, id := range wantTrue {
		if !got[id] {
			t.Errorf("StoppableHandoffs[%q] = false, want true", id)
		}
	}
	for _, id := range wantFalse {
		if got[id] {
			t.Errorf("StoppableHandoffs[%q] = true, want false", id)
		}
	}
}

func TestBareStopSkipsIDLessPreV0126(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-777-idless/default"
	now := time.Unix(1700002000, 0)
	s, err := OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	// Write a pre-v0.126.0 ID-less TypedGo record directly as older dev versions did.
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(s.path, []Handoff{
		{ID: "", Kind: TypedGo, Boss: "boss-dev", Line: "legacy no id", At: now.Unix()},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := StopHandoff(nil, sock, "", "page", now.Add(time.Second)); err == nil {
		t.Fatal("bare /stop on ID-less-only store succeeded, want error")
	}

	// Add a valid H1 before a newer legacy ID-less record; bare /stop must pick H1 and ignore the ID-less record.
	if err := writeJSON(s.path, []Handoff{
		{ID: "H1", Kind: TypedGo, Boss: "boss-dev", Line: "valid handoff", At: now.Unix()},
		{ID: "", Kind: Command, Boss: "boss-dev", Line: "legacy no id after", At: now.Add(time.Second).Unix()},
	}); err != nil {
		t.Fatal(err)
	}
	res, err := StopHandoff(nil, sock, "", "page", now.Add(2*time.Second))
	if err != nil || res.Handoff.ID != "H1" {
		t.Fatalf("bare /stop = %+v, %v; want H1 (skipping ID-less record)", res, err)
	}
}

func TestRateNoCard(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CLAUDECODE", "")
	t.Setenv("DEV_AGENT", "")
	t.Setenv("OPENBOT_AGENT_PROCESS", "")
	t.Setenv("DEV_BOT_PROCESS", "")
	sock := "/tmp/tmux-676-rate/default"
	now := time.Unix(1700003000, 0)
	s, err := OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "run tests", Go: "go", Source: SourcePage, At: now.Unix()})
	if err != nil {
		t.Fatal(err)
	}

	// Non-user actor refused.
	if _, err := s.RateNoCard(h.ID, RatingAgree, "", "manager", "page", "Mac", now); !errors.Is(err, ErrRatingUserOnly) {
		t.Fatalf("non-user rate err = %v, want ErrRatingUserOnly", err)
	}
	// Page rating without authenticated device refused.
	if _, err := s.RateNoCard(h.ID, RatingAgree, "", "user", "page", "", now); !errors.Is(err, ErrRatingUserOnly) {
		t.Fatalf("page rate without device err = %v, want ErrRatingUserOnly", err)
	}
	// Agent callers refused for BOTH cli and page via.
	for _, env := range []struct{ k, v string }{{"CLAUDECODE", "1"}, {"DEV_AGENT", "codex"}, {"OPENBOT_AGENT_PROCESS", "1"}, {"DEV_BOT_PROCESS", "1"}} {
		t.Setenv(env.k, env.v)
		if _, err := s.RateNoCard(h.ID, RatingAgree, "", "user", "cli", "", now); !errors.Is(err, ErrRatingUserOnly) {
			t.Fatalf("agent CLI (%s) rate err = %v, want ErrRatingUserOnly", env.k, err)
		}
		if _, err := s.RateNoCard(h.ID, RatingAgree, "", "user", "page", "Mac", now); !errors.Is(err, ErrRatingUserOnly) {
			t.Fatalf("agent page (%s) rate err = %v, want ErrRatingUserOnly", env.k, err)
		}
		t.Setenv(env.k, "")
	}

	// Invalid inputs refused.
	if _, err := s.RateNoCard("", RatingAgree, "", "user", "page", "Mac", now); !errors.Is(err, ErrRatingInvalid) {
		t.Fatalf("empty id err = %v, want ErrRatingInvalid", err)
	}
	if _, err := s.RateNoCard(h.ID, "maybe", "", "user", "page", "Mac", now); !errors.Is(err, ErrRatingInvalid) {
		t.Fatalf("bad verdict err = %v, want ErrRatingInvalid", err)
	}
	if _, err := s.RateNoCard(h.ID, RatingAgree, "not allowed", "user", "page", "Mac", now); !errors.Is(err, ErrRatingInvalid) {
		t.Fatalf("why_not on agree err = %v, want ErrRatingInvalid", err)
	}
	if _, err := s.RateNoCard(h.ID, RatingDisagree, strings.Repeat("x", MaxRatingWhyNot+1), "user", "page", "Mac", now); !errors.Is(err, ErrRatingInvalid) {
		t.Fatalf("long why_not err = %v, want ErrRatingInvalid", err)
	}
	if _, err := s.RateNoCard("H99", RatingAgree, "", "user", "page", "Mac", now); !errors.Is(err, ErrHandoffNotFound) {
		t.Fatalf("unknown id err = %v, want ErrHandoffNotFound", err)
	}

	// Positive rating persists cleanly and does not flip FalseStart or policy.
	rated, err := s.RateNoCard(h.ID, RatingAgree, "", "user", "page", "Chrome on Mac", now.Add(5*time.Second))
	if err != nil {
		t.Fatalf("RateNoCard agree: %v", err)
	}
	if rated.Rating == nil || rated.Rating.Verdict != RatingAgree || rated.Rating.Actor != "user" || rated.Rating.Via != "page" || rated.Rating.Device != "Chrome on Mac" {
		t.Fatalf("rated.Rating = %+v", rated.Rating)
	}
	if rated.FalseStart || len(rated.Ratings) != 1 {
		t.Fatalf("unexpected FalseStart=%v or Ratings=%d", rated.FalseStart, len(rated.Ratings))
	}

	// Identical repeat is idempotent (no duplicate history entry).
	again, err := s.RateNoCard(h.ID, RatingAgree, "", "user", "page", "Chrome on Mac", now.Add(10*time.Second))
	if err != nil || len(again.Ratings) != 1 || again.Rating.At != rated.Rating.At {
		t.Fatalf("idempotent repeat = %+v, %v", again, err)
	}

	// Changing verdict appends to Ratings and updates Rating to the latest (R2 semantics).
	changed, err := s.RateNoCard(h.ID, RatingDisagree, "wolałem kartę", "user", "page", "iPhone", now.Add(20*time.Second))
	if err != nil {
		t.Fatalf("RateNoCard disagree: %v", err)
	}
	if changed.Rating == nil || changed.Rating.Verdict != RatingDisagree || changed.Rating.WhyNot != "wolałem kartę" || len(changed.Ratings) != 2 {
		t.Fatalf("changed = %+v", changed)
	}
	hs, err := s.RecentNoCard(5)
	if err != nil || len(hs) != 1 || hs[0].Rating == nil || hs[0].Rating.Verdict != RatingDisagree {
		t.Fatalf("persisted handoffs = %+v, %v", hs, err)
	}
}

func TestStoppableHandoffsRecoversUnverifiedWhenLive(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-unverified-recover/default"
	now := time.Unix(1700004000, 0)

	origResolve := stopResolve
	origStatus := stopReadStatus
	origActive := stopReadActiveHandoffs
	origList := stopList
	defer func() {
		stopResolve = origResolve
		stopReadStatus = origStatus
		stopReadActiveHandoffs = origActive
		stopList = origList
	}()

	c := tmux.NewFake(func(args []string) (string, error) {
		if len(args) >= 4 && args[0] == "display-message" && args[3] == tmux.SessionTarget("boss-live") {
			return "$10-1000\n", nil
		}
		if len(args) >= 4 && args[0] == "display-message" && args[3] == tmux.SessionTarget("boss-idle") {
			return "$11-1000\n", nil
		}
		return "", errors.New("no session")
	})

	statusFailed := true
	stopResolve = func(_ *tmux.Client, target string) (control.Agent, error) {
		switch target {
		case "boss-live":
			return control.Agent{Session: "boss-live", Pane: "%10", State: agent.Working}, nil
		case "boss-idle":
			return control.Agent{Session: "boss-idle", Pane: "%11", State: agent.Idle}, nil
		}
		return control.Agent{}, errors.New("not found")
	}
	stopReadStatus = func(_ *tmux.Client, pane string) (control.Status, error) {
		if statusFailed {
			return control.Status{}, errors.New("transient tmux error")
		}
		if pane == "%10" {
			return control.Status{Command: "claude", State: agent.Working, StateCmd: "claude", Session: "conv-live", Prompts: "3"}, nil
		}
		return control.Status{Command: "claude", State: agent.Idle, StateCmd: "claude", Session: "conv-idle", Prompts: "3"}, nil
	}
	stopReadActiveHandoffs = func(_ *tmux.Client, pane string) ([]string, int, bool) {
		if pane == "%10" {
			return []string{"H20"}, 3, true
		}
		return nil, 0, false
	}
	stopList = func(_ *tmux.Client) ([]control.Agent, error) { return nil, nil }

	hs := []Handoff{
		{ID: "H20", Kind: TypedGo, Boss: "boss-live", Session: "$10-1000", BossConv: "conv-live", Line: "live unverified", FalseStart: true, CancelState: CancelUnverified, At: now.Unix()},
		{ID: "H21", Kind: TypedGo, Boss: "boss-idle", Session: "$11-1000", BossConv: "conv-idle", Line: "idle unverified", FalseStart: true, CancelState: CancelUnverified, At: now.Unix()},
	}

	// While tmux status read is failing, neither unverified handoff can be proven live.
	gotFail := StoppableHandoffs(c, sock, hs)
	if gotFail["H20"] || gotFail["H21"] {
		t.Fatalf("during transient failure: got=%v, want H20=false H21=false", gotFail)
	}

	// After tmux recovers, live H20 regains stoppable=true while idle H21 stays false.
	statusFailed = false
	gotRecovered := StoppableHandoffs(c, sock, hs)
	if !gotRecovered["H20"] {
		t.Fatalf("after tmux recovery: H20 stoppable = false, want true")
	}
	if gotRecovered["H21"] {
		t.Fatalf("after tmux recovery: idle H21 stoppable = true, want false")
	}
}

func TestRecentNoCardPage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-recent-page/default"
	now := time.Unix(1700005000, 0)
	s, err := OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		if _, err := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "work", Go: "go", At: now.Add(time.Duration(i) * time.Second).Unix()}); err != nil {
			t.Fatal(err)
		}
	}
	// Pending and gated records are excluded from total.
	if _, err := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "pending", Pending: true, At: now.Add(10 * time.Second).Unix()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddRecord(Handoff{Kind: KindWork, Boss: "boss-dev", Line: "gated", At: now.Add(11 * time.Second).Unix()}); err != nil {
		t.Fatal(err)
	}

	page, total, err := s.RecentNoCardPage(2)
	if err != nil || total != 5 || len(page) != 2 || page[0].ID != "H5" || page[1].ID != "H4" {
		t.Fatalf("RecentNoCardPage(2) = len %d total %d ids [%s,%s], err=%v", len(page), total, page[0].ID, page[1].ID, err)
	}
	all, totalAll, err := s.RecentNoCardPage(0)
	if err != nil || totalAll != 5 || len(all) != 5 || all[4].ID != "H1" {
		t.Fatalf("RecentNoCardPage(0) = len %d total %d, err=%v", len(all), totalAll, err)
	}
}
