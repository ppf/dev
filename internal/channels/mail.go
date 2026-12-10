package channels

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/config"
)

// CommandRunner executes an external command and returns its stdout, stderr, and error.
// Tests inject a fake runner so real Mail.app and osascript are never invoked.
type CommandRunner func(ctx context.Context, name string, args ...string) (stdout, stderr []byte, err error)

// MailDriver queries macOS Mail.app read-only for message IDs matching a channel's structured filters.
// It resolves the running Mail.app PID via `pgrep -x Mail` and targets that exact kernel PID via
// JXA `Application(pid)` so macOS never launches Mail.app if it is closed or exits mid-query.
type MailDriver struct {
	Run CommandRunner
}

// NewMailDriver returns a MailDriver using the default OS command runner.
func NewMailDriver() *MailDriver {
	return &MailDriver{Run: execCommandRunner}
}

// Type returns "mail".
func (d *MailDriver) Type() string { return "mail" }

func (d *MailDriver) runner() CommandRunner {
	if d != nil && d.Run != nil {
		return d.Run
	}
	return execCommandRunner
}

func execCommandRunner(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	if runtime.GOOS != "darwin" {
		return nil, nil, fmt.Errorf("mail driver requires macOS (current OS: %s)", runtime.GOOS)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// FallbackMessageID computes the deterministic, privacy-preserving fallback identifier used when a
// matching email lacks an RFC 5322 Message-ID header. It hashes the immutable raw RFC 822 message
// source with the normalized account name so distinct messages sharing sender/timestamp/subject do
// not collide and no raw message content ever leaves Mail.app.
func FallbackMessageID(account, rawSource string) string {
	acc := strings.ToLower(strings.TrimSpace(account))
	return "fallback:sha256:" + SHA256Hex([]byte("source\x00"+acc+"\x00"+rawSource))
}

type mailQueryPayload struct {
	PID           int      `json:"pid"`
	Account       string   `json:"account"`
	Sources       []string `json:"sources"`
	SenderDomains []string `json:"sender_domains,omitempty"`
	Senders       []string `json:"senders,omitempty"`
	NeverAccounts []string `json:"never_accounts,omitempty"`
	NeverDomains  []string `json:"never_domains,omitempty"`
	NeverSenders  []string `json:"never_senders,omitempty"`
}

func validateMailChannel(ch config.Channel) (account string, sources []string, err error) {
	if ch.Type != "mail" {
		return "", nil, &PollError{Status: StatusError, Err: errors.New("unsupported channel type for mail driver")}
	}
	account = strings.TrimSpace(ch.Account)
	if account == "" {
		return "", nil, &PollError{Status: StatusError, Err: errors.New("mail channel requires account")}
	}
	if strings.EqualFold(account, "ORLEN") {
		return "", nil, &PollError{Status: StatusAccountDenied, Err: errors.New("refused: ORLEN mailbox must never be opened")}
	}
	for _, denied := range ch.NeverAccounts {
		if strings.EqualFold(account, strings.TrimSpace(denied)) {
			return "", nil, &PollError{Status: StatusAccountDenied, Err: errors.New("refused: configured account is listed in never_accounts")}
		}
	}
	sources = ch.EffectiveSources()
	if len(sources) == 0 {
		sources = []string{"INBOX"}
	}
	return account, sources, nil
}

// BuildMailQuery validates ch and pid and constructs the read-only JXA script and JSON filter payload.
// No configuration values are interpolated into script code, preventing script injection.
func BuildMailQuery(ch config.Channel, pid int) (script string, payload []byte, err error) {
	account, sources, err := validateMailChannel(ch)
	if err != nil {
		return "", nil, err
	}
	if pid <= 0 {
		return "", nil, &PollError{Status: StatusMailClosed, Err: errors.New(StatusSummary(StatusMailClosed))}
	}
	p := mailQueryPayload{
		PID:           pid,
		Account:       account,
		Sources:       sources,
		SenderDomains: ch.SenderDomains,
		Senders:       ch.Senders,
		NeverAccounts: ch.NeverAccounts,
		NeverDomains:  ch.NeverDomains,
		NeverSenders:  ch.NeverSenders,
	}
	data, err := json.Marshal(p)
	if err != nil {
		return "", nil, &PollError{Status: StatusError, Err: errors.New(StatusSummary(StatusError))}
	}
	return mailQueryJXA, data, nil
}

type mailQueryResponse struct {
	Error    string `json:"error,omitempty"`
	Messages []struct {
		ID         string `json:"id"`
		ReceivedAt string `json:"received_at,omitempty"`
	} `json:"messages,omitempty"`
}

// Poll resolves the running Mail.app PID via `pgrep -x Mail`, then queries only the approved
// account and mailboxes read-only by kernel PID via `osascript -l JavaScript`, returning only
// matching RFC Message-IDs (or SHA-256 fallback IDs when an email has no Message-ID header).
func (d *MailDriver) Poll(ctx context.Context, ch config.Channel) ([]Message, error) {
	if _, _, err := validateMailChannel(ch); err != nil {
		return nil, err
	}

	run := d.runner()

	// Resolve exact running Mail.app PID; never launch Mail.app if it is not running.
	pgrepOut, pgrepErrOut, err := run(ctx, "pgrep", "-x", "Mail")
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, &PollError{Status: StatusTimeout, Err: errors.New(StatusSummary(StatusTimeout))}
		}
		if ctx.Err() != nil {
			return nil, &PollError{Status: StatusError, Err: errors.New(StatusSummary(StatusError))}
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil, &PollError{Status: StatusMailClosed, Err: errors.New(StatusSummary(StatusMailClosed))}
		}
		if isPgrepNotRunning(err, pgrepErrOut) {
			return nil, &PollError{Status: StatusMailClosed, Err: errors.New(StatusSummary(StatusMailClosed))}
		}
		return nil, &PollError{Status: StatusError, Err: errors.New(StatusSummary(StatusError))}
	}

	pid, ok := parsePgrepPID(pgrepOut)
	if !ok {
		return nil, &PollError{Status: StatusMailClosed, Err: errors.New(StatusSummary(StatusMailClosed))}
	}

	script, payload, err := BuildMailQuery(ch, pid)
	if err != nil {
		return nil, err
	}

	stdout, stderr, err := run(ctx, "osascript", "-l", "JavaScript", "-e", script, "--", string(payload))
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, &PollError{Status: StatusTimeout, Err: errors.New(StatusSummary(StatusTimeout))}
		}
		if ctx.Err() != nil {
			return nil, &PollError{Status: StatusError, Err: errors.New(StatusSummary(StatusError))}
		}
		return nil, classifyOsascriptError(err, stderr)
	}

	var resp mailQueryResponse
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &resp); err != nil {
		return nil, &PollError{Status: StatusInvalidResponse, Err: errors.New(StatusSummary(StatusInvalidResponse))}
	}
	if resp.Error != "" {
		status := NormalizeStatus(resp.Error)
		if status == StatusOK {
			status = StatusError
		}
		return nil, &PollError{Status: status, Err: errors.New(StatusSummary(status))}
	}

	seen := make(map[string]bool, len(resp.Messages))
	out := make([]Message, 0, len(resp.Messages))
	for _, m := range resp.Messages {
		id := strings.TrimSpace(m.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		var at time.Time
		if m.ReceivedAt != "" {
			if parsed, perr := time.Parse(time.RFC3339, m.ReceivedAt); perr == nil {
				at = parsed.UTC()
			}
		}
		out = append(out, Message{ID: id, ReceivedAt: at})
	}
	return out, nil
}

func parsePgrepPID(stdout []byte) (int, bool) {
	for _, field := range strings.Fields(string(stdout)) {
		pid, err := strconv.Atoi(field)
		if err == nil && pid > 0 {
			return pid, true
		}
	}
	return 0, false
}

func isPgrepNotRunning(err error, stderr []byte) bool {
	if err == nil {
		return false
	}
	return len(bytes.TrimSpace(stderr)) == 0 && strings.Contains(strings.ToLower(err.Error()), "exit status 1")
}

// classifyOsascriptError inspects stderr solely to classify the failure into a closed-set status
// with a fixed, metadata-free summary so raw stderr never enters durable state or user output.
func classifyOsascriptError(err error, stderr []byte) error {
	combined := strings.ToLower(string(stderr) + " " + err.Error())
	switch {
	case strings.Contains(combined, "-1743") || strings.Contains(combined, "not authorized to send apple events"):
		return &PollError{Status: StatusPermDenied, Err: errors.New(StatusSummary(StatusPermDenied))}
	case strings.Contains(combined, "-600") ||
		strings.Contains(combined, "-609") ||
		strings.Contains(combined, "-2700") ||
		strings.Contains(combined, "application can't be found") ||
		strings.Contains(combined, "application isn't running") ||
		strings.Contains(combined, "procnotfound") ||
		strings.Contains(combined, "connection is invalid"):
		return &PollError{Status: StatusMailClosed, Err: errors.New(StatusSummary(StatusMailClosed))}
	case strings.Contains(combined, "-1728") || strings.Contains(combined, "can't get account") || strings.Contains(combined, "can't get mailbox"):
		return &PollError{Status: StatusAccountErr, Err: errors.New(StatusSummary(StatusAccountErr))}
	default:
		return &PollError{Status: StatusError, Err: errors.New(StatusSummary(StatusError))}
	}
}

// mailQueryJXA is a static, read-only JXA script executed by osascript with structured JSON filters in argv[0].
// Safety invariants:
//   - Verifies cfg.pid is a live com.apple.mail process via NSRunningApplication and addresses it strictly
//     by kernel PID (`Application(pid)`), never by application name, so Mail.app can never be launched
//     even if it exits between pgrep and the first Apple Event.
//   - Never modifies any mailbox and never opens ORLEN or never_accounts.
//   - Evaluates hard deny-lists before allow-lists in memory.
//   - Returns ONLY RFC Message-IDs (or SHA-256 fallback IDs when Message-ID is absent) and received timestamps.
//   - Catches Apple Event errors and emits only closed-set status codes, never raw error strings.
const mailQueryJXA = `function run(argv) {
  const cfg = JSON.parse(argv[0]);
  const lower = (s) => String(s || "").trim().toLowerCase();
  const targetAccount = lower(cfg.account);
  const neverAccounts = (cfg.never_accounts || []).map(lower);
  if (!targetAccount || targetAccount === "orlen" || neverAccounts.indexOf(targetAccount) !== -1) {
    return JSON.stringify({error: "account_denied"});
  }

  const pid = Number(cfg.pid);
  if (!Number.isInteger(pid) || pid <= 0) {
    return JSON.stringify({error: "mail_closed"});
  }

  function sha256Hex(str) {
    const bytes = [];
    for (let i = 0; i < str.length; i++) {
      let c = str.charCodeAt(i);
      if (c >= 0xd800 && c <= 0xdbff && i + 1 < str.length) {
        const c2 = str.charCodeAt(++i);
        c = 0x10000 + ((c - 0xd800) << 10) + (c2 - 0xdc00);
      }
      if (c < 0x80) bytes.push(c);
      else if (c < 0x800) bytes.push(0xc0 | (c >> 6), 0x80 | (c & 0x3f));
      else if (c < 0x10000) bytes.push(0xe0 | (c >> 12), 0x80 | ((c >> 6) & 0x3f), 0x80 | (c & 0x3f));
      else bytes.push(0xf0 | (c >> 18), 0x80 | ((c >> 12) & 0x3f), 0x80 | ((c >> 6) & 0x3f), 0x80 | (c & 0x3f));
    }
    const bitLen = bytes.length * 8;
    bytes.push(0x80);
    while ((bytes.length % 64) !== 56) bytes.push(0);
    const hi = Math.floor(bitLen / 0x100000000);
    const lo = bitLen >>> 0;
    bytes.push((hi >>> 24) & 255, (hi >>> 16) & 255, (hi >>> 8) & 255, hi & 255, (lo >>> 24) & 255, (lo >>> 16) & 255, (lo >>> 8) & 255, lo & 255);
    const K = [
      0x428a2f98,0x71374491,0xb5c0fbcf,0xe9b5dba5,0x3956c25b,0x59f111f1,0x923f82a4,0xab1c5ed5,
      0xd807aa98,0x12835b01,0x243185be,0x550c7dc3,0x72be5d74,0x80deb1fe,0x9bdc06a7,0xc19bf174,
      0xe49b69c1,0xefbe4786,0x0fc19dc6,0x240ca1cc,0x2de92c6f,0x4a7484aa,0x5cb0a9dc,0x76f988da,
      0x983e5152,0xa831c66d,0xb00327c8,0xbf597fc7,0xc6e00bf3,0xd5a79147,0x06ca6351,0x14292967,
      0x27b70a85,0x2e1b2138,0x4d2c6dfc,0x53380d13,0x650a7354,0x766a0abb,0x81c2c92e,0x92722c85,
      0xa2bfe8a1,0xa81a664b,0xc24b8b70,0xc76c51a3,0xd192e819,0xd6990624,0xf40e3585,0x106aa070,
      0x19a4c116,0x1e376c08,0x2748774c,0x34b0bcb5,0x391c0cb3,0x4ed8aa4a,0x5b9cca4f,0x682e6ff3,
      0x748f82ee,0x78a5636f,0x84c87814,0x8cc70208,0x90befffa,0xa4506ceb,0xbef9a3f7,0xc67178f2
    ];
    let H = [0x6a09e667,0xbb67ae85,0x3c6ef372,0xa54ff53a,0x510e527f,0x9b05688c,0x1f83d9ab,0x5be0cd19];
    const rotr = (x, n) => (x >>> n) | (x << (32 - n));
    const W = new Array(64);
    for (let off = 0; off < bytes.length; off += 64) {
      for (let i = 0; i < 16; i++) {
        W[i] = ((bytes[off + i*4] << 24) | (bytes[off + i*4 + 1] << 16) | (bytes[off + i*4 + 2] << 8) | bytes[off + i*4 + 3]) >>> 0;
      }
      for (let i = 16; i < 64; i++) {
        const s0 = rotr(W[i-15], 7) ^ rotr(W[i-15], 18) ^ (W[i-15] >>> 3);
        const s1 = rotr(W[i-2], 17) ^ rotr(W[i-2], 19) ^ (W[i-2] >>> 10);
        W[i] = (W[i-16] + s0 + W[i-7] + s1) >>> 0;
      }
      let [a, b, c, d, e, f, g, h] = H;
      for (let i = 0; i < 64; i++) {
        const S1 = rotr(e, 6) ^ rotr(e, 11) ^ rotr(e, 25);
        const ch = (e & f) ^ ((~e) & g);
        const t1 = (h + S1 + ch + K[i] + W[i]) >>> 0;
        const S0 = rotr(a, 2) ^ rotr(a, 13) ^ rotr(a, 22);
        const maj = (a & b) ^ (a & c) ^ (b & c);
        const t2 = (S0 + maj) >>> 0;
        h = g; g = f; f = e; e = (d + t1) >>> 0;
        d = c; c = b; b = a; a = (t1 + t2) >>> 0;
      }
      H = [(H[0]+a)>>>0,(H[1]+b)>>>0,(H[2]+c)>>>0,(H[3]+d)>>>0,(H[4]+e)>>>0,(H[5]+f)>>>0,(H[6]+g)>>>0,(H[7]+h)>>>0];
    }
    return H.map((v) => ("00000000" + v.toString(16)).slice(-8)).join("");
  }

  try {
    ObjC.import("AppKit");
    const proc = $.NSRunningApplication.runningApplicationWithProcessIdentifier(pid);
    if (!proc || proc.isNil() || Boolean(proc.terminated)) {
      return JSON.stringify({error: "mail_closed"});
    }
    const bid = proc.bundleIdentifier;
    if (!bid || bid.isNil() || lower(ObjC.unwrap(bid)) !== "com.apple.mail") {
      return JSON.stringify({error: "mail_closed"});
    }

    const Mail = Application(pid);
    const accounts = Mail.accounts();
    let account = null;
    for (let i = 0; i < accounts.length; i++) {
      const accName = lower(accounts[i].name());
      if (accName === "orlen" || neverAccounts.indexOf(accName) !== -1) {
        continue;
      }
      if (accName === targetAccount) {
        account = accounts[i];
        break;
      }
    }
    if (!account || !account.enabled()) {
      return JSON.stringify({error: "account_unavailable"});
    }

    const extractEmail = (raw) => {
      let s = String(raw || "").trim();
      const lt = s.lastIndexOf("<");
      if (lt >= 0) {
        const gt = s.indexOf(">", lt + 1);
        if (gt >= 0) {
          s = s.slice(lt + 1, gt);
        }
      }
      return s.trim().toLowerCase();
    };

    const domainMatches = (senderDomain, ruleDomain) => {
      const rd = lower(ruleDomain).replace(/^\.+/, "");
      if (!senderDomain || !rd) return false;
      return senderDomain === rd || senderDomain.endsWith("." + rd);
    };

    const neverSenders = (cfg.never_senders || []).map(lower);
    const neverDomains = (cfg.never_domains || []).map(lower);
    const allowSenders = (cfg.senders || []).map(lower);
    const allowDomains = (cfg.sender_domains || []).map(lower);

    const matchSender = (addr) => {
      if (!addr) return false;
      const at = addr.lastIndexOf("@");
      const dom = at >= 0 ? addr.slice(at + 1) : "";
      for (let i = 0; i < neverSenders.length; i++) {
        if (addr === neverSenders[i]) return false;
      }
      for (let i = 0; i < neverDomains.length; i++) {
        if (domainMatches(dom, neverDomains[i])) return false;
      }
      if (allowSenders.length === 0 && allowDomains.length === 0) {
        return true;
      }
      for (let i = 0; i < allowSenders.length; i++) {
        if (addr === allowSenders[i]) return true;
      }
      for (let i = 0; i < allowDomains.length; i++) {
        if (domainMatches(dom, allowDomains[i])) return true;
      }
      return false;
    };

    const wantedSources = (cfg.sources && cfg.sources.length > 0 ? cfg.sources : ["INBOX"]).map(lower);
    const mailboxes = account.mailboxes();
    const matchedBoxes = [];
    for (let i = 0; i < mailboxes.length; i++) {
      const mbName = lower(mailboxes[i].name());
      if (wantedSources.indexOf(mbName) !== -1) {
        matchedBoxes.push(mailboxes[i]);
      }
    }
    if (matchedBoxes.length === 0) {
      return JSON.stringify({error: "account_unavailable"});
    }

    const keep = (sender) => matchSender(extractEmail(sender));
    const out = [];
    const seen = {};
    for (let b = 0; b < matchedBoxes.length; b++) {
      const msgs = matchingMessages(matchedBoxes[b], keep);
      if (msgs === null) {
        return JSON.stringify({error: "error"});
      }
      for (let m = 0; m < msgs.length; m++) {
        const recv = msgs[m].recv;
        let mid = msgs[m].mid;
        let isFallback = false;
        if (!mid) {
          if (!msgs[m].source) {
            return JSON.stringify({error: "unsupported_message_id"});
          }
          mid = "fallback:sha256:" + sha256Hex("source\u0000" + targetAccount + "\u0000" + msgs[m].source);
          isFallback = true;
        }
        if (seen[mid]) {
          if (isFallback) {
            return JSON.stringify({error: "unsupported_message_id"});
          }
          continue;
        }
        seen[mid] = true;
        out.push({id: mid, received_at: recv});
      }
    }
    return JSON.stringify({messages: out});
  } catch (e) {
    const code = Number(e && e.errorNumber);
    const msg = lower(e);
    if (code === -1743 || msg.indexOf("not authorized") !== -1) {
      return JSON.stringify({error: "permission_denied"});
    }
    if (code === -600 || code === -609 || code === -2700 || msg.indexOf("can't be found") !== -1 || msg.indexOf("isn't running") !== -1 || msg.indexOf("connection is invalid") !== -1) {
      return JSON.stringify({error: "mail_closed"});
    }
    if (code === -1728 || msg.indexOf("can't get account") !== -1 || msg.indexOf("can't get mailbox") !== -1) {
      return JSON.stringify({error: "account_unavailable"});
    }
    return JSON.stringify({error: "error"});
  }
}

// matchingMessages reads senders in bulk (one Apple Event per message took 107 s on 10,536), IDs before and after
// proving no shift, then each match by Mail ID, sender rechecked; null if box kept changing, a match moved away skipped.
function matchingMessages(box, keep) {
  let ids = [], senders = [];
  for (let tries = 0; ; tries++) {
    ids = box.messages.id();
    senders = box.messages.sender();
    const after = box.messages.id();
    if (senders.length === ids.length && after.length === ids.length && after.every((id, i) => id === ids[i])) break;
    if (tries === 2) return null;
  }
  const out = [];
  for (let i = 0; i < ids.length; i++) {
    if (!keep(senders[i])) continue;
    const msg = box.messages.byId(ids[i]);
    try {
      if (!keep(msg.sender())) continue;
      let recv = "";
      try {
        const dt = msg.dateReceived();
        if (dt && typeof dt.toISOString === "function") {
          recv = dt.toISOString();
        }
      } catch (_) {}
      const mid = String(msg.messageId() || "").trim();
      let source = "";
      if (!mid) {
        try {
          source = String(msg.source() || "");
        } catch (e) {
          const code = Number(e && e.errorNumber);
          if (code === -1728 || code === -600 || code === -609) throw e;
        }
      }
      out.push({mid: mid, recv: recv, source: source});
    } catch (e) {
      // -1728 on a message still there (e.g. source not downloaded) fails the poll, never skipped every time
      if (Number(e && e.errorNumber) !== -1728 || msg.exists()) throw e;
    }
  }
  return out;
}
`
