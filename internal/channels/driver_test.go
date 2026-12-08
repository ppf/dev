package channels

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
)

func TestExtractEmailAddressAndMatchSender(t *testing.T) {
	if got := ExtractEmailAddress(`Jan Kowalski <Jan.Kowalski@ORLEN.PL>`); got != "jan.kowalski@orlen.pl" {
		t.Fatalf("ExtractEmailAddress = %q", got)
	}
	if got := ExtractEmailAddress("  alerts@sub.orlen.pl "); got != "alerts@sub.orlen.pl" {
		t.Fatalf("ExtractEmailAddress plain = %q", got)
	}

	ch := config.Channel{
		Name:          "orlen-mail",
		Type:          "mail",
		Account:       "Sii",
		SenderDomains: []string{"orlen.pl"},
		Senders:       []string{"vip@partner.example"},
		NeverDomains:  []string{"noreply.orlen.pl"},
		NeverSenders:  []string{"blocked@orlen.pl"},
	}

	cases := []struct {
		sender string
		want   bool
	}{
		{"Jan <jan@orlen.pl>", true},
		{"alerts@sub.orlen.pl", true},
		{"vip@partner.example", true},
		{"other@partner.example", false},
		{"spoof@evil-orlen.pl", false},
		{"blocked@orlen.pl", false},          // never_senders overrides sender_domains
		{"bot@noreply.orlen.pl", false},      // never_domains overrides sender_domains
		{"deep@sub.noreply.orlen.pl", false}, // subdomain of never_domains denied
		{"", false},
	}
	for _, tc := range cases {
		if got := MatchSender(tc.sender, ch); got != tc.want {
			t.Errorf("MatchSender(%q) = %v, want %v", tc.sender, got, tc.want)
		}
	}
}

func TestFallbackMessageIDDeterministicAndPrivate(t *testing.T) {
	src1 := "From: Jan <Jan@ORLEN.PL>\r\nSubject: Faktura żółć\r\n\r\nTreść 1"
	src2 := "From: Jan <Jan@ORLEN.PL>\r\nSubject: Faktura żółć\r\n\r\nTreść 2"
	id1a := FallbackMessageID("Sii", src1)
	id1b := FallbackMessageID("sii", src1)
	id2 := FallbackMessageID("Sii", src2)
	if id1a != id1b {
		t.Fatalf("FallbackMessageID not normalized/deterministic: %q vs %q", id1a, id1b)
	}
	if id1a == id2 {
		t.Fatalf("distinct message sources collapsed to the same fallback ID: %q", id1a)
	}
	if !strings.HasPrefix(id1a, "fallback:sha256:") || len(id1a) != len("fallback:sha256:")+64 {
		t.Fatalf("unexpected FallbackMessageID format: %q", id1a)
	}
	if strings.Contains(id1a, "Faktura") || strings.Contains(id1a, "orlen.pl") || strings.Contains(id1a, "Treść") {
		t.Fatalf("FallbackMessageID leaked raw metadata: %q", id1a)
	}
}

func TestMailDriverGuardsAndQueryWithFakeRunner(t *testing.T) {
	baseCh := config.Channel{
		Name:          "orlen-mail",
		Type:          "mail",
		Account:       "Sii",
		SenderDomains: []string{"orlen.pl"},
		NeverAccounts: []string{"ORLEN"},
	}

	t.Run("pgrep closed skips osascript", func(t *testing.T) {
		var calls []string
		d := &MailDriver{
			Run: func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
				calls = append(calls, name+" "+strings.Join(args, " "))
				return nil, nil, errors.New("exit status 1")
			},
		}
		_, err := d.Poll(context.Background(), baseCh)
		if StatusOfError(err) != StatusMailClosed {
			t.Fatalf("status = %q (err=%v), want %q", StatusOfError(err), err, StatusMailClosed)
		}
		if len(calls) != 1 || calls[0] != "pgrep -x Mail" {
			t.Fatalf("unexpected calls (osascript must not run when Mail closed): %v", calls)
		}
	})

	t.Run("refuses ORLEN account before running any command", func(t *testing.T) {
		called := false
		d := &MailDriver{
			Run: func(_ context.Context, _ string, _ ...string) ([]byte, []byte, error) {
				called = true
				return nil, nil, nil
			},
		}
		orlenCh := config.Channel{Name: "bad", Type: "mail", Account: "ORLEN"}
		if _, err := d.Poll(context.Background(), orlenCh); err == nil || StatusOfError(err) != StatusAccountDenied {
			t.Fatalf("ORLEN account err = %v, status = %q; want account_denied", err, StatusOfError(err))
		}
		if called {
			t.Fatal("command runner must not be called for ORLEN account")
		}
	})

	t.Run("refuses account in never_accounts before running any command", func(t *testing.T) {
		called := false
		d := &MailDriver{
			Run: func(_ context.Context, _ string, _ ...string) ([]byte, []byte, error) {
				called = true
				return nil, nil, nil
			},
		}
		deniedCh := config.Channel{Name: "bad", Type: "mail", Account: "Personal", NeverAccounts: []string{"personal"}}
		if _, err := d.Poll(context.Background(), deniedCh); err == nil || StatusOfError(err) != StatusAccountDenied {
			t.Fatalf("never_accounts err = %v, status = %q; want account_denied", err, StatusOfError(err))
		}
		if called {
			t.Fatal("command runner must not be called for denied account")
		}
	})

	t.Run("targets running PID and parses RFC Message-IDs plus fallback IDs", func(t *testing.T) {
		var gotScript string
		var gotPayload mailQueryPayload
		callIdx := 0
		fallbackID := FallbackMessageID("Sii", "From: jan@orlen.pl\r\nSubject: No header\r\n\r\nBody")
		d := &MailDriver{
			Run: func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
				callIdx++
				if callIdx == 1 {
					if name != "pgrep" || !reflect.DeepEqual(args, []string{"-x", "Mail"}) {
						t.Fatalf("first call = %s %v, want pgrep -x Mail", name, args)
					}
					return []byte("4321\n"), nil, nil
				}
				if name != "osascript" {
					t.Fatalf("second call = %s, want osascript", name)
				}
				if len(args) != 6 || args[0] != "-l" || args[1] != "JavaScript" || args[2] != "-e" || args[4] != "--" {
					t.Fatalf("unexpected osascript args: %v", args[:min(len(args), 5)])
				}
				gotScript = args[3]
				if err := json.Unmarshal([]byte(args[5]), &gotPayload); err != nil {
					t.Fatalf("unmarshal payload: %v", err)
				}
				return []byte(`{"messages":[{"id":"<msg-1@orlen.pl>","received_at":"2026-12-08T18:10:00Z"},{"id":"<msg-1@orlen.pl>","received_at":"2026-12-08T18:10:00Z"},{"id":"` + fallbackID + `","received_at":"2026-12-08T18:00:00Z"}]}`), nil, nil
			},
		}
		msgs, err := d.Poll(context.Background(), baseCh)
		if err != nil {
			t.Fatalf("Poll: %v", err)
		}
		if gotPayload.PID != 4321 || gotPayload.Account != "Sii" || !reflect.DeepEqual(gotPayload.Sources, []string{"INBOX"}) ||
			!reflect.DeepEqual(gotPayload.SenderDomains, []string{"orlen.pl"}) ||
			!reflect.DeepEqual(gotPayload.NeverAccounts, []string{"ORLEN"}) {
			t.Fatalf("unexpected payload: %+v", gotPayload)
		}
		// Static script invariants: PID-addressed (never Application("Mail")), bundle check,
		// skips ORLEN, fallback sha256 for empty Message-ID, read-only (no write methods).
		for _, want := range []string{
			"Application(pid)",
			"runningApplicationWithProcessIdentifier(pid)",
			`"com.apple.mail"`,
			`"orlen"`,
			`"fallback:sha256:"`,
			"function sha256Hex(",
		} {
			if !strings.Contains(gotScript, want) {
				t.Errorf("JXA script missing %q", want)
			}
		}
		for _, forbidden := range []string{`Application("Mail")`, `Application("com.apple.mail")`, ".delete(", ".move(", ".send(", "readStatus =", "readStatus="} {
			if strings.Contains(gotScript, forbidden) {
				t.Errorf("JXA script must not contain %q", forbidden)
			}
		}
		wantAt := time.Date(2026, 12, 8, 18, 10, 0, 0, time.UTC)
		if len(msgs) != 2 || msgs[0].ID != "<msg-1@orlen.pl>" || !msgs[0].ReceivedAt.Equal(wantAt) || msgs[1].ID != fallbackID {
			t.Fatalf("unexpected messages: %+v", msgs)
		}
	})

	t.Run("disposable exited PID fails closed as mail_closed without launching", func(t *testing.T) {
		// Create a real disposable process and wait for it to exit so we have a guaranteed dead PID.
		cmd := exec.Command("true")
		if err := cmd.Run(); err != nil {
			t.Fatalf("disposable fixture command failed: %v", err)
		}
		deadPID := cmd.Process.Pid

		for _, sim := range []struct {
			name   string
			stdout string
			stderr string
			err    error
		}{
			{"jxa pid check detects exit", `{"error":"mail_closed"}`, "", nil},
			{"apple event procNotFound -600", "", "execution error: Mail got an error: Application isn't running. (-600)", errors.New("exit status 1")},
			{"apple event connection invalid -609", "", "execution error: Connection is invalid. (-609)", errors.New("exit status 1")},
			{"jxa Application(deadPID) -2700", "", "execution error: Error: Application can't be found. (-2700)", errors.New("exit status 1")},
		} {
			t.Run(sim.name, func(t *testing.T) {
				var seenPID int
				step := 0
				d := &MailDriver{
					Run: func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
						step++
						if step == 1 {
							return []byte(strconv.Itoa(deadPID) + "\n"), nil, nil
						}
						var p mailQueryPayload
						if err := json.Unmarshal([]byte(args[5]), &p); err != nil {
							t.Fatalf("unmarshal payload: %v", err)
						}
						seenPID = p.PID
						return []byte(sim.stdout), []byte(sim.stderr), sim.err
					},
				}
				_, err := d.Poll(context.Background(), baseCh)
				if seenPID != deadPID {
					t.Fatalf("osascript did not receive exited PID %d, got %d", deadPID, seenPID)
				}
				if err == nil || StatusOfError(err) != StatusMailClosed {
					t.Fatalf("status = %q (err=%v), want %q", StatusOfError(err), err, StatusMailClosed)
				}
			})
		}
	})

	t.Run("classifies errors without leaking raw stderr or stdout metadata", func(t *testing.T) {
		secretSubject := "Subject: Secret Merger Details from ceo@orlen.pl"
		cases := []struct {
			name       string
			stdout     string
			stderr     string
			err        error
			wantStatus string
		}{
			{"permission denied -1743", "", "execution error: Not authorized to send Apple events to Mail. (-1743) " + secretSubject, errors.New("exit status 1"), StatusPermDenied},
			{"account unavailable json", `{"error":"account_unavailable"}`, "", nil, StatusAccountErr},
			{"unsupported message id json", `{"error":"unsupported_message_id"}`, "", nil, StatusUnsupported},
			{"mail closed json", `{"error":"mail_closed"}`, "", nil, StatusMailClosed},
			{"malformed json with sensitive stdout", secretSubject, "", nil, StatusInvalidResponse},
			{"unclassified stderr with sensitive text", "", "osascript crash: " + secretSubject, errors.New("exit status 1"), StatusError},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				step := 0
				d := &MailDriver{
					Run: func(_ context.Context, _ string, _ ...string) ([]byte, []byte, error) {
						step++
						if step == 1 {
							return []byte("99\n"), nil, nil // pgrep ok
						}
						return []byte(tc.stdout), []byte(tc.stderr), tc.err
					},
				}
				_, err := d.Poll(context.Background(), baseCh)
				if err == nil || StatusOfError(err) != tc.wantStatus {
					t.Fatalf("status = %q (err=%v), want %q", StatusOfError(err), err, tc.wantStatus)
				}
				if strings.Contains(err.Error(), "Secret Merger") || strings.Contains(err.Error(), "ceo@orlen.pl") {
					t.Fatalf("error leaked raw driver diagnostics: %v", err)
				}
			})
		}
	})
}

// fakeDriver is a second channel driver proving extensibility via [[project.channel]] + options
// without modifying the config schema.
type fakeDriver struct {
	messages []Message
	lastCh   config.Channel
}

func (f *fakeDriver) Type() string { return "fake" }
func (f *fakeDriver) Poll(_ context.Context, ch config.Channel) ([]Message, error) {
	f.lastCh = ch
	return f.messages, nil
}

func TestRegistryExtensibilityWithFakeDriverAndApprovalGate(t *testing.T) {
	clearAgentEnv(t)
	tmp := t.TempDir()
	cfgPath := writeProjectsTOML(t, tmp, `
[[project]]
name = "demo"
path = "/demo"
check_minutes = 10

[[project.channel]]
name = "mock-feed"
type = "fake"
account = "acme-workspace"
keychain_item = "dev-fake-demo"
sources = ["#alerts"]
check = "synthetic alerts feed"
never = "direct messages"
[project.channel.options]
mode = "mentions"
cursor_style = "opaque"
`)
	store := NewStore(cfgPath, filepath.Join(tmp, "channels", "approvals.jsonl"), nil)
	fake := &fakeDriver{
		messages: []Message{{ID: "fake-evt-1"}},
	}
	reg := DefaultRegistry()
	if err := reg.Register(fake); err != nil {
		t.Fatalf("Register fake driver: %v", err)
	}
	if err := reg.Register(fake); err == nil {
		t.Fatal("duplicate driver registration should fail")
	}

	// Waiting (unapproved) channel MUST NOT be polled.
	entry, err := store.Find("demo", "mock-feed")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Poll(context.Background(), entry); err == nil || !strings.Contains(err.Error(), "must be active") {
		t.Fatalf("polling waiting channel err = %v, want refusal", err)
	}

	// Approve -> Registry.Poll dispatches to fakeDriver with full options intact.
	if _, err := store.Approve("demo", "mock-feed", entry.SHA256, "cli"); err != nil {
		t.Fatal(err)
	}
	entry, err = store.Find("demo", "mock-feed")
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := reg.Poll(context.Background(), entry)
	if err != nil {
		t.Fatalf("Poll active fake channel: %v", err)
	}
	if len(msgs) != 1 || msgs[0].ID != "fake-evt-1" {
		t.Fatalf("msgs = %+v", msgs)
	}
	if fake.lastCh.KeychainItem != "dev-fake-demo" || fake.lastCh.Options["mode"] != "mentions" || fake.lastCh.Options["cursor_style"] != "opaque" {
		t.Fatalf("driver did not receive extensible fields: %+v", fake.lastCh)
	}

	// Withdrawn channel MUST NOT be polled.
	if _, err := store.Withdraw("demo", "mock-feed", entry.ApprovedSHA256, "cli"); err != nil {
		t.Fatal(err)
	}
	entry, err = store.Find("demo", "mock-feed")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Poll(context.Background(), entry); err == nil || !strings.Contains(err.Error(), "must be active") {
		t.Fatalf("polling withdrawn channel err = %v, want refusal", err)
	}
}

// TestMailQueryJXAExecution executes the real mailQueryJXA script inside Node.js against a pure-JS
// mock of ObjC / NSRunningApplication / Application(pid) — never invoking osascript or real Mail.app.
func TestMailQueryJXAExecution(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping direct JXA execution test")
	}

	runJXA := func(t *testing.T, fixtureJS string, ch config.Channel, pid int) ([]Message, error) {
		t.Helper()
		d := &MailDriver{
			Run: func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
				if name == "pgrep" {
					return []byte(strconv.Itoa(pid) + "\n"), nil, nil
				}
				if name != "osascript" || len(args) != 6 {
					t.Fatalf("unexpected command: %s %v", name, args)
				}
				script := args[3]
				payload := args[5]
				harness := fixtureJS + "\n" + script + "\nprocess.stdout.write(String(run([process.argv[1]])));\n"
				cmd := exec.CommandContext(ctx, nodeBin, "-e", harness, payload)
				out, runErr := cmd.CombinedOutput()
				if runErr != nil {
					return nil, out, runErr
				}
				return out, nil, nil
			},
		}
		return d.Poll(context.Background(), ch)
	}

	baseCh := config.Channel{
		Name:          "orlen-mail",
		Type:          "mail",
		Account:       "Sii",
		Sources:       []string{"INBOX"},
		SenderDomains: []string{"orlen.pl"},
		NeverAccounts: []string{"ORLEN"},
		NeverSenders:  []string{"blocked@orlen.pl"},
	}

	t.Run("two distinct headerless messages with same sender second and subject do not collapse", func(t *testing.T) {
		src1 := "From: Jan <jan@orlen.pl>\r\nSubject: Alert\r\n\r\nBody one"
		src2 := "From: Jan <jan@orlen.pl>\r\nSubject: Alert\r\n\r\nBody two"
		fixture := `
const ObjC = { import: () => {}, unwrap: (v) => v };
const $ = {
  NSRunningApplication: {
    runningApplicationWithProcessIdentifier: (pid) => ({
      isNil: () => false,
      terminated: false,
      bundleIdentifier: { isNil: () => false, toString: () => "com.apple.mail", valueOf: () => "com.apple.mail" }
    })
  }
};
ObjC.unwrap = (v) => v.toString();
const sameDate = new Date("2026-12-08T18:00:00.000Z");
let orlenTouched = false;
function Application(pid) {
  if (typeof pid !== "number") throw new Error("Application must be addressed by numeric PID");
  return {
    accounts: () => [
      {
        name: () => "ORLEN",
        enabled: () => { orlenTouched = true; return true; },
        mailboxes: () => { orlenTouched = true; return []; }
      },
      {
        name: () => "Sii",
        enabled: () => true,
        mailboxes: () => [{
          name: () => "INBOX",
          messages: () => [
            { sender: () => "Jan <jan@orlen.pl>", messageId: () => "", dateReceived: () => sameDate, source: () => ` + strconv.Quote(src1) + ` },
            { sender: () => "Jan <jan@orlen.pl>", messageId: () => "", dateReceived: () => sameDate, source: () => ` + strconv.Quote(src2) + ` },
            { sender: () => "blocked@orlen.pl", messageId: () => "<blocked@orlen.pl>", dateReceived: () => sameDate, source: () => "blocked" },
            { sender: () => "Jan <jan@orlen.pl>", messageId: () => "<rfc-1@orlen.pl>", dateReceived: () => sameDate, source: () => "rfc" }
          ]
        }]
      }
    ]
  };
}
`
		msgs, err := runJXA(t, fixture, baseCh, 4242)
		if err != nil {
			t.Fatalf("runJXA: %v", err)
		}
		want := []string{
			FallbackMessageID("Sii", src1),
			FallbackMessageID("Sii", src2),
			"<rfc-1@orlen.pl>",
		}
		got := make([]string, len(msgs))
		for i, m := range msgs {
			got[i] = m.ID
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("JXA returned IDs = %v, want %v", got, want)
		}
	})

	t.Run("headerless message with missing source surfaces unsupported_message_id", func(t *testing.T) {
		fixture := `
const ObjC = { import: () => {}, unwrap: (v) => v.toString() };
const $ = {
  NSRunningApplication: {
    runningApplicationWithProcessIdentifier: () => ({
      isNil: () => false,
      terminated: false,
      bundleIdentifier: { isNil: () => false, toString: () => "com.apple.mail" }
    })
  }
};
function Application() {
  return {
    accounts: () => [{
      name: () => "Sii",
      enabled: () => true,
      mailboxes: () => [{
        name: () => "INBOX",
        messages: () => [
          { sender: () => "jan@orlen.pl", messageId: () => "", dateReceived: () => new Date("2026-12-08T18:00:00Z"), source: () => "" }
        ]
      }]
    }]
  };
}
`
		_, err := runJXA(t, fixture, baseCh, 4242)
		if StatusOfError(err) != StatusUnsupported {
			t.Fatalf("missing source status = %q (err=%v), want %q", StatusOfError(err), err, StatusUnsupported)
		}
	})

	t.Run("identical colliding headerless sources surface unsupported_message_id instead of dropping", func(t *testing.T) {
		dupSrc := "From: jan@orlen.pl\r\nSubject: Identical\r\n\r\nSame bytes"
		fixture := `
const ObjC = { import: () => {}, unwrap: (v) => v.toString() };
const $ = {
  NSRunningApplication: {
    runningApplicationWithProcessIdentifier: () => ({
      isNil: () => false,
      terminated: false,
      bundleIdentifier: { isNil: () => false, toString: () => "com.apple.mail" }
    })
  }
};
function Application() {
  return {
    accounts: () => [{
      name: () => "Sii",
      enabled: () => true,
      mailboxes: () => [{
        name: () => "INBOX",
        messages: () => [
          { sender: () => "jan@orlen.pl", messageId: () => "", dateReceived: () => new Date("2026-12-08T18:00:00Z"), source: () => ` + strconv.Quote(dupSrc) + ` },
          { sender: () => "jan@orlen.pl", messageId: () => "", dateReceived: () => new Date("2026-12-08T18:00:00Z"), source: () => ` + strconv.Quote(dupSrc) + ` }
        ]
      }]
    }]
  };
}
`
		_, err := runJXA(t, fixture, baseCh, 4242)
		if StatusOfError(err) != StatusUnsupported {
			t.Fatalf("colliding fallback status = %q (err=%v), want %q", StatusOfError(err), err, StatusUnsupported)
		}
	})

	t.Run("exit between NSRunningApplication validation and first Apple Event maps to mail_closed", func(t *testing.T) {
		fixture := `
const ObjC = { import: () => {}, unwrap: (v) => v.toString() };
const $ = {
  NSRunningApplication: {
    runningApplicationWithProcessIdentifier: () => ({
      isNil: () => false,
      terminated: false,
      bundleIdentifier: { isNil: () => false, toString: () => "com.apple.mail" }
    })
  }
};
function Application(pid) {
  return {
    accounts: () => {
      const err = new Error("Application isn't running.");
      err.errorNumber = -600;
      throw err;
    }
  };
}
`
		_, err := runJXA(t, fixture, baseCh, 4242)
		if StatusOfError(err) != StatusMailClosed {
			t.Fatalf("exit race status = %q (err=%v), want %q", StatusOfError(err), err, StatusMailClosed)
		}
	})

	t.Run("reused PID with non-Mail bundleIdentifier fails as mail_closed before Application call", func(t *testing.T) {
		fixture := `
const ObjC = { import: () => {}, unwrap: (v) => v.toString() };
const $ = {
  NSRunningApplication: {
    runningApplicationWithProcessIdentifier: () => ({
      isNil: () => false,
      terminated: false,
      bundleIdentifier: { isNil: () => false, toString: () => "com.apple.TextEdit" }
    })
  }
};
function Application() {
  throw new Error("Application must not be called for non-Mail PID");
}
`
		_, err := runJXA(t, fixture, baseCh, 4242)
		if StatusOfError(err) != StatusMailClosed {
			t.Fatalf("reused PID status = %q (err=%v), want %q", StatusOfError(err), err, StatusMailClosed)
		}
	})
}
