package cmd

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
)

func newSidebarCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sidebar",
		Short: "Session sidebar (runs in its own tmux pane)",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			pane := os.Getenv("TMUX_PANE")
			if pane == "" {
				return errors.New("Must run inside tmux")
			}
			exe, err := os.Executable()
			if err != nil {
				return fmt.Errorf("sidebar: binary path for reload: %w", err)
			}
			return sidebar.Run(tmux.New(), pane, exe, os.Args, boardURLs)
		},
	}
	cmd.AddCommand(newSidebarToggleCmd(), newSidebarEnsureCmd(), newCloseWorktreeCmd(), newExitedCmd())
	return cmd
}

func newSidebarToggleCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "toggle",
		Short: "Hide every sidebar, or show the current session's (prefix+S)",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			c := tmux.New()
			from, err := sidebar.ResolveOrigin(c, "")
			if err != nil {
				return err
			}
			return sidebar.Toggle(c, from)
		},
	}
}

func newSidebarEnsureCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ensure <session>",
		Short: "Show a session's sidebar unless sidebars are hidden",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			c := tmux.New()
			// Like bash's 2>/dev/null: without an origin only the focus give-back is skipped.
			from, _ := sidebar.ResolveOrigin(c, "")
			return sidebar.Ensure(c, args[0], from)
		},
	}
}

func newCloseWorktreeCmd() *cobra.Command {
	var a sidebar.CloseArgs
	cmd := &cobra.Command{
		Use:    "close-worktree <current> <target> <main-root> <worktree>",
		Short:  "Close a worktree session and ask about its worktree (runs in the sidebar's popup)",
		Hidden: true,
		Args:   cobra.ExactArgs(4),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := tmux.New()
			if err := refuseCodexManagerEnv(c, "dev sidebar close-worktree"); err != nil {
				return err
			}
			a.Current, a.Target, a.MainRoot, a.Worktree = args[0], args[1], args[2], args[3]
			return sidebar.CloseWorktree(c, a, cmd.OutOrStdout(), func() (byte, error) {
				return sidebar.ReadKey(os.Stdin)
			})
		},
	}
	cmd.Flags().StringVar(&a.Client, "client", "", "client tty to act on (default: tmux's current client)")
	return cmd
}

func newExitedCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "exited <status> <target>",
		Short:  "After a clean exit (status 0) of a pane: close target's session (target: a pane or session id) for good, like the sidebar's ×",
		Hidden: true,
		Args:   cobra.ExactArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			c := tmux.New()
			if err := refuseCodexManagerEnv(c, "dev sidebar exited"); err != nil {
				return err
			}
			// A crash or a server going down leaves the session for the next restore
			if args[0] != "0" {
				return nil
			}
			return sidebar.Exited(tmux.New(), args[1])
		},
	}
}

var boardsServed = serve.Served // test seam

// boardURLs are the web boards on this Mac's dev serves: loopback and tailnet; none answering is no error.
func boardURLs() (sidebar.BoardURLs, error) {
	var b sidebar.BoardURLs
	dir, err := authDir()
	if err != nil {
		return b, fmt.Errorf("web boards: %w", err)
	}
	live, err := boardsServed(dir, ownIP, time.Second)
	if errors.Is(err, serve.ErrNotRunning) {
		return b, nil
	}
	if err != nil {
		return b, fmt.Errorf("web boards: %w", err)
	}
	socket, err := tmuxEnvSocket()
	if err != nil {
		return b, fmt.Errorf("web boards: %w", err)
	}
	for _, r := range live {
		if r.Socket != "" && r.Socket != socket {
			continue
		}
		url := "http://" + r.Addr.String() + "/manager"
		switch _, kind, _ := serve.Check(r.Addr.String()); {
		case kind == serve.Loopback && b.Mac == "":
			b.Mac = url
		case kind == serve.Tailnet && b.Tailnet == "":
			b.Tailnet = url
		}
	}
	return b, nil
}
