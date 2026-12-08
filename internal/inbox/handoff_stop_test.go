package inbox

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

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

func TestClaimPageUserSendProvenanceAndReplay(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-200/default"
	now := time.Unix(1700000000, 0)
	dev := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true}

	// Authenticated /manager page send succeeds once, allows same UUID for a second boss (--command), refuses replay on a new UUID.
	if _, _, err := BeginUserSendWithDevice(sock, "m1", "conv-1", "zrób PR", "page", dev, now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "m1", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	rec, claimedNow, err := ClaimPageUserSend(sock, "conv-1", "zrób PR", "zrób PR", "u1", now.Add(2*time.Second))
	if err != nil || rec == nil || !claimedNow || rec.ClientMsgID != "m1" {
		t.Fatalf("first claim = %+v, %v, %v", rec, claimedNow, err)
	}
	// Same transcript UUID (batch --command to a second boss): allowed, claimedNow=false.
	rec2, claimedNow2, err := ClaimPageUserSend(sock, "conv-1", "zrób PR", "zrób PR", "u1", now.Add(3*time.Second))
	if err != nil || rec2 == nil || claimedNow2 {
		t.Fatalf("second boss same UUID = %+v, %v, %v", rec2, claimedNow2, err)
	}
	// Replay on a different transcript UUID: refused!
	if _, _, err := ClaimPageUserSend(sock, "conv-1", "zrób PR", "zrób PR", "u2", now.Add(4*time.Second)); err == nil || !strings.Contains(err.Error(), "replay refused") {
		t.Fatalf("replay err = %v, want replay refused", err)
	}
	// Unclaiming releases it again (failed delivery).
	if err := UnclaimPageUserSend(sock, "m1", "u1"); err != nil {
		t.Fatal(err)
	}
	if rec3, claimedNow3, err := ClaimPageUserSend(sock, "conv-1", "zrób PR", "zrób PR", "u2", now.Add(5*time.Second)); err != nil || rec3 == nil || !claimedNow3 {
		t.Fatalf("after unclaim = %+v, %v, %v", rec3, claimedNow3, err)
	}

	// Changed text (only collapsed/normalized match): refused.
	if _, _, err := ClaimPageUserSend(sock, "conv-1", "zrób   PR", "zrób PR", "u3", now.Add(6*time.Second)); err == nil || !strings.Contains(err.Error(), "text changed") {
		t.Fatalf("changed text err = %v, want text changed", err)
	}

	// Same words typed in terminal AFTER PageSendMaxSkew: not matched to old page record (passes as terminal typed).
	if recOld, _, err := ClaimPageUserSend(sock, "conv-1", "zrób PR", "zrób PR", "u4", now.Add(PageSendMaxSkew+time.Minute)); err != nil || recOld != nil {
		t.Fatalf("after skew = %+v, %v; want nil, nil (terminal typed)", recOld, err)
	}

	// Missing manager scope / device ID: refused.
	if _, _, err := BeginUserSend(sock, "m-no-scope", "conv-1", "unscoped order", "page", now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "m-no-scope", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ClaimPageUserSend(sock, "conv-1", "unscoped order", "unscoped order", "u5", now.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "manager scope") {
		t.Fatalf("unscoped err = %v, want manager scope refusal", err)
	}

	// Uncertain state: refused.
	if _, _, err := BeginUserSendWithDevice(sock, "m-uncertain", "conv-1", "uncertain order", "page", dev, now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "m-uncertain", UserSendUncertain, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ClaimPageUserSend(sock, "conv-1", "uncertain order", "uncertain order", "u6", now.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "uncertain") {
		t.Fatalf("uncertain err = %v, want uncertain refusal", err)
	}

	// Web image / picture send (per #652): stays on approval card, refused for no-card hand-on.
	if _, _, err := BeginUserSendWithDevice(sock, "m-pic", "conv-1", "check /tmp/screen.png", "page", dev, now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "m-pic", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ClaimPageUserSend(sock, "conv-1", "check /tmp/screen.png", "check /tmp/screen.png", "u7", now.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "picture") {
		t.Fatalf("picture err = %v, want picture refusal", err)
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

	// 2 consecutive false starts triggers auto-fallback.
	h1 := addNoCard("task 1")
	h2 := addNoCard("task 2")
	if h1.ID != "H1" || h2.ID != "H2" {
		t.Fatalf("ids = %s, %s; want H1, H2", h1.ID, h2.ID)
	}
	_, _, fb1, pol1, err := s.MarkFalseStart("H1", "/stop", now)
	if err != nil || fb1 || pol1.RequireCards {
		t.Fatalf("after 1 false start: fb=%v pol=%+v err=%v", fb1, pol1, err)
	}
	// Idempotent stop on H1 does not double-count.
	_, already, fbDup, _, err := s.MarkFalseStart("H1", "/stop", now)
	if err != nil || !already || fbDup {
		t.Fatalf("duplicate stop: already=%v fb=%v err=%v", already, fbDup, err)
	}
	_, _, fb2, pol2, err := s.MarkFalseStart("H2", "/stop", now)
	if err != nil || !fb2 || !pol2.RequireCards || !strings.Contains(pol2.Reason, "2 consecutive") {
		t.Fatalf("after 2 consecutive false starts: fb=%v pol=%+v err=%v", fb2, pol2, err)
	}

	// Re-enabling selective mode resets the epoch so old false starts don't immediately re-trip.
	polReset, err := s.SetRequireCards(false, "manual", "cli", now)
	if err != nil || polReset.RequireCards || polReset.EpochID != 2 {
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

func TestStopHandoffAndHookStopSafety(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-400/default"
	s, err := OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	h, err := s.AddRecord(Handoff{Kind: Command, Boss: "boss-dev", Line: "parallel work", Go: "parallel", Source: SourcePage, Session: "$2-100", At: now.Unix()})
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
				"#{pane_id}": "%3", "#{session_name}": "w-fix", "#{session_id}": "$3", "#{session_created}": "100",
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
	if len(hs) != 1 || !hs[0].FalseStart || hs[0].StoppedBy != "/stop" {
		t.Fatalf("handoff after /stop = %+v, want FalseStart=true StoppedBy=/stop", hs)
	}

	// Also verify AgyBossHook PreInvocation stop safety (m1910): ordinary sentences with "stop"/"anuluj"/"cofnij"
	// never stop an active handoff on an agy manager, while explicit "/stop H2" stops it cleanly.
	h2, err := s.AddRecord(Handoff{Kind: TypedGo, Boss: "boss-dev", Line: "agy stop test", Go: "go", Source: SourceTyped, Session: "$2-100", At: now.Add(time.Minute).Unix()})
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
