package channels

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/ppf/dev/internal/config"
)

// CommandRunner executes an external command and returns its stdout, stderr, and error.
// Tests inject a fake runner so real Mail.app and osascript are never invoked.
type CommandRunner func(ctx context.Context, name string, args ...string) (stdout, stderr []byte, err error)

// MailDriver queries macOS Mail.app read-only for RFC Message-IDs matching a channel's structured filters.
// It checks `pgrep -x Mail` before invoking `osascript` so Mail.app is never launched if closed.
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

type mailQueryPayload struct {
	Account       string   `json:"account"`
	Sources       []string `json:"sources"`
	SenderDomains []string `json:"sender_domains,omitempty"`
	Senders       []string `json:"senders,omitempty"`
	NeverAccounts []string `json:"never_accounts,omitempty"`
	NeverDomains  []string `json:"never_domains,omitempty"`
	NeverSenders  []string `json:"never_senders,omitempty"`
}

// BuildMailQuery validates ch and constructs the read-only JXA script and JSON filter payload.
// No configuration values are interpolated into script code, preventing script injection.
func BuildMailQuery(ch config.Channel) (script string, payload []byte, err error) {
	if ch.Type != "mail" {
		return "", nil, fmt.Errorf("mail driver cannot handle channel type %q", ch.Type)
	}
	account := strings.TrimSpace(ch.Account)
	if account == "" {
		return "", nil, errors.New("mail channel requires account")
	}
	if strings.EqualFold(account, "ORLEN") {
		return "", nil, errors.New("refused: ORLEN mailbox must never be opened")
	}
	for _, denied := range ch.NeverAccounts {
		if strings.EqualFold(account, strings.TrimSpace(denied)) {
			return "", nil, fmt.Errorf("refused: account %q is listed in never_accounts", account)
		}
	}

	sources := ch.EffectiveSources()
	if len(sources) == 0 {
		sources = []string{"INBOX"}
	}

	p := mailQueryPayload{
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
		return "", nil, err
	}
	return mailQueryJXA, data, nil
}

type mailQueryResponse struct {
	Error    string `json:"error,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Messages []struct {
		ID         string `json:"id"`
		ReceivedAt string `json:"received_at,omitempty"`
	} `json:"messages,omitempty"`
}

// Poll checks whether Mail.app is running (`pgrep -x Mail`), then queries only the approved
// account and mailboxes read-only via `osascript -l JavaScript`, returning only matching message IDs.
func (d *MailDriver) Poll(ctx context.Context, ch config.Channel) ([]Message, error) {
	script, payload, err := BuildMailQuery(ch)
	if err != nil {
		return nil, &PollError{Status: StatusError, Err: err}
	}

	run := d.runner()

	// Guard: never launch Mail.app if it is not already running.
	if _, stderr, err := run(ctx, "pgrep", "-x", "Mail"); err != nil {
		if ctx.Err() != nil {
			return nil, &PollError{Status: StatusError, Err: ctx.Err()}
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil, &PollError{Status: StatusMailClosed, Err: errors.New("Mail.app is not running")}
		}
		// Fake runners in tests may return a non-ExitError sentinel or exit-1 message.
		if isPgrepNotRunning(err, stderr) {
			return nil, &PollError{Status: StatusMailClosed, Err: errors.New("Mail.app is not running")}
		}
		return nil, &PollError{Status: StatusError, Err: fmt.Errorf("check Mail.app process: %w", err)}
	}

	stdout, stderr, err := run(ctx, "osascript", "-l", "JavaScript", "-e", script, "--", string(payload))
	if err != nil {
		if ctx.Err() != nil {
			return nil, &PollError{Status: StatusError, Err: ctx.Err()}
		}
		return nil, classifyOsascriptError(err, stderr)
	}

	var resp mailQueryResponse
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &resp); err != nil {
		return nil, &PollError{Status: StatusError, Err: fmt.Errorf("parse mail query response: %w", err)}
	}
	if resp.Error != "" {
		msg := resp.Error
		if resp.Detail != "" {
			msg = resp.Detail
		}
		switch resp.Error {
		case StatusMailClosed:
			return nil, &PollError{Status: StatusMailClosed, Err: errors.New(msg)}
		case StatusPermDenied:
			return nil, &PollError{Status: StatusPermDenied, Err: errors.New(msg)}
		case StatusAccountErr:
			return nil, &PollError{Status: StatusAccountErr, Err: errors.New(msg)}
		default:
			return nil, &PollError{Status: StatusError, Err: errors.New(msg)}
		}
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

func isPgrepNotRunning(err error, stderr []byte) bool {
	if err == nil {
		return false
	}
	if len(bytes.TrimSpace(stderr)) == 0 && strings.Contains(strings.ToLower(err.Error()), "exit status 1") {
		return true
	}
	return false
}

func classifyOsascriptError(err error, stderr []byte) error {
	combined := strings.ToLower(string(stderr) + " " + err.Error())
	switch {
	case strings.Contains(combined, "-1743") || strings.Contains(combined, "not authorized to send apple events"):
		return &PollError{Status: StatusPermDenied, Err: errors.New("macOS Automation permission denied for Mail.app (-1743)")}
	case strings.Contains(combined, "-1728") || strings.Contains(combined, "can't get account") || strings.Contains(combined, "can't get mailbox"):
		return &PollError{Status: StatusAccountErr, Err: errors.New("Mail.app account or mailbox unavailable")}
	default:
		detail := strings.TrimSpace(string(stderr))
		if detail == "" {
			detail = err.Error()
		}
		return &PollError{Status: StatusError, Err: errors.New(detail)}
	}
}

// mailQueryJXA is a static, read-only JXA script executed by osascript with structured JSON filters in argv[0].
// It checks Mail.running() before accessing Mail, never modifies any mailbox, never opens denied/ORLEN accounts,
// applies deny-lists before allow-lists in memory, and returns ONLY RFC Message-IDs and received timestamps.
const mailQueryJXA = `function run(argv) {
  const cfg = JSON.parse(argv[0]);
  const lower = (s) => String(s || "").trim().toLowerCase();
  const targetAccount = lower(cfg.account);
  const neverAccounts = (cfg.never_accounts || []).map(lower);
  if (!targetAccount || targetAccount === "orlen" || neverAccounts.indexOf(targetAccount) !== -1) {
    return JSON.stringify({error: "account_denied", detail: "configured account is denied"});
  }

  const Mail = Application("Mail");
  if (!Mail.running()) {
    return JSON.stringify({error: "mail_closed", detail: "Mail.app is not running"});
  }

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
    return JSON.stringify({error: "account_unavailable", detail: "account not found or disabled in Mail.app"});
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

  const matchSender = (rawSender) => {
    const addr = extractEmail(rawSender);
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
    return JSON.stringify({error: "account_unavailable", detail: "no configured source mailbox found"});
  }

  const out = [];
  const seen = {};
  for (let b = 0; b < matchedBoxes.length; b++) {
    const msgs = matchedBoxes[b].messages();
    for (let m = 0; m < msgs.length; m++) {
      const msg = msgs[m];
      if (!matchSender(msg.sender())) {
        continue;
      }
      const mid = String(msg.messageId() || "").trim();
      if (!mid || seen[mid]) {
        continue;
      }
      seen[mid] = true;
      let recv = "";
      try {
        const dt = msg.dateReceived();
        if (dt && typeof dt.toISOString === "function") {
          recv = dt.toISOString();
        }
      } catch (_) {}
      out.push({id: mid, received_at: recv});
    }
  }
  return JSON.stringify({messages: out});
}
`
