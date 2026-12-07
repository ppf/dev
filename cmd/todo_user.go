package cmd

import (
	"errors"

	"github.com/spf13/cobra"
)

// oldBoard ends a refusal a board of an older dev may run into.
const oldBoard = "; a board that says this is of an older dev: close and reopen it, in the desktop app start a new session"

// oldBoardFlag keeps --from-board, which a board of an older dev still sends, as a refusal: it let an agent act as the user.
func oldBoardFlag(cmd *cobra.Command) {
	const name = "from-board"
	cmd.Flags().Bool(name, false, "gone: refused")
	_ = cmd.Flags().MarkHidden(name)
	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		if cmd.Flags().Changed(name) {
			return errors.New("--" + name + " is gone, nothing changed" + oldBoard)
		}
		return nil
	}
}
