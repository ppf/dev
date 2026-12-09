package serve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ppf/dev/internal/openbot"
)

const (
	// TestDeviceID and TestDeviceLabel identify the synthetic device attached by TestGuard.
	TestDeviceID    = "test"
	TestDeviceLabel = "test"
)

// TestDevice returns a Device marked as belonging to the test server (Test: true).
func TestDevice() *openbot.Device {
	return &openbot.Device{ID: TestDeviceID, Label: TestDeviceLabel, Test: true}
}

// TestGuard enforces SameOrigin without requiring a pairing cookie and attaches TestDevice to the request context.
func TestGuard(next http.Handler) http.Handler {
	return SameOrigin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), pairedDeviceKey{}, TestDevice())
		next.ServeHTTP(w, r.WithContext(ctx))
	}))
}

// TestPairRefused handles POST /v1/pair on a test server: enforces SameOrigin, sets no cookie, and always refuses.
func TestPairRefused() http.Handler {
	return SameOrigin(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusForbidden, "test server does not use pairing")
	}))
}

// CheckTestAddr validates --addr for dev serve --test: loopback only, never DefaultPort (8417).
// Empty addr defaults to 127.0.0.1:0 (an OS-picked ephemeral loopback port).
func CheckTestAddr(addr string) (netip.AddrPort, error) {
	if addr == "" {
		return netip.MustParseAddrPort("127.0.0.1:0"), nil
	}
	ap, kind, err := Check(addr)
	if err != nil {
		return netip.AddrPort{}, err
	}
	if kind != Loopback {
		return netip.AddrPort{}, fmt.Errorf("--test refuses non-loopback address %s: pass a loopback ip:port or omit --addr", addr)
	}
	if ap.Port() == DefaultPort {
		return netip.AddrPort{}, fmt.Errorf("--test refuses port %d (the live server's port): pass another loopback port or omit --addr", DefaultPort)
	}
	return ap, nil
}

// CheckTestParent validates the parent directory where dev serve --test will create its scratch directory
// before creating anything on disk, returning the canonical symlink-free parent path.
// It refuses any parent equal to or inside the user's live state/config directories (through symlinks or filesystem aliases).
func CheckTestParent(parent, home, callerXDGState, callerXDGConfig string) (string, error) {
	if strings.TrimSpace(parent) == "" {
		return "", errors.New("--test requires a non-empty temp parent directory")
	}
	resolved, err := resolvePath(parent)
	if err != nil {
		return "", fmt.Errorf("--test temp parent %s: %w", parent, err)
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("--test temp parent %s: %w", parent, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("--test temp parent %s is not a directory", parent)
	}
	for _, f := range forbiddenLiveDirs(home, callerXDGState, callerXDGConfig) {
		rf, err := resolvePath(f)
		if err != nil {
			continue
		}
		if sameOrInsidePath(resolved, rf) || sameOrInsideFile(resolved, rf) {
			return "", fmt.Errorf("--test refuses data directory %s: overlaps live directory %s", parent, f)
		}
	}
	return resolved, nil
}

// CheckTestDir refuses any directory that overlaps the user's live state or config directories
// (resolved through symlinks and filesystem aliases), including those named by the caller's XDG_STATE_HOME or XDG_CONFIG_HOME.
func CheckTestDir(dir, home, callerXDGState, callerXDGConfig string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("--test requires a non-empty scratch directory")
	}
	resolved, err := resolvePath(dir)
	if err != nil {
		return fmt.Errorf("--test directory %s: %w", dir, err)
	}
	for _, f := range forbiddenLiveDirs(home, callerXDGState, callerXDGConfig) {
		rf, err := resolvePath(f)
		if err != nil {
			continue
		}
		if pathsOverlap(resolved, rf) || sameOrInsideFile(resolved, rf) || sameOrInsideFile(rf, resolved) {
			return fmt.Errorf("--test refuses data directory %s: overlaps live directory %s", dir, f)
		}
	}
	return nil
}

func forbiddenLiveDirs(home, callerXDGState, callerXDGConfig string) []string {
	var forbidden []string
	if home != "" {
		forbidden = append(forbidden,
			filepath.Join(home, ".local", "state"),
			filepath.Join(home, ".local", "state", "dev"),
			filepath.Join(home, ".config"),
			filepath.Join(home, ".config", "dev"),
		)
	}
	addXDG := func(xdg string) {
		if xdg == "" {
			return
		}
		forbidden = append(forbidden, filepath.Join(xdg, "dev"))
		if r, err := resolvePath(xdg); err == nil && !isSharedTmpRoot(r) {
			forbidden = append(forbidden, xdg)
		}
	}
	addXDG(callerXDGState)
	addXDG(callerXDGConfig)
	return forbidden
}

func isSharedTmpRoot(resolved string) bool {
	if runtime.GOOS == "darwin" {
		resolved = strings.ToLower(resolved)
	}
	switch resolved {
	case "/tmp", "/private/tmp", "/var/tmp", "/private/var/tmp":
		return true
	}
	return false
}

// resolvePath returns an absolute, symlink-resolved path even when trailing path components do not yet exist.
func resolvePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	var tail []string
	cur := abs
	for {
		r, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return filepath.Clean(r), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// sameOrInsidePath reports whether cleaned absolute path child is equal to or inside root.
// On macOS, comparisons are case-insensitive so alternate spellings of non-existent components cannot slip past.
func sameOrInsidePath(child, root string) bool {
	if runtime.GOOS == "darwin" {
		child = strings.ToLower(child)
		root = strings.ToLower(root)
	}
	if child == root {
		return true
	}
	sep := string(filepath.Separator)
	if root == sep {
		return strings.HasPrefix(child, sep)
	}
	return strings.HasPrefix(child, root+sep)
}

// pathsOverlap reports whether cleaned absolute paths a and b are equal or one is an ancestor of the other.
func pathsOverlap(a, b string) bool {
	return sameOrInsidePath(a, b) || sameOrInsidePath(b, a)
}

// sameOrInsideFile reports whether existing path child (or any of its existing ancestors) refers to the same
// filesystem directory as existing path root, catching case-insensitive volumes, firmlinks, and bind mounts.
func sameOrInsideFile(child, root string) bool {
	rootInfo, err := os.Stat(root)
	if err != nil {
		return false
	}
	cur := filepath.Clean(child)
	for {
		if fi, err := os.Stat(cur); err == nil && os.SameFile(fi, rootInfo) {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}
