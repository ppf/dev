package channels

import (
	"encoding/xml"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// LaunchLabel is the channels launchd agent's label, and its plist's name in ~/Library/LaunchAgents.
const LaunchLabel = "dev.channels"

// LaunchInterval is how often (seconds) launchd runs dev channels poll; each project's check_minutes gates its channels.
const LaunchInterval = 60

// LaunchAgent is what the launchd agent runs every LaunchInterval: Bin channels poll, with Env, logging to Log.
type LaunchAgent struct {
	Bin, Log string
	Env      map[string]string
}

// LaunchPlistPath is the agent's plist under home.
func LaunchPlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", LaunchLabel+".plist")
}

// LaunchPlist is a's launchd plist: run at login and every LaunchInterval seconds in the user's GUI session, which
// Apple Events to Mail need.
func LaunchPlist(a LaunchAgent) []byte {
	str := func(s string) string {
		var e strings.Builder
		_ = xml.EscapeText(&e, []byte(s))
		return "<string>" + e.String() + "</string>"
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>` + str(LaunchLabel) + `
	<key>ProgramArguments</key>
	<array>
`)
	for _, arg := range []string{a.Bin, "channels", "poll"} {
		b.WriteString("\t\t" + str(arg) + "\n")
	}
	b.WriteString("\t</array>\n\t<key>EnvironmentVariables</key>\n\t<dict>\n")
	for _, k := range slices.Sorted(maps.Keys(a.Env)) {
		b.WriteString("\t\t<key>" + k + "</key>" + str(a.Env[k]) + "\n")
	}
	b.WriteString("\t</dict>\n\t<key>RunAtLoad</key><true/>\n\t<key>StartInterval</key><integer>" + strconv.Itoa(LaunchInterval) + "</integer>\n")
	b.WriteString("\t<key>ProcessType</key>" + str("Background") + "\n")
	b.WriteString("\t<key>StandardOutPath</key>" + str(a.Log) + "\n\t<key>StandardErrorPath</key>" + str(a.Log) + "\n")
	b.WriteString("</dict>\n</plist>\n")
	return []byte(b.String())
}

// InstallLaunchAgent writes a's plist under home (replacing one there) and makes its log's folder.
func InstallLaunchAgent(home string, a LaunchAgent) (string, error) {
	path := LaunchPlistPath(home)
	if err := os.MkdirAll(filepath.Dir(a.Log), 0o700); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	return path, os.WriteFile(path, LaunchPlist(a), 0o644)
}

// UninstallLaunchAgent removes the agent's plist under home; an error when there is none.
func UninstallLaunchAgent(home string) (string, error) {
	path := LaunchPlistPath(home)
	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("dev channels is not installed: no %s", path)
		}
		return "", err
	}
	return path, nil
}
