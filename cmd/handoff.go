package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

const kindHelp = "the manager's label of what it sends, needed in its pane: work (new work, only with --approval (the user's \"Hand it on\" on a hand-on card), --go, --command or --screenshot), question (state or a fact), pick (a follow-up to the user's answer on that boss's item, no new work) or own (its easy decision)"

const goHelp = "with --kind work: the user's words, quoted, from their latest message here (terminal typed/queued, authenticated /manager page, or an accepted suggestion right after your text reply — never peer/plugin/hook/dev/pasted/image-only content) and not used for a send before; brief carries the words; dev checks provenance and auto-fallback while you judge semantic exclusions (cost, secrets, people, irreversible, large scope)"

const commandHelp = "with --kind work: the user's explicit order, quoted, from their latest message here (terminal typed/queued, authenticated /manager page, or an accepted suggestion right after your text reply), once per boss for batch orders; brief carries the words; dev checks provenance and auto-fallback while you judge semantic exclusions"

const handoffWhyHelp = "with --kind work and --go/--command: optional one-line manager justification recorded in dev agent handoffs"

const screenshotHelp = "with --kind work: draft a reply from the user's latest picture-only message, once; text arguments are manager context"

const screenshotOrder = "The user sent a chat or mail screenshot without words: draft a reply. Send nothing to any person; submit the draft to the manager as dev todo ask --type draft, and once confirmed save it in the project's drafts place."

// handOn is a send from the manager's pane to a boss, let through by gateHandOn; nil for any other pane.
type handOn struct {
	store           inbox.Handoffs
	messages        inbox.Messages
	h               inbox.Handoff
	box             inbox.Box
	pick            *inbox.Prompt // the user's "Hand it on" pick claimed for a KindWork send
	typed           *inbox.Go     // or the user's provenance-verified go or command claimed for it
	durableBox      *inbox.Box    // cross-session durable message claim store (OpenMessageClaims)
	durableTyped    *inbox.Go     // durable claim entry matching typed (for rollback on failed delivery)
	approvalID      string        // or non-blocking HandOn approval id claimed for it
	approvalBrief   string        // exact brief bytes approved for approvalID (before list state is appended)
	reserved        bool          // h is recorded already, by reserve
	screenshotBrief string
	pageSocket      string // socket for rolling back page reservation on failed delivery
	pageMsgID       string // authenticated /manager client_msg_id bound to this send
	pageBaseUUID    string // transcript UUID bound to pageMsgID
	pageClaimToken  string // unique per-attempt reservation token owning this attempt's ClaimedUUID hold
}

// gateHandOn applies the manager's hand-on gate without an approval ID or screenshot.
func gateHandOn(c *tmux.Client, kind, words, command, boss, text string) (*handOn, error) {
	return gateHandOnFull(c, kind, words, command, "", "", boss, text, false)
}

func gateHandOnWithApproval(c *tmux.Client, kind, words, command, approvalID, boss, text string, screenshot bool) (*handOn, error) {
	return gateHandOnFull(c, kind, words, command, approvalID, "", boss, text, screenshot)
}

func gateHandOnFull(c *tmux.Client, kind, words, command, approvalID, why, boss, text string, screenshot bool) (*handOn, error) {
	switch {
	case screenshot && kind != inbox.KindWork:
		return nil, errors.New("--screenshot goes with --kind work")
	case screenshot && (words != "" || command != "" || approvalID != ""):
		return nil, errors.New("--screenshot cannot be combined with --go, --command or --approval")
	case words != "" && command != "":
		return nil, errors.New("--go or --command, not both")
	case approvalID != "" && (words != "" || command != ""):
		return nil, errors.New("--approval cannot be combined with --go or --command")
	case approvalID != "" && kind != inbox.KindWork:
		return nil, errors.New("--approval goes with --kind work")
	case words != "" && kind != inbox.KindWork:
		return nil, errors.New("--go goes with --kind work")
	case command != "" && kind != inbox.KindWork:
		return nil, errors.New("--command goes with --kind work")
	case command != "" && !inbox.Quotes(text, command):
		return nil, errors.New("--command: the brief doesn't carry the user's words word for word: " + inbox.PutUpCard)
	case words != "" && !inbox.Quotes(text, words):
		return nil, errors.New("--go: the brief doesn't carry the user's words word for word: " + inbox.PutUpCard)
	case why != "" && words == "" && command == "":
		return nil, errors.New("--why goes with --go or --command")
	}
	var self inbox.Boss
	manager := false
	verifiedNonManagerBoss := false
	pane := os.Getenv("TMUX_PANE")
	if pane != "" {
		b, ok, err := inbox.Coordinator(c, pane)
		switch {
		case err == nil:
			self, manager = b, ok && b.Name == inbox.Manager
			verifiedNonManagerBoss = ok && b.Name != inbox.Manager
		// A pane this tmux server can't find (TMUX_PANE from another server) is no manager's
		case strings.Contains(err.Error(), "can't find pane"):
		// Only the manager's pane is gated: a lookup failing elsewhere doesn't stop a boss's own sends
		case kind != "" || inManager(c, pane):
			return nil, fmt.Errorf("checking for the manager's pane: %w", err)
		}
	}
	if !manager {
		if os.Getenv(agent.CodexManagerEnv) != "" {
			return nil, errors.New("refused in the Codex manager: cannot verify manager coordinator pane")
		}
		if !verifiedNonManagerBoss {
			if isMgr, cerr := callerIsCodexManager(c, "hand-on gate"); cerr != nil || isMgr {
				return nil, errors.New("refused in the Codex manager: cannot verify manager coordinator pane")
			}
		}
	}
	switch {
	case !manager && kind == "":
		return nil, nil
	case !manager:
		return nil, errors.New("--kind is the manager's: only in its coordinator pane")
	case kind == "":
		return nil, fmt.Errorf("the manager's sends to a boss need --kind %s: work only on the user's %q on a hand-on card (--approval <id>), their typed go (--go), their plain command (--command) or a screenshot draft (--screenshot)", strings.Join(inbox.Kinds, "|"), inbox.HandItOn)
	case !slices.Contains(inbox.Kinds, kind):
		return nil, fmt.Errorf("--kind %s: one of %s", kind, strings.Join(inbox.Kinds, ", "))
	}
	socket, err := inbox.Socket(c)
	if err != nil {
		return nil, err
	}
	store, err := inbox.OpenHandoffs(socket)
	if err != nil {
		return nil, err
	}
	messages, err := inbox.OpenMessages(socket)
	if err != nil {
		return nil, err
	}
	session, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(boss), "#{session_id}-#{session_created}")
	if err != nil {
		return nil, err
	}
	g := &handOn{store: store, messages: messages, box: self.Box, h: inbox.Handoff{Kind: kind, Boss: boss, Line: inbox.FirstLine(text),
		Brief: strings.TrimSpace(text), Sum: inbox.TextSum(text), Session: strings.TrimSpace(session)}}
	codexManager, cerr := isCodexManagerHandoffPane(c, pane)
	if cerr != nil {
		return nil, cerr
	}
	if codexManager {
		if kind != inbox.KindWork {
			return nil, fmt.Errorf("--kind %s: refused in the Codex manager (free-form handoffs require a verified hand-on card): %s and use --kind work --approval <id>", kind, inbox.PutUpCard)
		}
		if approvalID == "" {
			switch {
			case command != "":
				return nil, fmt.Errorf("--command: unavailable on %s (Claude transcript provenance doesn't apply): %s and use --approval <id>", agent.Codex, inbox.PutUpCard)
			case words != "":
				return nil, fmt.Errorf("--go: unavailable on %s (Claude transcript provenance doesn't apply): %s and use --approval <id>", agent.Codex, inbox.PutUpCard)
			case screenshot:
				return nil, fmt.Errorf("--screenshot: unavailable on %s (Claude transcript provenance doesn't apply): %s and use --approval <id>", agent.Codex, inbox.PutUpCard)
			default:
				return nil, fmt.Errorf("--kind work: refused in the Codex manager without a verified hand-on card: %s and use --approval <id>", inbox.PutUpCard)
			}
		}
	}
	if kind != inbox.KindWork {
		return g, nil
	}
	if approvalID != "" {
		appr, err := store.ClaimApproval(approvalID, boss, text, time.Now())
		if err != nil {
			return nil, err
		}
		g.approvalID = appr.ID
		g.approvalBrief = text
		g.h.Go = "approval:" + appr.ID
		return g, nil
	}
	if words != "" || command != "" || screenshot {
		flagName := "--go"
		if command != "" {
			flagName = "--command"
		} else if screenshot {
			flagName = "--screenshot"
		}
		isAgyPane := inbox.IsAgyManagerPane(c, pane)
		rawPane, err := c.Run("display-message", "-p", "-t", pane, "#{@agent_transcript}\x1f#{@agent_session}\x1f#{@agent_cmd}\x1f#{pane_current_command}\x1f#{"+inbox.OptAgyPrompt+"}\x1f#{"+inbox.OptAgyInit+"}")
		if err != nil {
			return nil, err
		}
		fields := strings.Split(strings.TrimSuffix(rawPane, "\n"), "\x1f")
		field := func(i int) string {
			if i < len(fields) {
				return strings.TrimSpace(fields[i])
			}
			return ""
		}
		transcript, convID := field(0), field(1)
		agentCmd, paneCmd, agyPrompt, agyInit := field(2), field(3), field(4), field(5)
		nonClaude := nonClaudeManagerKind(agentCmd, paneCmd, agyPrompt, agyInit, os.Getenv(agent.MarkerEnv))
		if nonClaude == "" && isAgyPane {
			nonClaude = agent.Agy
		}
		// Hard dev-enforced fallback: codex stays fully refused, and agy refuses --screenshot (images stay on
		// hand-on cards). For --go and --command on agy, only authenticated /manager page messages (SourcePage)
		// are allowed below — never terminal input (zero fallback to SourceTyped).
		switch {
		case nonClaude == agent.Codex:
			return nil, fmt.Errorf("%s: unavailable on %s (Claude transcript provenance doesn't apply): %s and use --approval <id>", flagName, nonClaude, inbox.PutUpCard)
		case nonClaude == agent.Agy && screenshot:
			return nil, fmt.Errorf("--screenshot: unavailable on agy (images stay on hand-on cards): %s and use --approval <id>", inbox.PutUpCard)
		}
		isAgy := nonClaude == agent.Agy
		// Hard dev-enforced auto-fallback / manual policy check: when RequireCards is active, ALL no-card work sends
		// (--go, --command, and --screenshot) require an explicit hand-on approval card (--approval <id>).
		if policy, _, perr := store.EffectivePolicy(time.Now()); perr != nil {
			return nil, perr
		} else if policy.RequireCards {
			reason := policy.Reason
			if reason == "" {
				reason = "hand-on cards required"
			}
			return nil, fmt.Errorf("%s: selective card-skipping is disabled (%s): %s and use --approval <id>", flagName, reason, inbox.PutUpCard)
		}
		if screenshot {
			shot, pics, err := inbox.LatestScreenshot(transcript, socket, convID)
			if err != nil {
				return nil, err
			}
			claims, err := inbox.OpenScreenshotClaims()
			if err != nil {
				return nil, err
			}
			if err := claims.ClaimScreenshot(shot); err != nil {
				return nil, fmt.Errorf("--screenshot: %w", err)
			}
			g.box, g.typed, g.h.Kind = claims, &shot, inbox.Screenshot
			paths, err := inbox.SavePictures(shot, pics, time.Now())
			if err != nil {
				return nil, errors.Join(fmt.Errorf("--screenshot: saving the pictures for the boss: %w", err), g.done(false, time.Now()))
			}
			g.screenshotBrief = screenshotBrief(paths, text)
			g.h.Line, g.h.Brief, g.h.Sum = screenshotOrder, g.screenshotBrief, inbox.TextSum(g.screenshotBrief)
			return g, nil
		}
		recorded, flag := inbox.TypedGo, "--go"
		if command != "" {
			recorded, flag, words = inbox.Command, "--command", command
		}
		var typed inbox.Go
		if isAgy {
			if command != "" {
				typed, err = inbox.LatestAgyCommand(transcript, convID, words)
			} else {
				typed, err = inbox.LatestAgyGo(transcript, convID, words)
			}
		} else if command != "" {
			typed, err = inbox.LatestCommand(transcript, words)
		} else {
			typed, err = inbox.LatestGo(transcript, words)
		}
		if err != nil {
			return nil, err
		}
		baseUUID := typed.UUID
		// A command may name several bosses ("continue all work"): spent once per boss, a go once.
		claimKey := baseUUID
		if command != "" {
			claimKey = baseUUID + " " + boss
		}
		// Resolve /manager page provenance: authenticated page sends (paired device + manager scope + exact canonical
		// text + non-uncertain + offset/UUID bound + not replayed — including non-empty user text with attached
		// image(s)) pass with Source="page"; image-only, unverified, changed, unaccounted web sends, or replayed page
		// sends fail closed and never fall through to terminal provenance. On agy, ONLY Source="page" is permitted;
		// on Claude, any message carrying an image (or local image path) also strictly requires Source="page" (zero
		// fallback to SourceTyped or SourceSuggestion).
		hasImage := typed.HasImage || inbox.ContainsImagePath(typed.RawText)
		if !isAgy && hasImage && typed.Source == inbox.SourceSuggestion {
			return nil, fmt.Errorf("%s: messages with images can only skip a hand-on card when sent from authenticated /manager (accepted suggestions with images stay on a hand-on card): %s and use --approval <id>", flag, inbox.PutUpCard)
		}
		if isAgy || typed.Source != inbox.SourceSuggestion {
			rec, tok, perr := inbox.ClaimPageUserSend(socket, inbox.PageMatchInput{
				ConversationID:         convID,
				RawText:                typed.RawText,
				CleanedText:            typed.Text,
				BaseUUID:               baseUUID,
				MsgAt:                  typed.At,
				HasImage:               hasImage,
				Offset:                 typed.Offset,
				PrevHumanOffset:        typed.PrevHumanOffset,
				PriorHumans:            typed.PriorHumans,
				PageNonce:              typed.PageNonce,
				RequirePageCorrelation: isAgy,
				AllowPageTextWithImage: true,
			})
			if perr != nil {
				return nil, fmt.Errorf("%s: %w: %s and use --approval <id>", flag, perr, inbox.PutUpCard)
			}
			if rec != nil {
				typed.Source = inbox.SourcePage
				typed.PageMsgID = rec.ClientMsgID
				typed.PageDevice = rec.DeviceID
				g.pageSocket = socket
				g.pageMsgID = rec.ClientMsgID
				g.pageBaseUUID = baseUUID
				g.pageClaimToken = tok
			} else if isAgy {
				return nil, fmt.Errorf("%s: on agy only authenticated /manager page messages can skip a hand-on card (no matching /manager send for this turn): %s and use --approval <id>", flag, inbox.PutUpCard)
			} else if hasImage {
				return nil, fmt.Errorf("%s: messages with images can only skip a hand-on card when sent from authenticated /manager (no matching /manager send for this turn): %s and use --approval <id>", flag, inbox.PutUpCard)
			}
		}
		typed.UUID = claimKey
		if spent, herr := store.HasSpentMessage(baseUUID, boss, command != ""); herr != nil {
			if g.pageMsgID != "" && g.pageClaimToken != "" {
				_ = inbox.UnclaimPageUserSend(g.pageSocket, g.pageMsgID, g.pageBaseUUID, g.pageClaimToken)
			}
			return nil, fmt.Errorf("%s: %w", flag, herr)
		} else if spent {
			if g.pageMsgID != "" && g.pageClaimToken != "" {
				_ = inbox.UnclaimPageUserSend(g.pageSocket, g.pageMsgID, g.pageBaseUUID, g.pageClaimToken)
			}
			return nil, fmt.Errorf("%s: the user's latest message was used for a send already%s", flag, ": "+inbox.PutUpCard)
		}
		durableBox, derr := inbox.OpenMessageClaims()
		if derr != nil {
			if g.pageMsgID != "" && g.pageClaimToken != "" {
				_ = inbox.UnclaimPageUserSend(g.pageSocket, g.pageMsgID, g.pageBaseUUID, g.pageClaimToken)
			}
			return nil, fmt.Errorf("%s: %w", flag, derr)
		}
		// Check both conversation-scoped key and legacy raw claimKey (migrated from pre-upgrade session GoSpent).
		rawDurable := typed
		if convID != "" {
			if err := durableBox.ClaimGoForever(rawDurable); err != nil {
				if g.pageMsgID != "" && g.pageClaimToken != "" {
					_ = inbox.UnclaimPageUserSend(g.pageSocket, g.pageMsgID, g.pageBaseUUID, g.pageClaimToken)
				}
				return nil, fmt.Errorf("%s: %w", flag, err)
			}
			_ = durableBox.UnclaimGo(rawDurable)
		}
		durableGo := typed
		durableGo.UUID = inbox.DurableClaimKey(convID, claimKey)
		if err := durableBox.ClaimGoForever(durableGo); err != nil {
			if g.pageMsgID != "" && g.pageClaimToken != "" {
				_ = inbox.UnclaimPageUserSend(g.pageSocket, g.pageMsgID, g.pageBaseUUID, g.pageClaimToken)
			}
			return nil, fmt.Errorf("%s: %w", flag, err)
		}
		if err := self.Box.ClaimGo(typed); err != nil {
			_ = durableBox.UnclaimGo(durableGo)
			if g.pageMsgID != "" && g.pageClaimToken != "" {
				_ = inbox.UnclaimPageUserSend(g.pageSocket, g.pageMsgID, g.pageBaseUUID, g.pageClaimToken)
			}
			return nil, fmt.Errorf("%s: %w", flag, err)
		}
		g.typed = &typed
		g.durableBox = &durableBox
		g.durableTyped = &durableGo
		g.h.Kind = recorded
		g.h.Go = words
		g.h.Source = typed.Source
		g.h.MsgUUID = baseUUID
		g.h.PageMsgID = typed.PageMsgID
		g.h.Why = strings.TrimSpace(why)
		g.h.At = time.Now().Unix()
		captureBossAssignment(c, boss, &g.h)
		// Allocate H<n> before delivery (Pending=true) so the handoff ID is carried through delivery, active turn,
		// and child worker assignments; Sent finalizes it or Drop removes it if nothing reaches the boss.
		saved, rerr := store.ReserveNoCard(g.h)
		if rerr != nil {
			_ = self.Box.UnclaimGo(typed)
			if g.durableBox != nil && g.durableTyped != nil {
				_ = g.durableBox.UnclaimGo(*g.durableTyped)
			}
			if g.pageMsgID != "" && g.pageClaimToken != "" {
				_ = inbox.UnclaimPageUserSend(g.pageSocket, g.pageMsgID, g.pageBaseUUID, g.pageClaimToken)
			}
			if errors.Is(rerr, inbox.ErrMessageSpent) {
				return nil, fmt.Errorf("%s: %s: %s", flag, rerr.Error(), inbox.PutUpCard)
			}
			return nil, rerr
		}
		g.h = saved
		g.reserved = true
		return g, nil
	}
	// The latest pick, typed messages since or not; no pick yet: the latest typed message, which handOnPick refuses
	p, err := self.Box.LatestPick()
	if err == nil && p == nil {
		p, err = self.Box.UserPrompt()
	}
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, fmt.Errorf("--kind work: the user hasn't picked %q here yet: %s, then --approval <id>", inbox.HandItOn, inbox.PutUpCard)
	}
	if err := handOnPick(p, boss, text); err != nil {
		return nil, g.refused(p, err)
	}
	if p.Spent {
		return nil, errors.New("--kind work: the user's latest pick was used already: " + inbox.PutUpCard)
	}
	if err := self.Box.ClaimPick(*p, -1); err != nil {
		return nil, g.refused(p, fmt.Errorf("--kind work: %w", err))
	}
	g.pick = p
	return g, nil
}

// captureBossAssignment records the target boss's baseline prompt count, conversation ID, and pre-existing child
// workers before a no-card handoff goes out so /stop only interrupts confirmed work started by this handoff.
func captureBossAssignment(c *tmux.Client, boss string, h *inbox.Handoff) {
	if c == nil || boss == "" || h == nil {
		return
	}
	bossAgent, err := control.Resolve(c, boss)
	if err != nil {
		return
	}
	if st, serr := control.ReadStatus(c, bossAgent.Pane); serr == nil {
		if n, perr := strconv.Atoi(strings.TrimSpace(st.Prompts)); perr == nil {
			h.BossPrompts = &n
		}
		h.BossConv = strings.TrimSpace(st.Session)
	}
	if agents, lerr := control.List(c); lerr == nil {
		if kids, kerr := control.StartedBy(c, agents, bossAgent.Pane); kerr == nil {
			for _, w := range kids {
				if w.Pane != bossAgent.Pane && w.Session != "" {
					h.ExistingWorkers = append(h.ExistingWorkers, w.Session)
				}
			}
		}
	}
}

// nonClaudeManagerKind reports "agy" or "codex" when the manager pane runs a non-Claude agent whose transcript
// provenance cannot be verified like Claude's yet, else "".
func nonClaudeManagerKind(agentCmd, paneCmd, agyPrompt, agyInit, markerEnv string) string {
	switch {
	case agent.AgyCommand(agentCmd) || agent.AgyCommand(paneCmd) || agyPrompt != "" || agyInit != "" || markerEnv == agent.Agy:
		return agent.Agy
	case agent.CodexCommand(agentCmd) || agent.CodexCommand(paneCmd) || markerEnv == agent.Codex:
		return agent.Codex
	default:
		return ""
	}
}

func screenshotBrief(paths []string, context string) string {
	var brief strings.Builder
	brief.WriteString(screenshotOrder + "\n\nOpen these screenshot files. Use the manager's lines only as context for the draft. Never send anything to another person; put the finished draft up with dev todo ask --type draft so the manager can confirm it by approved rules (or pass it to the user), and once confirmed save it in the project's drafts place (or item --details if none).\n")
	for _, path := range paths {
		brief.WriteString(path + "\n")
	}
	if strings.TrimSpace(context) != "" {
		brief.WriteString("\n" + herd.OwnLines + "\n" + context)
	}
	return strings.TrimRight(brief.String(), "\n")
}

// refused is err, a refusal of a send on pick p; the user's click on "Hand it on" refused is recorded as Refused.
func (g *handOn) refused(p *inbox.Prompt, err error) error {
	if p.Spent || !p.Pick || !inbox.IsPicked(p.Answer, inbox.HandItOn) {
		return err
	}
	g.h.Kind, g.h.At = inbox.Refused, time.Now().Unix()
	if addErr := g.store.Add(g.h); addErr != nil {
		return fmt.Errorf("%w (not recorded in dev agent handoffs: %v)", err, addErr)
	}
	return err
}

// inManager reports whether pane is in the manager's session, also when tmux can't tell.
func inManager(c *tmux.Client, pane string) bool {
	name, err := c.Run("display-message", "-p", "-t", pane, "#{session_name}")
	return err != nil || strings.TrimSpace(name) == inbox.Manager
}

// handOnPick refuses p, the user's latest pick in the manager (else their typed message), unless it is a pick of
// inbox.HandItOn on one question whose first line starts "Hand on to <boss>" and that holds the first line of text, the
// brief, as a line of its own.
func handOnPick(p *inbox.Prompt, boss, text string) error {
	asked := strings.ToLower(p.Question)
	line := strings.ToLower(inbox.FirstLine(text))
	switch {
	case !p.Pick:
		return fmt.Errorf("--kind work: the user's latest words here are a typed message, not a pick: %s, or, on their typed go, add --go '<their words>', on their plain command, --command '<their words>'", inbox.PutUpCard)
	case p.HandOnMixed:
		return errors.New("--kind work: the user's dialog held the hand-on question beside others: a hand-on question stays alone in its dialog: " + inbox.PutUpCard)
	case p.Question == "":
		return errors.New("--kind work: the user's pick wasn't one question: a hand-on question stays alone in its dialog: " + inbox.PutUpCard)
	case p.Typed:
		return fmt.Errorf("--kind work: the user typed %q under Other: a correction: revise and %s", p.Answer, inbox.PutUpCard)
	case inbox.IsPicked(p.Answer, inbox.DropIt):
		return fmt.Errorf("--kind work: the user picked %q: not handed on", inbox.DropIt)
	case !inbox.IsPicked(p.Answer, inbox.HandItOn):
		return fmt.Errorf("--kind work: the user answered %q, not %q: revise and %s", p.Answer, inbox.HandItOn, inbox.PutUpCard)
	case line == "":
		return errors.New("--kind work: the brief is empty")
	case !handOnTo(inbox.FirstLine(asked), strings.ToLower(boss)) || !slices.ContainsFunc(strings.Split(asked, "\n"), func(l string) bool { return inbox.FirstLine(l) == line }):
		return fmt.Errorf("--kind work: the user's pick was for %q, not %s %q", p.Question, boss, inbox.FirstLine(text))
	}
	return nil
}

// handOnTo reports whether line, lower case, starts "hand on to <boss>" with boss a whole word: not "boss-devops" for boss-dev.
func handOnTo(line, boss string) bool {
	return regexp.MustCompile(`^hand on to ` + regexp.QuoteMeta(boss) + `([^a-z0-9_-]|$)`).MatchString(line)
}

// stoppedBeforeDelivery checks whether a reserved no-card handoff was already stopped via /stop before pasting.
// When stopped, it confirms the false-start record without releasing the spent user message claim.
func (g *handOn) stoppedBeforeDelivery() (bool, error) {
	if g == nil || !g.h.IsNoCardWork() || g.h.ID == "" {
		return false, nil
	}
	stopped, err := g.store.IsStopped(g.h.ID)
	if err != nil || !stopped {
		return false, err
	}
	if cerr := g.store.ConfirmStoppedBeforeDelivery(g.h.ID); cerr != nil {
		return true, cerr
	}
	g.h.Pending = false
	return true, nil
}

// reconcileStoppedAfterSend re-checks IsStopped after a no-card send completes so a /stop that raced after the
// delivery filter or paste (while Pending) immediately cancels/interrupts or queues a stop note.
func (g *handOn) reconcileStoppedAfterSend(c *tmux.Client, errOut io.Writer, now time.Time) {
	if g == nil || !g.h.IsNoCardWork() || g.h.ID == "" {
		return
	}
	stopped, err := g.store.IsStopped(g.h.ID)
	if err != nil {
		if errOut != nil {
			fmt.Fprintf(errOut, "⚠ dev: checking stop state for #%s after send failed: %v\n", g.h.ID, err)
		}
		return
	}
	if !stopped {
		return
	}
	sock, serr := inbox.Socket(c)
	if serr != nil || sock == "" {
		if errOut != nil {
			fmt.Fprintf(errOut, "⚠ dev: #%s was stopped during send, but resolving tmux socket for stop reconciliation failed: %v\n", g.h.ID, serr)
		}
		return
	}
	if _, rerr := inbox.StopHandoff(c, sock, g.h.ID, "/stop", now); rerr != nil && errOut != nil {
		fmt.Fprintf(errOut, "⚠ dev: #%s was stopped during send, but stop reconciliation failed: %v\n", g.h.ID, rerr)
	}
}

// directSendError wraps err with g.reached only when sent is true; a blocked send that never pasted returns err as-is.
func (g *handOn) directSendError(err error, sent bool) error {
	if err == nil || !sent {
		return err
	}
	return g.reached(err)
}

// done records the send, or gives back its claimed pick/go/page reservation when nothing reached the boss.
func (g *handOn) done(sent bool, now time.Time) error {
	if g == nil {
		return nil
	}
	if sent {
		g.h.At = now.Unix()
		if g.reserved {
			if err := g.store.Sent(g.h); err != nil {
				return fmt.Errorf("sent to %s, its record in dev agent handoffs still says it is being sent (don't resend): %w", g.h.Boss, err)
			}
			g.h.Pending = false
			return nil
		}
		saved, err := g.store.AddRecord(g.h)
		if err != nil {
			return fmt.Errorf("sent to %s, not recorded in dev agent handoffs (don't resend): %w", g.h.Boss, err)
		}
		g.h = saved
		return nil
	}
	var errs []error
	stoppedBeforeSend := false
	if g.h.IsNoCardWork() && g.h.ID != "" {
		if stopped, serr := g.store.IsStopped(g.h.ID); serr == nil && stopped {
			stoppedBeforeSend = true
		}
	}
	if g.reserved {
		if err := g.store.Drop(g.h); err != nil {
			errs = append(errs, fmt.Errorf("not sent (nothing reached %s), and its record in dev agent handoffs couldn't be dropped: a resend within %s is refused: %w", g.h.Boss, inbox.Span(inbox.ResendWindow), err))
		}
	}
	if g.approvalID != "" {
		if err := g.store.ReleaseApproval(g.approvalID); err != nil {
			errs = append(errs, fmt.Errorf("not sent, and approval %s couldn't be released: %w", g.approvalID, err))
		}
	}
	if g.pick != nil {
		if err := g.box.Unclaim(*g.pick, -1); err != nil {
			errs = append(errs, fmt.Errorf("not sent, and the user's pick couldn't be given back: %s: %w", inbox.PutUpCard, err))
		}
	}
	if g.typed != nil && !stoppedBeforeSend {
		if err := g.box.UnclaimGo(*g.typed); err != nil {
			errs = append(errs, fmt.Errorf("not sent, and the user's message couldn't be given back: %s: %w", inbox.PutUpCard, err))
		}
		if g.durableBox != nil && g.durableTyped != nil {
			if derr := g.durableBox.UnclaimGo(*g.durableTyped); derr != nil {
				errs = append(errs, fmt.Errorf("not sent, and the durable message claim couldn't be released: %w", derr))
			}
		}
		if g.pageMsgID != "" && g.pageClaimToken != "" {
			if perr := inbox.UnclaimPageUserSend(g.pageSocket, g.pageMsgID, g.pageBaseUUID, g.pageClaimToken); perr != nil {
				errs = append(errs, fmt.Errorf("not sent, and the /manager message record couldn't be released: %w", perr))
			}
		}
	}
	return errors.Join(errs...)
}

// printNotice prints the one-line user notice with handoff ID and /stop hint for no-card work sends.
func (g *handOn) printNotice(out io.Writer) {
	if g == nil || !g.h.IsNoCardWork() || g.h.ID == "" {
		return
	}
	fmt.Fprintln(out, inbox.FormatNoCardNotice(g.h))
}

// reserve records the manager's ungated send before it goes, refused when the same text went to the same boss within
// inbox.ResendWindow; work has already claimed its approval.
func (g *handOn) reserve(text string, now time.Time) error {
	if g == nil || g.pick != nil || g.typed != nil || g.approvalID != "" {
		return nil
	}
	g.h.At = now.Unix()
	h, ok, err := g.store.Reserve(g.h)
	switch {
	case err != nil:
		return fmt.Errorf("checking dev agent handoffs for a resend: %w", err)
	case !ok:
		return g.resent(h, now)
	}
	g.h, g.reserved = h, true
	return nil
}

// resent refuses g's send, whose text went to its boss as was: still on its way, cut off, or there, then naming the
// boss's reply to it when it has one.
func (g *handOn) resent(was inbox.Handoff, now time.Time) error {
	boss, at := g.h.Boss, time.Unix(was.At, 0)
	ago := inbox.Span(now.Sub(at))
	switch {
	case was.Pending && now.Sub(at) <= inbox.SendingFor:
		return fmt.Errorf("the same text is being sent to %s now (--kind %s, %q): check again in a minute, don't send it meanwhile", boss, was.Kind, was.Line)
	case was.Pending:
		return fmt.Errorf("a send of the same text to %s %s ago (--kind %s, %q) was cut off, so it may be there or not: look first (dev agent read %s, dev agent messages); not there: it can go again from %s",
			boss, ago, was.Kind, was.Line, boss, at.Add(inbox.ResendWindow+time.Minute).Format("15:04"))
	}
	where := "it reached its pane or inbox, or the file of a full one (dev agent read " + boss + ", dev agent messages)"
	reply, ok, err := g.messages.Answer(inbox.Manager, boss, was.Sum, was.At)
	switch {
	case err != nil:
		where += " (its reply not looked up: " + err.Error() + ")"
	case ok:
		where = fmt.Sprintf("%s replied in %s (dev agent messages): %q", boss, reply.ID, ansi.Truncate(oneLine(reply.Text), 100, "…"))
	}
	return fmt.Errorf("the same text went to %s %s ago (--kind %s, %q): %s: don't send it again; something new: say what changed", boss, ago, was.Kind, was.Line, where)
}

// receipt is what a send that reached boss prints: "received by <boss>" for the manager's, so it doesn't send it
// again, else "sent to <boss>".
func (g *handOn) receipt(boss string) string {
	if g == nil {
		return "sent to " + boss
	}
	return "received by " + boss
}

// listBlock is dev's block for a hand-on of work (a claimed pick, go or command): the target boss's list state, read
// now, which the send appends to the brief and prints once it went; "" for any other send.
func (g *handOn) listBlock(stderr io.Writer, now time.Time) (string, error) {
	if g == nil || g.pick == nil && g.typed == nil && g.approvalID == "" {
		return "", nil
	}
	boss := g.h.Boss
	unread := func(err error) error {
		return fmt.Errorf("--kind work: reading %s's list for the brief: %w", boss, err)
	}
	s, closed, err := listStore(boss, false, stderr)
	if err != nil {
		return "", unread(err)
	}
	l, err := s.Read(now)
	if err != nil {
		return "", unread(err)
	}
	if closed {
		l.MarkBossClosed()
	}
	setStatus(s, l, boss, closed, stderr)
	return listState(boss, l, now), nil
}

// withListState appends g's listBlock, returned for printBlock, to text; a non-nil check can refuse the result.
func withListState(stderr io.Writer, g *handOn, text string, check func(string) error) (full, block string, err error) {
	if g != nil && g.screenshotBrief != "" {
		text = g.screenshotBrief
	}
	block, err = g.listBlock(stderr, time.Now())
	if err != nil || block == "" {
		if err == nil && g != nil {
			g.h.Brief = strings.TrimSpace(text)
		}
		return text, "", err
	}
	full = text + "\n\n" + block
	if check != nil {
		if err := check(full); err != nil {
			return "", "", fmt.Errorf("--kind work: the brief with dev's list block (%d characters) appended: %w", len([]rune(block)), err)
		}
	}
	if g != nil {
		g.h.Brief = strings.TrimSpace(full)
	}
	return full, block, nil
}

// printBlock prints block, a listBlock, once the brief it was appended to went; nothing for none.
func printBlock(out io.Writer, block string) {
	if block != "" {
		fmt.Fprintln(out, "appended to the brief:\n"+block)
	}
}

// listStateMax is how many open asks, and items in progress, listState names before "+N more".
const listStateMax = 3

// listState is boss's open asks and items in progress on l at now, under dev's own heading.
func listState(boss string, l todo.List, now time.Time) string {
	var asks, progress []todo.Shown
	unread := false
	for _, it := range l.Items {
		onOther := it.On != "" && !todo.Own(it.On, it.Session, boss) && !todo.OnBoss(it.On, it.Session)
		switch {
		case it.OpenAsk(boss):
			asks = append(asks, it)
		case !it.Done && !it.Quiet && it.Column == sidebar.ColumnProgress:
			progress = append(progress, it)
		}
		// SetStatus leaves an open item on someone without a status only when the workers weren't read
		unread = unread || !it.Done && onOther && it.Status == ""
	}
	row := func(name string, items []todo.Shown) string {
		if len(items) == 0 {
			return name + ": none"
		}
		var parts []string
		for _, it := range items[:min(len(items), listStateMax)] {
			part := "#" + strconv.Itoa(it.ID) + " " + ansi.Truncate(oneLine(it.Text), 60, "…")
			if it.On != "" && !todo.Own(it.On, it.Session, boss) && !todo.OnBoss(it.On, it.Session) {
				part += " (on " + it.On + ")"
			}
			parts = append(parts, part)
		}
		if n := len(items) - listStateMax; n > 0 {
			parts = append(parts, fmt.Sprintf("+%d more: dev todo --boss %s", n, boss))
		}
		return name + ": " + strings.Join(parts, "; ")
	}
	block := fmt.Sprintf("%s %s's list at %s:\n%s\n%s", herd.ListStateHeading, boss, now.Format("15:04"), row("Open asks", asks), row("In progress", progress))
	if unread {
		block += "\nWorkers not read: items on them may be missing from In progress"
	}
	return block
}

// oneLine is s as plain text on one line: no escapes or other control characters, which a prompt would type as keys.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, ansi.Strip(s))
	return strings.Join(strings.Fields(s), " ")
}

// reached is err from a send whose text reached the pane anyway, saying so: a reserved send's resend is refused, a
// gated one's pick, go or command is used.
func (g *handOn) reached(err error) error {
	switch {
	case err == nil || g == nil || control.NotSent(err):
		return err
	case g.reserved:
		return fmt.Errorf("%w (the text reached %s's pane: recorded, a resend within %s is refused: read the pane with dev agent read %s; text left in its input box gets Enter there, never a resend)", err, g.h.Boss, inbox.Span(inbox.ResendWindow), g.h.Boss)
	case g.pick == nil && g.typed == nil && g.approvalID == "":
		return err
	}
	return fmt.Errorf("%w (the brief reached %s's pane: recorded in dev agent handoffs, the user's approval, pick, go, command or screenshot is used; read the pane)", err, g.h.Boss)
}

func newAgentHandoffsCmd() *cobra.Command {
	var asJSON, requireCards, allowNoCards bool
	cmd := &cobra.Command{
		Use:   "handoffs",
		Short: "List what the manager sent its bosses by --kind, ungated ones first, with the trial's counts",
		Long: `List what the manager sent its bosses with dev agent prompt/message/reply --kind, ungated kinds (question, pick, own)
first so a mislabel shows, then work (each on the user's "Hand it on" pick or --approval), typed go (work on the user's
words via --go, with its provenance channel: typed, page, or suggestion), command (work on the user's explicit order via
--command, with its channel) and screenshot (a draft on the user's picture-only message, --screenshot), then hand-on cards
that sent nothing (dropped: "Drop it" picked; corrected: answered in the user's own words), chat-closed cards (chat answer,
with channel typed/page/suggestion), and the user's "Hand it on"
clicks the gate refused (refused); newest first in each. The first line counts them (including false starts when present).
--require-cards turns off selective card-skipping and requires hand-on cards for all work sends; --allow-no-cards re-enables
selective skipping and resets the auto-fallback window. --json prints [{id?, kind, at, boss?, line, brief?, go?, source?, msg_uuid?,
page_msg_id?, why?, sum?, session?, pending?, false_start?, stopped_at?, stopped_by?}].`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if requireCards || allowNoCards {
				if err := refuseCodexManager(agentTmux(), "dev agent handoffs"); err != nil {
					return err
				}
			}
			socket, err := inbox.Socket(agentTmux())
			if err != nil {
				return err
			}
			store, err := inbox.OpenHandoffs(socket)
			if err != nil {
				return err
			}
			if requireCards || allowNoCards {
				p, err := store.SetRequireCards(requireCards, "manual", "cli", time.Now())
				if err != nil {
					return err
				}
				if asJSON {
					return printJSON(cmd.OutOrStdout(), p)
				}
				if p.RequireCards {
					fmt.Fprintln(cmd.OutOrStdout(), "hand-on cards are now required for all work sends (selective skipping disabled)")
				} else {
					fmt.Fprintln(cmd.OutOrStdout(), "selective card-skipping enabled (auto-fallback window reset)")
				}
				return nil
			}
			hs, err := store.List()
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(cmd.OutOrStdout(), hs)
			}
			policy, _, _ := store.EffectivePolicy(time.Now())
			printHandoffsWithPolicy(cmd.OutOrStdout(), hs, policy)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print a JSON array (or JSON policy when toggling)")
	cmd.Flags().BoolVar(&requireCards, "require-cards", false, "disable selective card-skipping and require hand-on cards for all work sends")
	cmd.Flags().BoolVar(&allowNoCards, "allow-no-cards", false, "re-enable selective card-skipping and reset the auto-fallback window")
	cmd.MarkFlagsMutuallyExclusive("require-cards", "allow-no-cards")
	return cmd
}

func newAgentStopCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "stop [id]",
		Short: "Stop a no-card handoff (latest active or by ID like H42), mark false_start, and check auto-fallback",
		Long: `Stop a misunderstood no-card work handoff immediately: sends Escape to the target boss and any active workers
it started, queues a stop note instructing it not to touch main, marks the handoff as false_start in dev agent handoffs,
and enables auto-fallback to mandatory hand-on cards once 3 of the last 20 or 2 consecutive no-card handoffs are false starts.
Without an id, stops the most recent active (unstopped) no-card handoff.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := tmux.New()
			if err := refuseCodexManager(c, "dev agent stop"); err != nil {
				return err
			}
			socket, err := inbox.Socket(c)
			if err != nil {
				return err
			}
			id := ""
			if len(args) == 1 {
				id = args[0]
			}
			res, err := inbox.StopHandoff(c, socket, id, "cli", time.Now())
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(cmd.OutOrStdout(), res)
			}
			fmt.Fprintln(cmd.OutOrStdout(), res.Message)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the stop result as JSON")
	return cmd
}

// printHandoffsWithPolicy prints the counts, optional card-requirement policy, and one line per hand-on.
func printHandoffsWithPolicy(out io.Writer, hs []inbox.Handoff, policy inbox.HandOnPolicy) {
	fmt.Fprintln(out, inbox.Tally(hs))
	if policy.RequireCards {
		reason := policy.Reason
		if reason == "" {
			reason = "manual"
		}
		fmt.Fprintf(out, "policy: require cards (%s)\n", reason)
	}
	for _, h := range hs {
		to, words, meta := "", "", ""
		if h.Boss != "" {
			to = " " + h.Boss
		}
		switch {
		case h.Kind == inbox.Command:
			words = fmt.Sprintf(" (command: %q)", h.Go)
		case h.Kind == inbox.ChatAnswer && h.Go != "":
			words = fmt.Sprintf(" (chat: %q)", h.Go)
		case h.Kind == inbox.KindWork && strings.HasPrefix(h.Go, "approval:"):
			words = " (" + h.Go + ")"
		case h.Go != "":
			words = fmt.Sprintf(" (go: %q)", h.Go)
		}
		var tags []string
		if h.ID != "" {
			tags = append(tags, "#"+h.ID)
		}
		if h.Source != "" {
			tags = append(tags, "via "+h.Source)
		}
		if h.FalseStart {
			if h.CancelState != "" && h.CancelState != inbox.CancelConfirmed {
				tags = append(tags, "stopped: false_start ("+h.CancelState+")")
			} else {
				tags = append(tags, "stopped: false_start")
			}
		}
		if len(tags) > 0 {
			meta = " [" + strings.Join(tags, " · ") + "]"
		}
		fmt.Fprintf(out, "%s %s%s: %s%s%s\n", time.Unix(h.At, 0).Format("01-02 15:04"), h.Kind, to, h.Line, words, meta)
	}
}
