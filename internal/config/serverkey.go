package config

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

var (
	unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	// flattened is a character of a socket path that reads in a file name as a / does
	flattened = regexp.MustCompile(`[^A-Za-z0-9./-]`)
)

// ServerKey names the tmux server at socket in state file names: its path with _ for /, and a short hash after it when
// the path holds an underscore or another replaced character, so /tmp/a_b and /tmp/a/b differ.
func ServerKey(socket string) string {
	name := strings.Trim(unsafeName.ReplaceAllString(socket, "_"), "_")
	if !flattened.MatchString(socket) {
		return name
	}
	sum := sha256.Sum256([]byte(socket))
	return name + "-" + hex.EncodeToString(sum[:4])
}
