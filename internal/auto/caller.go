package auto

import "fmt"

// CheckCaller is the only check of who may read and decide cards and prompts; what may be decided is the gate's, which
// never looks at the caller.
func CheckCaller(st State, botID string) error {
	if err := CheckInvisible(botID); err != nil {
		return err
	}
	if st.BotID != "" && botID != st.BotID {
		return GateError{Code: GateBotMismatch, Message: fmt.Sprintf("auto mode is pinned to bot %q", st.BotID)}
	}
	return nil
}
