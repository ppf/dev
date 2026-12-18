package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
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

// boardURLs are the web boards on this Mac's dev serves: loopback and tailnet, the tailnet one preferably the HTTPS
// address tailscale serve proxies to a loopback one; none answering is no error.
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
	var loopback []netip.AddrPort
	for _, r := range live {
		if r.Socket != "" && r.Socket != socket {
			continue
		}
		board := "http://" + r.Addr.String() + "/manager"
		switch _, kind, _ := serve.Check(r.Addr.String()); {
		case kind == serve.Loopback:
			loopback = append(loopback, r.Addr)
			if b.Mac == "" {
				b.Mac = board
			}
		case kind == serve.Tailnet && b.Tailnet == "":
			b.Tailnet = board
		}
	}
	if len(loopback) == 0 {
		return b, nil
	}
	https, err := tailscaleBoard(loopback)
	if err != nil {
		return b, fmt.Errorf("web boards: %w", err) // the boards found still answer
	}
	if https != "" {
		b.Tailnet = https
	}
	return b, nil
}

// tailscaleServeStatus is tailscale serve status --json; ErrNotFound without the tailscale CLI (a test seam).
var tailscaleServeStatus = func() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "serve", "status", "--json").Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		err = fmt.Errorf("tailscale serve status: %s", strings.TrimSpace(string(exit.Stderr)))
	}
	return out, err
}

// tailscaleBoard is the HTTPS board tailscale serve proxies at its root, /manager too, to one of the loopback dev serves;
// "" for none. Of several, port 443's first.
func tailscaleBoard(loopback []netip.AddrPort) (string, error) {
	out, err := tailscaleServeStatus()
	if errors.Is(err, exec.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var status struct {
		TCP map[string]struct{ HTTPS bool }
		Web map[string]struct {
			Handlers map[string]struct{ Proxy string }
		}
	}
	if err := json.Unmarshal(out, &status); err != nil {
		return "", fmt.Errorf("tailscale serve status: %w", err)
	}
	var boards []string
	for hostPort, web := range status.Web {
		host, port, err := net.SplitHostPort(hostPort)
		if err != nil {
			return "", fmt.Errorf("tailscale serve status: %w", err)
		}
		// A mount below the root gets its path stripped: the board's pages need the root one
		if !status.TCP[port].HTTPS || !proxiesTo(web.Handlers["/"].Proxy, loopback) || mountFor("/manager/", web.Handlers) != "/" {
			continue
		}
		if port != "443" {
			host = hostPort
		}
		boards = append(boards, "https://"+host+"/manager")
	}
	if len(boards) == 0 {
		return "", nil
	}
	// The map's order is random: the same board each lookup
	slices.SortFunc(boards, func(a, b string) int {
		return cmp.Or(cmp.Compare(strings.Count(a, ":"), strings.Count(b, ":")), cmp.Compare(a, b))
	})
	return boards[0], nil
}

// mountFor is the handler mount that serves path: the longest one equal to it or above it.
func mountFor[V any](path string, handlers map[string]V) string {
	var best string
	for mount := range handlers {
		dir := strings.TrimSuffix(mount, "/")
		if (path == dir || strings.HasPrefix(path, dir+"/")) && len(mount) > len(best) {
			best = mount
		}
	}
	return best
}

// proxiesTo reports whether a tailscale serve proxy target is plain HTTP to one of the loopback addresses.
func proxiesTo(proxy string, loopback []netip.AddrPort) bool {
	u, err := url.Parse(proxy)
	if err != nil || u.Scheme != "http" || (u.Path != "" && u.Path != "/") {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		host = "127.0.0.1"
	}
	target, err := netip.ParseAddrPort(net.JoinHostPort(host, u.Port()))
	return err == nil && slices.Contains(loopback, target)
}
