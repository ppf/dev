package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
)

func newServeApprovalsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "approvals",
		Short: "Manage agent approval hooks for /manager",
	}
	cmd.AddCommand(newServeApprovalsCodexCmd())
	return cmd
}

func newServeApprovalsCodexCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "codex",
		Short: "Show whether Codex workers start with the /manager approval hook, or turn it on or off",
		Long: `Show whether new Codex workers receive the -c hooks.PermissionRequest flag for /manager approvals,
or turn it on or off. Off by default.

Before turning it on, trust the hook once in Codex: start codex with the flag printed by
dev question --codex --flag, pick "Trust all and continue", and quit. Then run
dev serve approvals codex on in a plain terminal.

on and off are refused in an agent's session and outside a terminal: only the user changes it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return printCodexApprovalStatus(cmd.OutOrStdout())
		},
	}
	cmd.AddCommand(newServeApprovalsCodexSwitchCmd(true), newServeApprovalsCodexSwitchCmd(false))
	return cmd
}

func newServeApprovalsCodexSwitchCmd(on bool) *cobra.Command {
	use, short := "off", "Stop passing the /manager approval hook flag to new Codex workers"
	if on {
		use, short = "on", "Record the trusted approval hook flag text so new Codex workers start with it"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireUserTerminal("turn Codex approvals on or off", "dev serve approvals codex"); err != nil {
				return err
			}
			stateDir, err := config.StateDir()
			if err != nil {
				return err
			}
			file := filepath.Join(stateDir, codexApprovalHookFile)
			if !on {
				if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "codex approvals hook: off")
				return err
			}
			home, err := codexHomeEnv()
			if err != nil {
				return err
			}
			cfg, err := readCodexConfig(filepath.Join(home, "config.toml"))
			if err != nil {
				return err
			}
			cfgHash := codexApprovalTrustedHash(cfg)
			if cfgHash == "" {
				return errors.New(`codex has not trusted the approval hook yet: start codex with the flag from dev question --codex --flag, pick "Trust all and continue", quit, then run dev serve approvals codex on`)
			}
			exe, err := codexHookExe()
			if err != nil {
				return err
			}
			flag := codexApprovalFlagText(exe)
			prevRaw, err := os.ReadFile(file)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err == nil {
				prevFlag, prevHash := parseCodexApprovalHookState(prevRaw)
				if prevFlag != "" && prevFlag != flag && prevHash != "" && cfgHash == prevHash {
					return errors.New(`codex config.toml still holds the previous hook's trust hash: start codex with the new flag from dev question --codex --flag, pick "Trust all and continue", quit, then run dev serve approvals codex on`)
				}
			}
			if err := writePrivateFile(file, formatCodexApprovalHookState(flag, cfgHash)); err != nil {
				return err
			}
			if codexApprovalsReviewerBlocked(cfg) {
				fmt.Fprintf(cmd.ErrOrStderr(), "⚠ approvals_reviewer = %q is set in Codex config.toml: workers stay without the approval hook while it is set\n", cfg.ApprovalsReviewer)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "codex approvals hook: on")
			return err
		},
	}
}

func requireUserTerminal(action, command string) error {
	switch {
	case agent.InAgent():
		return fmt.Errorf("refused in an agent's session: only the user may %s (in a shell)", action)
	case !hasTerminal():
		return fmt.Errorf("refused outside a terminal: run %s in a shell", command)
	}
	return nil
}

func writePrivateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

func printCodexApprovalStatus(out io.Writer) error {
	stateDir, err := config.StateDir()
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, codexApprovalHookFile))
	if errors.Is(err, fs.ErrNotExist) {
		_, err = fmt.Fprintln(out, "codex approvals hook: off")
		return err
	}
	if err != nil {
		return err
	}
	storedFlag, storedHash := parseCodexApprovalHookState(raw)
	if storedFlag == "" {
		_, err = fmt.Fprintln(out, "codex approvals hook: off")
		return err
	}
	exe, err := codexHookExe()
	if err != nil {
		return err
	}
	if storedFlag != codexApprovalFlagText(exe) {
		_, err = fmt.Fprintln(out, "codex approvals hook: off (flag text changed; trust dev question --codex --flag in codex, then run dev serve approvals codex on)")
		return err
	}
	home, err := codexHomeEnv()
	if err != nil {
		return err
	}
	cfg, err := readCodexConfig(filepath.Join(home, "config.toml"))
	if err != nil {
		return err
	}
	if codexApprovalsReviewerBlocked(cfg) {
		_, err = fmt.Fprintf(out, "codex approvals hook: off (approvals_reviewer is %s)\n", cfg.ApprovalsReviewer)
		return err
	}
	cfgHash := codexApprovalTrustedHash(cfg)
	if cfgHash == "" {
		_, err = fmt.Fprintln(out, "codex approvals hook: off (not trusted in Codex config.toml)")
		return err
	}
	if storedHash != "" && cfgHash != storedHash {
		_, err = fmt.Fprintln(out, "codex approvals hook: off (trust hash in Codex config.toml changed; run dev serve approvals codex on)")
		return err
	}
	_, err = fmt.Fprintln(out, "codex approvals hook: on")
	return err
}
