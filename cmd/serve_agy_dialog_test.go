package cmd

import (
	"encoding/json"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/tmux"
)

func TestManagerDialogsAgyScopingAndStyledWrap(t *testing.T) {
	mustJSON := func(q agent.Question) string {
		b, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	styledFile := "\x1b[1mFile access\x1b[0m\n\x1b[90m────────────────────\x1b[39m\n\n\x1b[1mRead:\x1b[0m\n\x1b[37m/tmp/example/report-\x1b[39m\n\x1b[37mwith-a-long-name.txt\x1b[39m\n\n\x1b[1mAllow access to\x1b[0m\n\x1b[1mthis file?\x1b[0m\n\x1b[94m> 1. Yes, allow access\x1b[39m\n  2. No, deny access\n\n  \x1b[94m↑/↓\x1b[0m\x1b[90m Navigate\x1b[39m\n\x1b[90mesc to cancel\x1b[39m\n"
	staleDoYouWant := "Earlier: Do you want to run echo hi?\n\nChoose a profile:\n> 1. Staging\n  2. Production\n\n  ↑/↓ Navigate\nesc to cancel\n"
	clippedBye := "Earlier output: Requesting permission for: echo hi\n\nRequesting permission for:\n   echo bye\n\nRun this command?\n> 1. Yes, run command\n  2. No, cancel\n\n  ↑/↓ Navigate\nesc to cancel\n"
	adjacentBye := "Requesting permission for:\n   echo hi\nRequesting permission for:\n   echo bye\n\nRun this command?\n> 1. Yes, run command\n  2. No, cancel\n\n  ↑/↓ Navigate\nesc to cancel\n"
	clippedBlankLine := "Requesting permission for:\n   echo one\n\n   echo two\n\nRun this command?\n> 1. Yes, run command\n  2. No, cancel\n\n  ↑/↓ Navigate\nesc to cancel\n"
	unrelatedQuestion := "Requesting permission for:\n   echo hi\n\nWhich profile should I use?\n> 1. Staging\n  2. Production\n\n  ↑/↓ Navigate\nesc to cancel\n"
	clippedNavCmd := "Requesting permission for:\n   echo '↑/↓ Navigate'\n\nRun this command?\n> 1. Yes, run command\n  2. No, cancel\n\n  ↑/↓ Navigate\nesc to cancel\n"
	clippedColonFile := "\x1b[1mRead:\x1b[0m\n\x1b[37m/tmp/example/\x1b[39m\n\x1b[37mreport:\x1b[39m\n\n\x1b[1mAllow access to this file?\x1b[0m\n\x1b[94m> 1. Yes, allow access\x1b[39m\n  2. No, deny access\n\n  \x1b[94m↑/↓\x1b[0m\x1b[90m Navigate\x1b[39m\n\x1b[90mesc to cancel\x1b[39m\n"
	activeEmptyWrite := "Read:\n/tmp/old.txt\nWrite:\n\nAllow access to this file?\n> 1. Yes, allow access\n  2. No, deny access\n\n  ↑/↓ Navigate\nesc to cancel\n"
	clippedPlainCapColonFile := "Read:\n/tmp/example/\nReport:\n\nAllow access to this file?\n> 1. Yes, allow access\n  2. No, deny access\n\n  ↑/↓ Navigate\nesc to cancel\n"

	tests := []struct {
		name        string
		q           agent.Question
		capture     string
		wantFile    string
		wantCommand string
	}{
		{
			name:     "styled wrapped file access keeps file field",
			q:        agent.Question{Tool: "Read", File: "/tmp/example/report-with-a-long-name.txt", Description: "Allow access to this file?"},
			capture:  styledFile,
			wantFile: "/tmp/example/report-with-a-long-name.txt",
		},
		{
			name:        "stale permission with earlier Do you want drops command on profile menu",
			q:           agent.Question{Tool: "Bash", Command: "echo hi", Description: "Deploy now?"},
			capture:     staleDoYouWant,
			wantCommand: "",
		},
		{
			name:        "clipped dialog for echo bye drops stale echo hi",
			q:           agent.Question{Tool: "Bash", Command: "echo hi", Description: "Run this command?"},
			capture:     clippedBye,
			wantCommand: "",
		},
		{
			name:        "clipped dialog for echo bye keeps echo bye",
			q:           agent.Question{Tool: "Bash", Command: "echo bye", Description: "Run this command?"},
			capture:     clippedBye,
			wantCommand: "echo bye",
		},
		{
			name:        "adjacent permission blocks without blank line drop stale echo hi",
			q:           agent.Question{Tool: "Bash", Command: "echo hi", Description: "Run this command?"},
			capture:     adjacentBye,
			wantCommand: "",
		},
		{
			name:        "adjacent permission blocks without blank line keep active echo bye",
			q:           agent.Question{Tool: "Bash", Command: "echo bye", Description: "Run this command?"},
			capture:     adjacentBye,
			wantCommand: "echo bye",
		},
		{
			name:        "clipped command with internal blank line keeps full command",
			q:           agent.Question{Tool: "Bash", Command: "echo one echo two", Description: "Run this command?"},
			capture:     clippedBlankLine,
			wantCommand: "echo one echo two",
		},
		{
			name:        "earlier permission marker above unrelated question menu drops stale command",
			q:           agent.Question{Tool: "Bash", Command: "echo hi", Description: "Which profile should I use?"},
			capture:     unrelatedQuestion,
			wantCommand: "",
		},
		{
			name:        "clipped command containing navigate text keeps command",
			q:           agent.Question{Tool: "command", Command: "echo '↑/↓ Navigate'", Description: "Run this command?"},
			capture:     clippedNavCmd,
			wantCommand: "echo '↑/↓ Navigate'",
		},
		{
			name:     "clipped styled file path ending in colon keeps file",
			q:        agent.Question{Tool: "Read", File: "/tmp/example/report:", Description: "Allow access to this file?"},
			capture:  clippedColonFile,
			wantFile: "/tmp/example/report:",
		},
		{
			name:     "clipped active Write label without path drops stale Read file",
			q:        agent.Question{Tool: "Read", File: "/tmp/old.txt", Description: "Allow access to this file?"},
			capture:  activeEmptyWrite,
			wantFile: "",
		},
		{
			name:     "clipped plain file path ending in capitalized colon keeps file",
			q:        agent.Question{Tool: "Read", File: "/tmp/example/Report:", Description: "Allow access to this file?"},
			capture:  clippedPlainCapColonFile,
			wantFile: "/tmp/example/Report:",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			qJSON := mustJSON(tt.q)
			c := tmux.NewFake(func(args []string) (string, error) {
				row := tmux.FormatRow("dev-agy-w1", "$1", "%9", "dev", qJSON, "", "agy", "", "agy", "", "", "", "0", "0", "", "", "")
				switch args[0] {
				case "list-panes":
					return row, nil
				case "display-message": // with capture-pane
					return row + tt.capture, nil
				}
				return "", nil
			})
			got, err := newDialogs(c, "").list()
			if err != nil {
				t.Fatalf("managerDialogs: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("len(managerDialogs) = %d, want 1", len(got))
			}
			if got[0].File != tt.wantFile || got[0].Command != tt.wantCommand {
				t.Errorf("dialog File=%q Command=%q; want File=%q Command=%q", got[0].File, got[0].Command, tt.wantFile, tt.wantCommand)
			}
		})
	}
}
