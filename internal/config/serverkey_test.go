package config

import "testing"

// A server's files keep their names unless its path has a character another path's / would read as.
func TestServerKey(t *testing.T) {
	for socket, want := range map[string]string{
		"/private/tmp/tmux-503/default": "private_tmp_tmux-503_default",
		"/tmp/tmux-1000/default":        "tmp_tmux-1000_default",
		"/tmp/a/b":                      "tmp_a_b",
	} {
		if got := ServerKey(socket); got != want {
			t.Errorf("ServerKey(%q) = %q, want %q", socket, got, want)
		}
	}
	seen := map[string]string{}
	for _, socket := range []string{"/tmp/a/b", "/tmp/a_b", "/tmp/a b", "/tmp/a+b", "/tmp/a/b_", "/tmp/a/b "} {
		key := ServerKey(socket)
		if was, ok := seen[key]; ok {
			t.Errorf("%q and %q share %q", was, socket, key)
		}
		seen[key] = socket
	}
}
