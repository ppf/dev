package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/desktop"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
)

func newQuestionCmd() *cobra.Command {
	var page, codex, printFlag bool
	cmd := &cobra.Command{
		Use:   "question",
		Short: "Claude hook (PermissionRequest, PreToolUse of AskUserQuestion): record the dialog's question on its tmux pane (or a desktop app session's hook file)",
		Long: `Claude hook for PermissionRequest and PreToolUse (matcher AskUserQuestion): records what the dialog asks
(AskUserQuestion's questions, or a permission's tool with its command, file or URL) on the pane (@agent_question),
so dev boss's picker and inbox decision notes can show it; in a desktop app session, in its hook file for dev
desktop board (an AskUserQuestion also as a decision). In the manager's pane a hand-on question (a "Hand it on"
option) drops the user's latest prompt and hand-on pick (an item's pick stays), so a dismissed one leaves none to hand on with; each of its
question dialogs is counted by kind (dev todo tally). It never decides: nothing goes to stdout, where Claude reads a decision.

--page is the hook dev gives the workers, bosses and manager it starts (--settings), beside yours: it asks an AskUserQuestion on
the manager page and prints your answer for Claude. With no dev serve, no device that may answer (dev serve questions), the
questions switched off, after a day, or on any error it prints nothing, and the dialog opens in the terminal as without it.

--codex is the Codex hook (PermissionRequest) dev gives Codex workers once trusted and enabled with dev serve approvals codex on:
it asks the approval of a shell command on the manager page and prints your decision, allow or deny, for Codex. --codex --flag
prints the exact -c flag for starting codex once to trust the hook. It prints nothing, and Codex's own dialog opens in the
terminal, for anything else Codex asks (a file change, or a command with a field dev doesn't know), for a command, a reason
or a folder with a character you couldn't see, a no-break space in the command or the folder, a command too long for the
page, outside tmux, for a hook its pane's own Codex doesn't run in that pane's folder, in a dev call's pane, with no dev
serve, no device that may answer approvals, the questions switched off (dev serve questions switch off: it holds for
approvals too), after a day, or on any error.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if printFlag && !codex {
				return errors.New("--flag requires --codex")
			}
			if page {
				askOnPage(cmd)
				return nil
			}
			if codex {
				if printFlag {
					exe, err := codexHookExe()
					if err != nil {
						return err
					}
					_, err = fmt.Fprintln(cmd.OutOrStdout(), codexApprovalFlagText(exe))
					return err
				}
				approveOnPage(cmd)
				return nil
			}
			if os.Getenv("GROK_HOOK_EVENT") != "" { // As in dev state: Grok runs Claude's hooks too.
				return nil
			}
			pane := os.Getenv("TMUX_PANE")
			if pane == "" && !desktop.InApp() {
				return nil
			}
			input, err := io.ReadAll(cmd.InOrStdin())
			if err != nil {
				return err
			}
			if pane == "" {
				dir, err := desktop.HookDir()
				if err == nil {
					err = desktop.RecordQuestion(dir, input, time.Now())
				}
				if err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev question: "+err.Error())
				}
				return nil
			}
			now := time.Now()
			q, ok := agent.HookQuestion(input)
			if !ok {
				return nil
			}
			c := tmux.New()
			if q.Tool == agent.AskUserQuestion && q.Nonce == "" {
				if q.Nonce, err = agent.TakenToTerminal(c, pane, q); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev question: "+err.Error())
				}
			}
			q.EnsureNonce()
			detail, hasDetail := agent.HookQuestionDetail(input, now)
			if hasDetail {
				detail.Nonce = q.Nonce
			}
			nested, err := agent.Nested(c, pane, os.Getenv("CLAUDE_PID"))
			if err == nil && !nested {
				if call, err := inbox.CallPane(c, pane); err != nil || call {
					if err != nil {
						fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev question: "+err.Error())
					}
					return nil
				}
				var detailErr error
				if hasDetail {
					if dir, derr := agent.QuestionDetailDir(); derr == nil {
						sock := agent.TmuxSocketFromEnv()
						if sock == "" || (detail.Event == "PermissionRequest" && detail.PermissionMode == "") {
							if raw, rerr := c.Run("display-message", "-p", "-t", pane, "#{socket_path}\x1f#{"+agent.OptMode+"}"); rerr == nil {
								s, mode, _ := strings.Cut(strings.TrimSuffix(raw, "\n"), "\x1f")
								if sock == "" {
									sock = strings.TrimSpace(s)
								}
								if detail.PermissionMode == "" && strings.TrimSpace(mode) != "" {
									detail.PermissionMode = strings.TrimSpace(mode)
								}
							}
						}
						detailErr = agent.WriteQuestionDetail(dir, sock, pane, detail)
					}
				}
				err = errors.Join(agent.RecordQuestion(c, pane, q), detailErr, inbox.AskingHandOn(c, pane, q))
				// Once a dialog: its PermissionRequest comes too
				if agent.ParseHook(input).Event == "PreToolUse" {
					err = errors.Join(err, inbox.CountDialog(c, pane, q, now))
				}
			}
			if err != nil {
				// A failing hook would show as an error on every dialog
				fmt.Fprintln(cmd.ErrOrStderr(), "❌ dev question: "+err.Error())
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&page, "page", false, "Claude hook (PreToolUse of AskUserQuestion): ask it on the manager page and wait for the answer")
	cmd.Flags().BoolVar(&codex, "codex", false, "Codex hook (PermissionRequest): ask the approval of a shell command on the manager page and wait for the decision")
	cmd.Flags().BoolVar(&printFlag, "flag", false, "with --codex: print the exact -c flag for trusting the hook once in codex")
	cmd.MarkFlagsMutuallyExclusive("page", "codex")
	cmd.MarkFlagsMutuallyExclusive("page", "flag")
	return cmd
}
