package opencode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// FallbackModel is the plan model a worker runs while the local OpenCode doesn't list WorkerModel yet.
const FallbackModel = "gemini-4-hydrogen"

// modelsWait is how long PlanModels gives an opencode it had to kill to close its output.
const modelsWait = 2 * time.Second

// PlanModels is the plan's models the local OpenCode (the binary at path) lists for dev's workers: read with their
// environment, as the list holds only the providers their database is signed in to. None, with other providers'
// listed, means no sign-in; a list it can't read is an error.
func PlanModels(ctx context.Context, path string) ([]string, error) {
	dir, err := stateDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o700); err != nil {
		return nil, err
	}
	// As a worker's server: it opens the same database
	unlock, err := lockFile(ctx, "start.lock")
	if err != nil {
		return nil, fmt.Errorf("opencode models: waiting for another OpenCode start: %w", err)
	}
	defer unlock()
	cmd := exec.CommandContext(ctx, path, "--standalone", "models")
	cmd.Env = Env(os.Environ(), dir)
	cmd.WaitDelay = modelsWait
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("opencode models gave no answer in time: %w", ctx.Err())
	}
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && len(exit.Stderr) > 0 {
		return nil, fmt.Errorf("opencode models: %s", strings.TrimSpace(string(exit.Stderr)))
	}
	if err != nil {
		return nil, fmt.Errorf("opencode models: %w", err)
	}
	var models []string
	listed := false
	for l := range strings.Lines(string(out)) {
		line := strings.TrimSpace(l)
		provider, id, ok := strings.Cut(line, "/")
		if !ok || provider == "" || id == "" || strings.ContainsAny(line, " \t") {
			continue
		}
		listed = true
		if provider == WorkerModel.ProviderID {
			models = append(models, id)
		}
	}
	if !listed {
		return nil, fmt.Errorf("opencode models listed no model: %q", strings.TrimSpace(string(out)))
	}
	return models, nil
}

// PlanModel is the plan model a worker asked for model ("" is WorkerModel) starts on, given the models the local
// OpenCode lists: model itself when listed, FallbackModel for a WorkerModel not listed yet, else an error. Never an
// id OpenCode would refuse.
func PlanModel(model string, listed []string) (string, error) {
	if len(listed) == 0 {
		hint, err := signInHint(WorkerModel.ProviderID)
		if err != nil {
			return "", err
		}
		return "", fmt.Errorf("opencode: dev's workers list no %s model: if they aren't signed in (their database is apart from yours), %s", WorkerModel.ProviderID, hint)
	}
	want := model
	if want == "" {
		want = WorkerModel.ID
	}
	switch {
	case slices.Contains(listed, want):
		return model, nil
	case want != WorkerModel.ID:
		return "", fmt.Errorf("unknown --model %q for opencode, want one opencode models lists for %s: %s", want, WorkerModel.ProviderID, strings.Join(listed, ", "))
	case slices.Contains(listed, FallbackModel):
		return FallbackModel, nil
	}
	return "", fmt.Errorf("opencode models lists neither %s nor %s for %s: %s", WorkerModel.ID, FallbackModel, WorkerModel.ProviderID, strings.Join(listed, ", "))
}

// signInHint names the command that signs dev's workers in to provider.
func signInHint(provider string) (string, error) {
	state, err := stateDir()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("run once in a plain terminal: %s='%s' %s --standalone auth login %s", dbEnv, filepath.Join(state, dbFile), Command, provider), nil
}
