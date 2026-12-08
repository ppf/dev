package inbox

import (
	"encoding/json"
	"errors"
	"os"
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
	sock := "/tmp/tmux-200/default"
	now := time.Unix(1700000000, 0)
	dev := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true, BeforeOffset: int64Ptr(100)}

	// Authenticated /manager page send succeeds once, supports canonical CRLF->LF, allows same UUID for a second boss
	// (--command), and refuses replay on a new UUID.
	if _, _, err := BeginUserSendWithDevice(sock, "m1", "conv-1", "zrób PR\r\n", "page", dev, now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "m1", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	rec, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "zrób PR", CleanedText: "zrób PR",
		BaseUUID: "u1", ClaimKey: "u1 boss-a", MsgAt: now.Add(2 * time.Second),
		Offset: 150, PrevHumanOffset: 50,
	})
	if err != nil || rec == nil || rec.ClientMsgID != "m1" {
		t.Fatalf("first claim = %+v, %v", rec, err)
	}
	// Blocker 2: second boss in same batch shares u1 via its own ClaimKey; even if a newer identical page send exists,
	// Pass 1 keeps u1 strictly bound to m1 (never shadowed by m1-newer).
	devNewer := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true, BeforeOffset: int64Ptr(300)}
	if _, _, err := BeginUserSendWithDevice(sock, "m1-newer", "conv-1", "zrób PR", "page", devNewer, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "m1-newer", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	rec2, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "zrób PR", CleanedText: "zrób PR",
		BaseUUID: "u1", ClaimKey: "u1 boss-b", MsgAt: now.Add(3 * time.Second),
		Offset: 150, PrevHumanOffset: 50,
	})
	if err != nil || rec2 == nil || rec2.ClientMsgID != "m1" {
		t.Fatalf("second boss same UUID = %+v, %v; want bound to m1", rec2, err)
	}
	// Blocker 2: boss-a fails before delivery and unclaims "u1 boss-a"; m1 MUST stay bound because "u1 boss-b" is still active!
	if err := UnclaimPageUserSend(sock, "m1", "u1", "u1 boss-a"); err != nil {
		t.Fatal(err)
	}
	// Trying to replay m1 on a different transcript UUID u2 at an offset bound to m1 MUST still be refused!
	if _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "zrób PR", CleanedText: "zrób PR",
		BaseUUID: "u2", ClaimKey: "u2", MsgAt: now.Add(4 * time.Second),
		Offset: 150, PrevHumanOffset: 50,
	}); err == nil || !strings.Contains(err.Error(), "replay refused") {
		t.Fatalf("replay while boss-b still holds binding err = %v, want replay refused", err)
	}
	// Only after boss-b ALSO unclaims is ClaimedUUID cleared.
	if err := UnclaimPageUserSend(sock, "m1", "u1", "u1 boss-b"); err != nil {
		t.Fatal(err)
	}
	if rec3, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "zrób PR", CleanedText: "zrób PR",
		BaseUUID: "u2", ClaimKey: "u2", MsgAt: now.Add(5 * time.Second),
		Offset: 150, PrevHumanOffset: 50,
	}); err != nil || rec3 == nil || rec3.ClientMsgID != "m1" {
		t.Fatalf("after full unclaim = %+v, %v", rec3, err)
	}

	// Blocker 1: offset-bound page send whose text changed fails closed (never falls through to SourceTyped).
	devChanged := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true, BeforeOffset: int64Ptr(400)}
	if _, _, err := BeginUserSendWithDevice(sock, "m-changed", "conv-1", "zrób PR", "page", devChanged, now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "m-changed", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	if _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "zrób   PR", CleanedText: "zrób PR",
		BaseUUID: "u3", ClaimKey: "u3", MsgAt: now.Add(6 * time.Second),
		Offset: 450, PrevHumanOffset: 350,
	}); err == nil || !strings.Contains(err.Error(), "text changed") {
		t.Fatalf("changed text err = %v, want text changed", err)
	}

	// Blocker 1: stale page send (beyond PageSendMaxSkew) FAILS CLOSED instead of falling through to terminal provenance!
	devStale := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true}
	if _, _, err := BeginUserSendWithDevice(sock, "m-stale", "conv-1", "stale order", "page", devStale, now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "m-stale", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	if _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "stale order", CleanedText: "stale order",
		BaseUUID: "u4", ClaimKey: "u4", MsgAt: now.Add(PageSendMaxSkew + time.Minute),
		Offset: -1, PrevHumanOffset: -1,
	}); err == nil || !strings.Contains(err.Error(), "delivery window") {
		t.Fatalf("stale page send err = %v, want delivery window refusal (fail closed)", err)
	}

	// Missing manager scope / device ID: refused.
	if _, _, err := BeginUserSend(sock, "m-no-scope", "conv-1", "unscoped order", "page", now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "m-no-scope", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	if _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "unscoped order", CleanedText: "unscoped order",
		BaseUUID: "u5", ClaimKey: "u5", MsgAt: now.Add(time.Second),
		Offset: -1, PrevHumanOffset: -1,
	}); err == nil || !strings.Contains(err.Error(), "manager scope") {
		t.Fatalf("unscoped err = %v, want manager scope refusal", err)
	}

	// Uncertain state: refused.
	devPlain := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true}
	if _, _, err := BeginUserSendWithDevice(sock, "m-uncertain", "conv-1", "uncertain order", "page", devPlain, now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "m-uncertain", UserSendUncertain, false); err != nil {
		t.Fatal(err)
	}
	if _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "uncertain order", CleanedText: "uncertain order",
		BaseUUID: "u6", ClaimKey: "u6", MsgAt: now.Add(time.Second),
		Offset: -1, PrevHumanOffset: -1,
	}); err == nil || !strings.Contains(err.Error(), "uncertain") {
		t.Fatalf("uncertain err = %v, want uncertain refusal", err)
	}

	// Blocker 1: captioned web image — web composer sent path+caption, Claude rewrote path into an image block leaving
	// only caption text in transcript (different text hashes, HasImage=true). MUST FAIL CLOSED (never SourceTyped)!
	devPic := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true, BeforeOffset: int64Ptr(600)}
	if _, _, err := BeginUserSendWithDevice(sock, "m-pic", "conv-1", "fix this /tmp/screen.png", "page", devPic, now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "m-pic", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	if _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "fix this", CleanedText: "fix this",
		BaseUUID: "u7", ClaimKey: "u7", MsgAt: now.Add(time.Second),
		HasImage: true, Offset: 650, PrevHumanOffset: 550,
	}); err == nil || !strings.Contains(err.Error(), "picture") {
		t.Fatalf("captioned web image err = %v, want picture refusal", err)
	}
	// Even without BeforeOffset, HasImage=true with a recorded web picture in this conversation MUST fail closed!
	if _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "fix this", CleanedText: "fix this",
		BaseUUID: "u8", ClaimKey: "u8", MsgAt: now.Add(time.Second),
		HasImage: true, Offset: -1, PrevHumanOffset: -1,
	}); err == nil || !strings.Contains(err.Error(), "picture") {
		t.Fatalf("captioned web image without offset err = %v, want picture refusal", err)
	}

	// Genuine terminal message (no matching page record and no BeforeOffset overlap): returns (nil, nil) -> SourceTyped.
	if recTerm, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "terminal only command", CleanedText: "terminal only command",
		BaseUUID: "u9", ClaimKey: "u9", MsgAt: now.Add(time.Second),
		Offset: 900, PrevHumanOffset: 800,
	}); err != nil || recTerm != nil {
		t.Fatalf("genuine terminal message = %+v, %v; want nil, nil", recTerm, err)
	}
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
	// Mark H1 confirmed so a duplicate stop reports alreadyStopped=true.
	if _, err := s.setCancelState("H1", CancelConfirmed); err != nil {
		t.Fatal(err)
	}
	_, already, fbDup, _, err := s.MarkFalseStart("H1", "/stop", now)
	if err != nil || !already || fbDup {
		t.Fatalf("duplicate stop: already=%v fb=%v err=%v", already, fbDup, err)
	}
	// Stop H2 by ID (adjacent to H1, even though H3 is newer and not stopped): MUST trip 2-consecutive auto-fallback!
	_, _, fb2, pol2, err := s.MarkFalseStart("H2", "/stop", now)
	if err != nil || !fb2 || !pol2.RequireCards || !strings.Contains(pol2.Reason, "2 consecutive") {
		t.Fatalf("after 2 adjacent older false starts [H1(F), H2(F), H3(ok)]: fb=%v pol=%+v err=%v", fb2, pol2, err)
	}

	// Re-enabling selective mode resets the epoch so old false starts don't immediately re-trip.
	polReset, err := s.SetRequireCards(false, "manual", "cli", now)
	if err != nil || polReset.RequireCards || polReset.EpochID != 3 {
		t.Fatalf("reset policy = %+v, %v", polReset, err)
	}

	// 3 non-consecutive false starts within 20 no-card handoffs triggers auto-fallback.
	var ids []string
	for i := range 6 {
		ids = append(ids, addNoCard("batch "+string(rune('a'+i))).ID)
	}
	// Stop #0, #2 (non-consecutive: 2/6 -> no fallback yet), then #4 (3/6 -> triggers auto-fallback!).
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

// Blocker 3: stop cancels queued messages directly, fails closed on missing/unreadable/mismatched sessions,
// never interrupts idle bosses, newer turns, newer handoffs, pre-existing workers, or unknown-state workers.
func TestStopHandoffSafetyAndAttribution(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-401/default"
	now := time.Unix(1700000000, 0)
	s, err := OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: Queued inbox message is removed directly from the boss's inbox (CancelConfirmed, CancelledQueued=true, no Escape).
	bossBox, err := Open(sock, "$2-100")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bossBox.Add(Note{Key: "m42", Kind: Message, Worker: Manager, Text: "m42 from manager: ship it"}, now); err != nil {
		t.Fatal(err)
	}
	hq, err := s.AddRecord(Handoff{
		Kind: TypedGo, Boss: "boss-dev", Line: "ship it", Go: "ship it", Source: SourceTyped,
		Session: "$2-100", Delivery: "message", MessageID: "m42", At: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	resQ, err := StopHandoff(nil, sock, hq.ID, "/stop", now.Add(time.Second))
	if err != nil || resQ.CancelState != CancelConfirmed || !resQ.CancelledQueued || len(resQ.Interrupted) != 0 || resQ.NoteSent {
		t.Fatalf("queued cancel = %+v, %v", resQ, err)
	}
	bt, err := bossBox.Take()
	if err != nil || len(bt.Notes) != 0 {
		t.Fatalf("queued note m42 still in boss inbox after stop: %+v, %v", bt.Notes, err)
	}

	// Save & restore live seams for cases 2-7.
	origSendKeys, origResolve, origList, origStartedBy, origReadStatus, origRecipient :=
		stopSendKeys, stopResolve, stopList, stopStartedBy, stopReadStatus, stopRecipient
	t.Cleanup(func() {
		stopSendKeys, stopResolve, stopList, stopStartedBy, stopReadStatus, stopRecipient =
			origSendKeys, origResolve, origList, origStartedBy, origReadStatus, origRecipient
	})

	var escPanes []string
	var stopStatus control.Status
	var liveWorkers []control.Agent
	workerCreated := map[string]int64{}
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
	stopReadStatus = func(_ *tmux.Client, _ string) (control.Status, error) {
		return stopStatus, nil
	}
	stopList = func(_ *tmux.Client) ([]control.Agent, error) { return liveWorkers, nil }
	stopStartedBy = func(_ *tmux.Client, agents []control.Agent, _ string) ([]control.Agent, error) { return agents, nil }
	stopRecipient = func(_ *tmux.Client, name string) (Boss, error) {
		b, err := Open(sock, sessionOut)
		return Boss{Name: name, Box: b}, err
	}

	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" {
			fmtStr := args[len(args)-1]
			target := ""
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-t" {
					target = args[i+1]
				}
			}
			if fmtStr == "#{session_id}-#{session_created}" {
				return sessionOut, sessionErr
			}
			if fmtStr == "#{session_created}" {
				for name, ts := range workerCreated {
					if strings.Contains(target, name) {
						return strconv.FormatInt(ts, 10), nil
					}
				}
				return "", errors.New("unknown worker")
			}
		}
		return "", nil
	})

	// Reset epoch so multiple subcases don't interfere.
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

	// Case 3: boss moved on to newer prompt turn (Prompts=7 > BossPrompts+1=6) -> CancelInactive, no Escape!
	hOldTurn, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "b", Go: "b", Session: "$2-100", BossPrompts: intPtr(5), At: now.Unix()})
	stopStatus = control.Status{Command: "claude", State: agent.Working, StateCmd: "claude", Prompts: "7", Since: strconv.FormatInt(now.Unix()+10, 10)}
	escPanes = nil
	res, err = StopHandoff(c, sock, hOldTurn.ID, "/stop", now.Add(15*time.Second))
	if err != nil || res.CancelState != CancelInactive || len(escPanes) != 0 {
		t.Fatalf("newer prompt turn = %+v, esc=%v, err=%v; want inactive and no Escape", res, escPanes, err)
	}

	// Case 4: boss is idle (no new working child workers) -> CancelInactive, no Escape!
	hIdle, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "c", Go: "c", Session: "$2-100", BossPrompts: intPtr(5), At: now.Unix()})
	stopStatus = control.Status{Command: "claude", State: agent.Idle, StateCmd: "claude", Prompts: "6", Since: strconv.FormatInt(now.Unix()+5, 10)}
	escPanes = nil
	res, err = StopHandoff(c, sock, hIdle.ID, "/stop", now.Add(10*time.Second))
	if err != nil || res.CancelState != CancelInactive || len(escPanes) != 0 {
		t.Fatalf("idle boss = %+v, esc=%v, err=%v; want inactive and no Escape", res, escPanes, err)
	}

	// Case 5: newer handoff sent to same boss in same session -> CancelUnverified, no Escape!
	hSuperseded, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "old", Go: "old", Session: "$2-100", BossPrompts: intPtr(5), At: now.Unix()})
	_, _ = s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "new", Go: "new", Session: "$2-100", BossPrompts: intPtr(6), At: now.Add(5 * time.Second).Unix()})
	stopStatus = control.Status{Command: "claude", State: agent.Working, StateCmd: "claude", Prompts: "6", Since: strconv.FormatInt(now.Unix()+6, 10)}
	escPanes = nil
	res, err = StopHandoff(c, sock, hSuperseded.ID, "/stop", now.Add(10*time.Second))
	if err != nil || res.CancelState != CancelUnverified || len(escPanes) != 0 {
		t.Fatalf("superseded handoff = %+v, esc=%v, err=%v; want unverified and no Escape", res, escPanes, err)
	}

	// Case 6: confirmed active boss + mixed child workers:
	// - w-old (in ExistingWorkers): MUST NOT be interrupted
	// - w-unknown (State == ""): MUST NOT be interrupted
	// - w-new (Working, created >= h.At, not in ExistingWorkers): MUST be interrupted alongside boss!
	t6 := now.Add(20 * time.Second)
	hActive, _ := s.AddRecord(Handoff{
		Kind: TypedGo, Boss: "boss-dev", Line: "active task", Go: "active",
		Session: "$2-100", BossPrompts: intPtr(8), ExistingWorkers: []string{"w-old"}, At: t6.Unix(),
	})
	stopStatus = control.Status{Command: "claude", State: agent.Working, StateCmd: "claude", Prompts: "9", Since: strconv.FormatInt(t6.Unix()+1, 10)}
	liveWorkers = []control.Agent{
		{Session: "w-old", Pane: "%10", State: agent.Working},
		{Session: "w-unknown", Pane: "%11", State: ""},
		{Session: "w-new", Pane: "%12", State: agent.Working},
	}
	workerCreated = map[string]int64{
		"w-old":     t6.Unix() - 60,
		"w-unknown": t6.Unix() + 2,
		"w-new":     t6.Unix() + 2,
	}
	escPanes = nil
	res, err = StopHandoff(c, sock, hActive.ID, "/stop", t6.Add(5*time.Second))
	if err != nil || res.CancelState != CancelConfirmed || !res.NoteSent {
		t.Fatalf("confirmed active stop = %+v, %v", res, err)
	}
	if !slices.Contains(escPanes, "%2") || !slices.Contains(escPanes, "%12") {
		t.Errorf("escPanes = %v, want boss %%2 and new worker %%12", escPanes)
	}
	if slices.Contains(escPanes, "%10") || slices.Contains(escPanes, "%11") {
		t.Errorf("escPanes = %v, MUST NOT interrupt pre-existing %%10 or unknown-state %%11", escPanes)
	}
}

// Blocker 4: retrying bare /stop with the same request_id never stops a second handoff or double-counts false starts.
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
	if err != nil || res1.Handoff.ID != h2.ID || res1.AlreadyStopped {
		t.Fatalf("first bare /stop = %+v, %v; want %s", res1, err, h2.ID)
	}
	// Retry bare /stop with the SAME request_id -> must return h2 as AlreadyStopped and NEVER touch h1!
	res2, err := StopHandoffWithRequestID(nil, sock, "req-1", "", "/stop", now.Add(3*time.Second))
	if err != nil || res2.Handoff.ID != h2.ID || !res2.AlreadyStopped {
		t.Fatalf("retried bare /stop = %+v, %v; want already stopped %s", res2, err, h2.ID)
	}
	hs, err := s.RecentNoCard(5)
	if err != nil || len(hs) != 2 {
		t.Fatalf("recent = %+v, %v", hs, err)
	}
	// Newest first: hs[0]=H2 (stopped), hs[1]=H1 (MUST remain unstopped!).
	if hs[1].ID != h1.ID || hs[1].FalseStart {
		t.Fatalf("H1 was wrongly stopped by retried bare /stop: %+v", hs[1])
	}
	stats, err := s.Stats(now.Add(4 * time.Second))
	if err != nil || stats.WindowFalseStarts != 1 || stats.RequireCards {
		t.Fatalf("stats after idempotent retry = %+v, %v; want 1 false start and RequireCards=false", stats, err)
	}
	// Reusing req-1 for a different explicit ID returns ErrStopConflict.
	if _, err := StopHandoffWithRequestID(nil, sock, "req-1", h1.ID, "/stop", now.Add(5*time.Second)); !errors.Is(err, ErrStopConflict) {
		t.Fatalf("different target with same req-1 err = %v, want ErrStopConflict", err)
	}
}

// Blocker 5: failed policy write at threshold still enforces RequireCards durably from handoffs.json and does not
// skip live cancellation; failed Escape keeps CancelState="requested", surfaces ErrStopDelivery, and completes on retry
// without stopping another handoff or double-counting.
func TestStopHandoffPartialFailureAndDurablePolicy(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-403/default"
	now := time.Unix(1700000000, 0)
	s, err := OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}

	origSendKeys, origResolve, origList, origStartedBy, origReadStatus, origRecipient :=
		stopSendKeys, stopResolve, stopList, stopStartedBy, stopReadStatus, stopRecipient
	t.Cleanup(func() {
		stopSendKeys, stopResolve, stopList, stopStartedBy, stopReadStatus, stopRecipient =
			origSendKeys, origResolve, origList, origStartedBy, origReadStatus, origRecipient
	})

	failEsc := true
	escCalls := 0
	stopSendKeys = func(_ *tmux.Client, _ string, _ []string) error {
		escCalls++
		if failEsc {
			return errors.New("tmux send-keys transient error")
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
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" && args[len(args)-1] == "#{session_id}-#{session_created}" {
			return "$2-100", nil
		}
		return "", nil
	})

	h1, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "one", Go: "one", Session: "$2-100", BossPrompts: intPtr(1), At: now.Unix()})
	h2, _ := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "two", Go: "two", Session: "$2-100", BossPrompts: intPtr(3), At: now.Add(time.Second).Unix()})

	// First stop H1 cleanly (with failEsc=false).
	failEsc = false
	if _, err := StopHandoff(nil, sock, h1.ID, "/stop", now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Now sabotage policy.json.tmp (make it a directory so writeJSON(policyPath) fails while policy.json stays unwritten!)
	// AND make Escape fail on first try for H2.
	if err := os.MkdirAll(s.policyPath()+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	failEsc = true
	resFail, err := StopHandoffWithRequestID(c, sock, "req-h2", "", "/stop", now.Add(3*time.Second))
	if !errors.Is(err, ErrStopDelivery) {
		t.Fatalf("failed Escape err = %v, want ErrStopDelivery", err)
	}
	if resFail.CancelState != CancelRequested || resFail.Handoff.ID != h2.ID {
		t.Fatalf("failed Escape res = %+v, want CancelRequested on %s", resFail, h2.ID)
	}
	// Confirm policy.json was NOT written on disk, yet EffectivePolicy + Policy + Stats ALL enforce RequireCards=true
	// durably from handoffs.json!
	if _, statErr := os.Stat(s.policyPath()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected policy.json not to be written when .tmp write fails, statErr = %v", statErr)
	}
	effPol, effStats, err := s.EffectivePolicy(now.Add(4 * time.Second))
	if err != nil {
		t.Fatalf("EffectivePolicy: %v", err)
	}
	if !effPol.RequireCards || !effStats.RequireCards || effStats.ConsecutiveFalse != 2 {
		t.Fatalf("durable fallback failed: pol=%+v stats=%+v", effPol, effStats)
	}

	// Retry with same request_id after Escape recovers: completes cancellation of H2 -> CancelConfirmed!
	failEsc = false
	resRetry, err := StopHandoffWithRequestID(c, sock, "req-h2", "", "/stop", now.Add(5*time.Second))
	if err != nil {
		t.Fatalf("retry after recovery failed: %v", err)
	}
	if resRetry.AlreadyStopped || resRetry.CancelState != CancelConfirmed || resRetry.Handoff.ID != h2.ID || !resRetry.NoteSent {
		t.Fatalf("retry result = %+v, want confirmed on %s", resRetry, h2.ID)
	}
	if escCalls != 2 {
		t.Errorf("escCalls = %d, want 2 (1 failed + 1 succeeded)", escCalls)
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
			case fmtStr == "#{session_created}":
				return strconv.FormatInt(now.Unix()+1, 10), nil
			case strings.Contains(fmtStr, "#{@agent_prompts}"):
				// control.ReadStatus on boss pane %2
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

	// Explicit /stop H1 in UserPromptSubmit hook stops H1, interrupts worker %3 and boss %2, and injects [dev stop] context!
	payload, _ := json.Marshal(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "/stop " + h.ID, "session_id": "s1"})
	out, _, err := BossHook(c, "%1", payload, nil)
	if err != nil {
		t.Fatalf("BossHook(/stop): %v", err)
	}
	if !strings.Contains(out, "[dev stop]") || !strings.Contains(out, "#H1") {
		t.Errorf("BossHook(/stop) output = %q, want [dev stop] and #H1", out)
	}
	if !slices.Contains(sentEsc, "%2") || !slices.Contains(sentEsc, "%3") {
		t.Errorf("sentEsc = %v, want boss %%2 and worker %%3 interrupted", sentEsc)
	}
	hs, _ = s.RecentNoCard(5)
	if len(hs) != 1 || !hs[0].FalseStart || hs[0].StoppedBy != "/stop" || hs[0].CancelState != CancelConfirmed {
		t.Fatalf("handoff after /stop = %+v, want FalseStart=true StoppedBy=/stop CancelState=confirmed", hs)
	}

	// Also verify AgyBossHook PreInvocation stop safety (m1910): ordinary sentences with "stop"/"anuluj"/"cofnij"
	// never stop an active handoff on an agy manager, while explicit "/stop H2" stops it cleanly.
	h2, err := s.AddRecord(Handoff{
		Kind: TypedGo, Boss: "boss-dev", Line: "agy stop test", Go: "go",
		Source: SourceTyped, Session: "$2-100", BossPrompts: intPtr(2), At: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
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
