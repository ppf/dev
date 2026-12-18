# Rules for coding agents

`dev` is a Go CLI that drives tmux. [README.md](README.md) describes what it does; CI is `.github/workflows/ci.yml`.

## Checks, as CI runs them

```bash
./scripts/lint.sh   # golangci-lint at the pinned version, gofmt included
go vet ./...
go vet -tags integration ./...
go test ./...
DEV_IT_NO_BASH_REF=1 go test -tags integration -count=1 -timeout 20m -v \
  ./cmd/ ./internal/closelist/ ./internal/inbox/ ./internal/integration/ ./internal/resurrect/ ./internal/selfreload/
```

The last command covers every package with `integration`-tagged tests. It needs tmux 3.8 and more (see `internal/integration/doc.go`) and takes close to its 20 minute limit in one go (CI splits it over parallel jobs, `scripts/ci-integration.sh`): locally, run the tests you touch with `-run`, and let CI run them all.

Known failures, not yours to fix in an unrelated change:

- `TestCallInputs` (`cmd`) always fails on macOS, where the temp dir is behind a symlink. It passes with `TMPDIR=/private/tmp`.
- `TestPartC_RevokedApprovalDroppedAtDeliveryBoundaries` (`internal/inbox`) sometimes fails, in CI too. Rerun it once.

Any other failure: rerun that test alone, and name it in the PR if it passes.

## Never touch the live tmux server

- Inside tmux never run a bare `dev` or `go run .`: it opens a popup on the user's server.
- Never `go install` this repo: it replaces the user's live binary. Build to a scratch path.
- Try a change on a private server with its own home:

```bash
scratch=$(mktemp -d)
go build -o "$scratch/dev" .
env -u TMUX -u TMUX_PANE DEV_PROOF=1 HOME="$scratch" XDG_STATE_HOME="$scratch/state" XDG_CONFIG_HOME="$scratch/config" \
  tmux -L dev-proof -f /dev/null new-session -d -s proof sh
tmux -L dev-proof send-keys -t proof "$scratch/dev --version" Enter
tmux -L dev-proof capture-pane -p -t proof
tmux -L dev-proof kill-server
```

## Commits and pull requests

- Commit subject: one plain sentence on what changes, an area prefix if it helps (`dev status: ...`). No generated-by or co-author lines.
- PR body: a short summary and how it was tested.
- `main` takes only pull requests with green `test`, `lint` and `integration`. Merge with a merge commit (`gh pr merge <number> --merge`), never squash or rebase.
- The repo is public: no names, hosts, home paths, tokens or private project names in code, tests, commits or PRs.
