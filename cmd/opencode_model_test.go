package cmd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
)

// A new OpenCode worker starts only on a plan model the local opencode lists: gemini-helium when it has it,
// gemini-4-hydrogen with a note while it doesn't, and not at all with neither.
func TestCheckOpenCodeModel(t *testing.T) {
	for _, tt := range []struct {
		name, listed, model string
		want, note, err     string
		offList             bool
	}{
		{"helium present", "gemini-helium gemini-4-hydrogen gemini-4-neon", "", "", "", "", false},
		{"helium present, named", "gemini-helium gemini-4-hydrogen", "gemini-helium", "gemini-helium", "", "", false},
		{"only hydrogen present", "gemini-4-hydrogen gemini-4-neon", "", "gemini-4-hydrogen", "note: opencode models lists no gemini-helium yet: the worker starts on gemini-4-hydrogen\n", "", false},
		{"only hydrogen present, named", "gemini-4-hydrogen", "gemini-helium", "gemini-4-hydrogen", "note: opencode models lists no gemini-helium yet: the worker starts on gemini-4-hydrogen\n", "", false},
		{name: "only hydrogen present, off the project's list", listed: "gemini-4-hydrogen", err: "its stand-in can't start: gemini-4-hydrogen is off the list", offList: true},
		{name: "helium present, hydrogen off the project's list", listed: "gemini-helium", offList: true},
		{"neither present", "gemini-4-neon gemini-4-carbon", "", "", "", "lists neither gemini-helium nor gemini-4-hydrogen", false},
		{"carbon named, not listed", "gemini-helium gemini-4-neon", "gemini-4-carbon", "", "", `unknown --model "gemini-4-carbon" for opencode`, false},
		{"not signed in", "", "", "", "", "--standalone auth login google-ai-plan", false},
	} {
		allowed := func(model string) error {
			if tt.offList {
				return errors.New(model + " is off the list")
			}
			return nil
		}
		t.Run(tt.name, func(t *testing.T) {
			stubs := t.TempDir()
			script := "#!/bin/sh\necho opencode/free\n"
			for m := range strings.FieldsSeq(tt.listed) {
				script += "echo google-ai-plan/" + m + "\n"
			}
			if err := os.WriteFile(filepath.Join(stubs, "opencode"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", stubs+":"+os.Getenv("PATH"))
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			var stderr bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			cmd.SetErr(&stderr)
			start := agent.Start{Model: tt.model}
			err := checkOpenCodeModel(cmd, &start, 10*time.Second, allowed)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) || start.Model != tt.model {
					t.Fatalf("checkOpenCodeModel = %v, model %q; want an error with %q and the model as given", err, start.Model, tt.err)
				}
				return
			}
			if err != nil || start.Model != tt.want || stderr.String() != tt.note {
				t.Errorf("checkOpenCodeModel = %v, model %q, stderr %q; want model %q, stderr %q", err, start.Model, stderr.String(), tt.want, tt.note)
			}
		})
	}
}
