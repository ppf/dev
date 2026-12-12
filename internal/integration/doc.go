// Package integration holds the integration suite (build tag integration). Every test runs on
// an isolated tmux server (-L) with temp resurrect dir and XDG_STATE_HOME, in a UTF-8 locale, and with
// HOME at a temp dir holding the bash reference. It needs tmux 3.8, git, go, rg and fzf (used by the
// bash scripts), the tmux plugins in ~/.tmux/plugins and a ppf/terminal clone containing bashRef, at
// ~/PhpstormProjects/ppf/terminal or $DEV_TERMINAL_REPO. DEV_IT_NO_BASH_REF=1 (CI) drops the clone and
// skips every test that needs it. TestMain builds the dev binary once; the parity tests run it side by
// side with the bash scripts:
//
//	go test -tags integration -count=1 -timeout 20m ./internal/integration/
package integration
