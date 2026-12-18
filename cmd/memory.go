package cmd

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/memory"
	"github.com/ppf/dev/internal/tmux"
)

func newMemoryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "memory",
		Short: "Shared cross-model project memory, Claude migration, and rules diagnostics",
	}
	cmd.AddCommand(
		newMemoryListCmd(),
		newMemoryShowCmd(),
		newMemorySetCmd(),
		newMemoryRmCmd(),
		newMemorySearchCmd(),
		newMemoryContextCmd(),
		newMemoryMigrateCmd(),
		newMemoryDoctorCmd(),
		newMemoryMCPCmd(),
	)
	return cmd
}

func newMemoryListCmd() *cobra.Command {
	var all, global, asJSON bool
	cmd := &cobra.Command{
		Use:   "list [scope]",
		Short: "List shared memory topics for a project, _global, manager, or all scopes",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			memRoot, err := config.MemoryDir()
			if err != nil {
				return err
			}
			var scopes []string
			switch {
			case all:
				if err := refuseCodexManager(tmux.New(), "dev memory list --all"); err != nil {
					return err
				}
				scopes, err = memory.ListScopes(memRoot)
				if err != nil {
					return err
				}
			case global:
				if err := checkCodexManagerMemoryRead(tmux.New(), memory.GlobalScope); err != nil {
					return err
				}
				scopes = []string{memory.GlobalScope}
			default:
				explicit := ""
				if len(args) > 0 {
					explicit = args[0]
				}
				scope, err := resolveMemoryScope(cmd, explicit)
				if err != nil {
					return err
				}
				if err := checkCodexManagerMemoryRead(tmux.New(), scope); err != nil {
					return err
				}
				scopes = []string{scope}
			}

			type scopeList struct {
				Scope  string         `json:"scope"`
				Topics []memory.Topic `json:"topics"`
			}
			var outData []scopeList
			for _, s := range scopes {
				topics, err := memory.ListTopics(memRoot, s)
				if err != nil {
					return err
				}
				outData = append(outData, scopeList{Scope: s, Topics: topics})
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), outData)
			}
			if len(outData) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No shared memory scopes found.")
				return nil
			}
			for i, sl := range outData {
				if i > 0 {
					fmt.Fprintln(cmd.OutOrStdout())
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s (%d):\n", sl.Scope, len(sl.Topics))
				if len(sl.Topics) == 0 {
					fmt.Fprintln(cmd.OutOrStdout(), "  (empty)")
					continue
				}
				for _, t := range sl.Topics {
					meta := cmp.Or(t.Type, "note")
					fmt.Fprintf(cmd.OutOrStdout(), "  %s [%s] — %s\n", t.ID, meta, t.Description)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "list topics in every scope")
	cmd.Flags().BoolVar(&global, "global", false, "list global (_global) memory")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func newMemoryShowCmd() *cobra.Command {
	var global, raw, asJSON bool
	cmd := &cobra.Command{
		Use:   "show [scope] <topic>",
		Short: "Show a memory topic",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			scope, topicArg, err := parseScopeAndTopic(cmd, args, global)
			if err != nil {
				return err
			}
			if err := checkCodexManagerMemoryRead(tmux.New(), scope); err != nil {
				return err
			}
			memRoot, err := config.MemoryDir()
			if err != nil {
				return err
			}
			if raw {
				data, err := memory.GetTopicRaw(memRoot, scope, topicArg)
				if err != nil {
					return err
				}
				_, err = cmd.OutOrStdout().Write(data)
				return err
			}
			t, err := memory.GetTopic(memRoot, scope, topicArg)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), t)
			}
			w := cmd.OutOrStdout()
			fmt.Fprintf(w, "%s/%s (%s)\n", scope, t.ID, cmp.Or(t.Type, "note"))
			if t.Description != "" {
				fmt.Fprintf(w, "Description: %s\n", t.Description)
			}
			if t.Updated != "" || t.Source != "" {
				fmt.Fprintf(w, "Updated: %s  Source: %s\n", cmp.Or(t.Updated, "-"), cmp.Or(t.Source, "-"))
			}
			if t.Body != "" {
				fmt.Fprintf(w, "\n%s\n", strings.TrimRight(t.Body, "\n"))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&global, "global", false, "read from _global")
	cmd.Flags().BoolVar(&raw, "raw", false, "print raw markdown file")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func newMemorySetCmd() *cobra.Command {
	var desc, typ, name, source, body, bodyFile string
	var global, replace bool
	cmd := &cobra.Command{
		Use:   "set [scope] <topic>",
		Short: "Create or update a memory topic (with secret guard and MEMORY.md index update)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			writer, err := inbox.CurrentMemoryWriter(tmux.New(), os.Getenv("TMUX_PANE"))
			if err != nil {
				return err
			}
			scope, topicArg, err := parseScopeAndTopic(cmd, args, global)
			if err != nil {
				return err
			}
			if err := writer.CheckSave(scope); err != nil {
				return err
			}
			if body != "" && bodyFile != "" {
				return errors.New("pass only one of --body or --body-file")
			}
			text := body
			bodySet := cmd.Flags().Changed("body") || cmd.Flags().Changed("body-file")
			if bodyFile != "" || body == "-" {
				var r io.Reader
				if body == "-" || bodyFile == "-" {
					r = cmd.InOrStdin()
				} else {
					f, err := os.Open(bodyFile)
					if err != nil {
						return err
					}
					defer func() { _ = f.Close() }()
					r = f
				}
				data, err := io.ReadAll(r)
				if err != nil {
					return err
				}
				text = string(data)
			}
			if source == "" {
				source = cmp.Or(os.Getenv(agent.MarkerEnv), "user")
			}
			id, err := memory.TopicID(topicArg)
			if err != nil {
				return err
			}
			path, warnLines, err := writer.Save(scope, memory.Topic{
				ID:          id,
				Name:        name,
				Description: desc,
				Type:        typ,
				Source:      source,
				Body:        text,
			}, memory.SetOptions{
				Replace: replace,
				NameSet: cmd.Flags().Changed("name"),
				DescSet: cmd.Flags().Changed("desc"),
				TypeSet: cmd.Flags().Changed("type"),
				BodySet: bodySet,
			}, time.Now())
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Saved %s/%s -> %s\n", scope, id, path)
			if warnLines > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "⚠  %s MEMORY.md has %d lines (> %d Claude auto-load limit)\n", scope, warnLines, memory.IndexLineWarn)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&desc, "desc", "", "short one-line summary")
	cmd.Flags().StringVar(&typ, "type", "", "topic type: feedback|project|user|reference")
	cmd.Flags().StringVar(&name, "name", "", "display title (defaults to topic id)")
	cmd.Flags().StringVar(&source, "source", "", "writer agent/source (defaults to DEV_AGENT or user)")
	cmd.Flags().StringVar(&body, "body", "", "markdown body (use - for stdin)")
	cmd.Flags().StringVar(&bodyFile, "body-file", "", "read markdown body from file (or - for stdin)")
	cmd.Flags().BoolVar(&global, "global", false, "write into _global")
	cmd.Flags().BoolVar(&replace, "replace", false, "overwrite the entire topic instead of merging unspecified fields")
	return cmd
}

// newMemoryMCPCmd is the server dev gives each Codex it starts outside agent.CodexNoSaveProject (agent.CodexMemory).
func newMemoryMCPCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "mcp <project> <session>",
		Short:  "MCP server on stdin and stdout with which a Codex session saves to shared memory",
		Args:   cobra.ExactArgs(2),
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Not a way around what dev memory set refuses agy and OpenCode
			by, err := inbox.CurrentMemoryWriter(tmux.New(), os.Getenv("TMUX_PANE"))
			if err != nil {
				return err
			}
			if by.Kind != "" && by.Kind != agent.Codex {
				return fmt.Errorf("dev memory mcp is for Codex, not %s: save with dev memory set", by.Kind)
			}
			// The argument may name another project than the pane's; no check where the server gets no TMUX_PANE
			if err := by.CheckNoSave(); err != nil {
				return err
			}
			return inbox.ServeMemory(inbox.MemoryWriter{Kind: agent.Codex, Project: args[0], Session: args[1]}, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
}

func newMemoryRmCmd() *cobra.Command {
	var global bool
	cmd := &cobra.Command{
		Use:     "rm [scope] <topic>",
		Aliases: []string{"remove", "delete"},
		Short:   "Remove a memory topic and its MEMORY.md index line",
		Args:    cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			writer, err := inbox.CurrentMemoryWriter(tmux.New(), os.Getenv("TMUX_PANE"))
			if err != nil {
				return err
			}
			scope, topicArg, err := parseScopeAndTopic(cmd, args, global)
			if err != nil {
				return err
			}
			if err := writer.CheckOwn(scope); err != nil {
				return err
			}
			memRoot, err := config.MemoryDir()
			if err != nil {
				return err
			}
			id, err := memory.TopicID(topicArg)
			if err != nil {
				return err
			}
			if err := memory.RemoveTopic(memRoot, scope, id); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Removed %s/%s\n", scope, id)
			return nil
		},
	}
	cmd.Flags().BoolVar(&global, "global", false, "remove from _global")
	return cmd
}

func newMemorySearchCmd() *cobra.Command {
	var project string
	var all, asJSON bool
	cmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Search shared memory entries by substring",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			memRoot, err := config.MemoryDir()
			if err != nil {
				return err
			}
			var hits []memory.SearchHit
			if !all && (project == memory.ManagerScope || project == memory.GlobalScope) {
				if err := checkCodexManagerMemoryRead(tmux.New(), project); err != nil {
					return err
				}
				hits, err = memory.Search(memRoot, project, args[0])
				if err != nil {
					return err
				}
			} else {
				isCodexMgr, cerr := callerIsCodexManager(tmux.New(), "dev memory search")
				if cerr != nil {
					return cerr
				}
				if isCodexMgr {
					if all {
						return errors.New("refused in the Codex manager: dev memory search --all is outside the manager's role")
					}
					if project != "" {
						return fmt.Errorf("refused in the Codex manager: memory scope %q is outside allowed read scopes (%s, %s)", project, memory.ManagerScope, memory.GlobalScope)
					}
					for _, s := range []string{memory.ManagerScope, memory.GlobalScope} {
						if err := memory.CheckScopeContained(memRoot, s); err != nil {
							return err
						}
						scopeHits, serr := memory.Search(memRoot, s, args[0])
						if serr != nil {
							return serr
						}
						hits = append(hits, scopeHits...)
					}
				} else {
					scope := project
					if !all && scope == "" {
						if resolved, err := resolveMemoryScope(cmd, ""); err == nil {
							scope = resolved
						}
					}
					hits, err = memory.Search(memRoot, scope, args[0])
					if err != nil {
						return err
					}
				}
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), hits)
			}
			if len(hits) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "No matches.")
				return nil
			}
			for _, h := range hits {
				fmt.Fprintf(cmd.OutOrStdout(), "%s/%s [%s] — %s\n", h.Scope, h.ID, cmp.Or(h.Type, "note"), h.Snippet)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "limit search to one scope")
	cmd.Flags().BoolVar(&all, "all", false, "search all scopes (default when outside a project)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func newMemoryContextCmd() *cobra.Command {
	var maxBytes int
	var noGlobal, withState, global bool
	cmd := &cobra.Command{
		Use:   "context [scope]",
		Short: "Render bounded prompt context summary for a scope",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			scope := ""
			if global {
				scope = memory.GlobalScope
			} else {
				explicit := ""
				if len(args) > 0 {
					explicit = args[0]
				}
				var err error
				scope, err = resolveMemoryScope(cmd, explicit)
				if err != nil {
					return err
				}
			}
			if err := checkCodexManagerMemoryRead(tmux.New(), scope); err != nil {
				return err
			}
			if !noGlobal && scope != memory.GlobalScope {
				if err := checkCodexManagerMemoryRead(tmux.New(), memory.GlobalScope); err != nil {
					return err
				}
			}
			memRoot, err := config.MemoryDir()
			if err != nil {
				return err
			}
			lastSession := ""
			if withState && scope != memory.GlobalScope && scope != memory.ManagerScope {
				// The server this runs in, by $TMUX (<socket>,<pid>,<session>); outside tmux the default one
				socket, _, _ := strings.Cut(os.Getenv("TMUX"), ",")
				if lastSession, err = inbox.LastSessionPath(socket, "boss-"+scope); err != nil {
					return err
				}
			}
			text, err := memory.RenderContext(memRoot, scope, memory.ContextOptions{
				MaxBytes:        maxBytes,
				IncludeGlobal:   !noGlobal,
				LastSessionPath: lastSession,
			})
			if err != nil {
				return err
			}
			if text != "" {
				fmt.Fprintln(cmd.OutOrStdout(), text)
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&maxBytes, "max-bytes", memory.DefaultMaxBytes, "byte budget")
	cmd.Flags().BoolVar(&noGlobal, "no-global", false, "omit _global memory summary")
	cmd.Flags().BoolVar(&withState, "with-state", true, "include boss last-session state note if present")
	cmd.Flags().BoolVar(&global, "global", false, "render _global scope")
	return cmd
}

func newMemoryMigrateCmd() *cobra.Command {
	var apply, dryRun, linkClaude, includeUnmatched, force, skipPerm, asJSON bool
	var project string
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Migrate Claude project memories to ~/.config/dev/memory (preview/dry-run by default)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := refuseCodexManager(tmux.New(), "dev memory migrate"); err != nil {
				return err
			}
			effectiveDryRun := !apply || dryRun
			if !effectiveDryRun {
				writer, err := inbox.CurrentMemoryWriter(tmux.New(), os.Getenv("TMUX_PANE"))
				if err != nil {
					return err
				}
				if writer.Kind != "" {
					return fmt.Errorf("dev memory migrate --apply writes every project's memory: not from %s", writer.Kind)
				}
			}

			claudeDir, err := config.ClaudeConfigDir()
			if err != nil {
				return err
			}
			memRoot, err := config.MemoryDir()
			if err != nil {
				return err
			}
			mgrDir, err := config.ManagerDir()
			if err != nil {
				return err
			}
			projects, err := optionalProjects(cmd)
			if err != nil {
				return err
			}

			var active map[string]bool
			if linkClaude && !effectiveDryRun {
				var aerr error
				active, aerr = activeClaudeProjects()
				if aerr != nil && !force {
					return fmt.Errorf("cannot verify running Claude sessions before --link-claude (%w); stop tmux or pass --force", aerr)
				}
			}

			rep, err := memory.Migrate(memory.MigrateOptions{
				ClaudeDir:            claudeDir,
				MemoryRoot:           memRoot,
				ManagerDir:           mgrDir,
				Projects:             projects,
				FilterProject:        project,
				IncludeUnmatched:     includeUnmatched,
				DryRun:               effectiveDryRun,
				Force:                force,
				LinkClaude:           linkClaude,
				SkipPermissionCheck:  skipPerm,
				ActiveClaudeProjects: active,
				Now:                  time.Now(),
			})
			if err != nil {
				return err
			}
			if asJSON {
				if err := writeJSON(cmd.OutOrStdout(), rep); err != nil {
					return err
				}
			} else {
				w := cmd.OutOrStdout()
				if rep.DryRun {
					fmt.Fprintf(w, "DRY-RUN preview (no files modified; target: %s)\n", memRoot)
				} else {
					fmt.Fprintf(w, "Migrated to %s\n", memRoot)
				}
				if len(rep.Results) == 0 {
					fmt.Fprintln(w, "No matching Claude project memories found.")
					return nil
				}
				for _, r := range rep.Results {
					if r.SkippedLinked {
						fmt.Fprintf(w, "- %s (%s): already linked\n", r.TargetScope, r.Slug)
						continue
					}
					fmt.Fprintf(w, "- %s (%s): copied=%d merged=%d overwritten=%d unchanged=%d conflicts=%d",
						cmp.Or(r.TargetScope, r.Slug), r.Slug, r.Copied, r.Merged, r.Overwritten, r.Unchanged, len(r.Conflicts))
					if r.Linked {
						fmt.Fprintf(w, " [link -> %s, backup: %s]", r.TargetScope, r.BackupPath)
					}
					fmt.Fprintln(w)
					for _, c := range r.Conflicts {
						fmt.Fprintf(w, "    conflict: %s (%s)\n", c.RelPath, c.Reason)
					}
					for _, warn := range r.Warnings {
						fmt.Fprintf(w, "    ⚠ %s\n", warn)
					}
					for _, e := range r.Errors {
						fmt.Fprintf(w, "    ❌ %s\n", e)
					}
				}
			}
			if rep.DryRun {
				if !asJSON {
					fmt.Fprintln(cmd.OutOrStdout(), "\nRe-run with --apply (and optionally --link-claude) to perform these changes.")
				}
				return nil
			}
			errCount, conflictCount := 0, 0
			for _, r := range rep.Results {
				errCount += len(r.Errors)
				if !force {
					conflictCount += len(r.Conflicts)
				}
			}
			if errCount > 0 || conflictCount > 0 {
				return fmt.Errorf("migrate finished with %d errors and %d conflicts (see details above)", errCount, conflictCount)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&apply, "apply", false, "apply migration changes (without --apply, only previews)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "preview changes without writing (default true unless --apply)")
	cmd.Flags().BoolVar(&linkClaude, "link-claude", false, "replace migrated Claude memory dirs with symlinks after backing up")
	cmd.Flags().StringVar(&project, "project", "", "only migrate one project scope or Claude slug")
	cmd.Flags().BoolVar(&includeUnmatched, "include-unmatched", false, "also migrate non-tmp dirs not matched in projects.toml")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite conflicts and ignore active session check")
	cmd.Flags().BoolVar(&skipPerm, "skip-permission-check", false, "skip verifying settings.json Edit allow rule before linking")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func newMemoryDoctorCmd() *cobra.Command {
	var project string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check cross-model memory, Claude linking, secret guard, and rules alignment (read-only)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := refuseCodexManager(tmux.New(), "dev memory doctor"); err != nil {
				return err
			}
			claudeDir, err := config.ClaudeConfigDir()
			if err != nil {
				return err
			}
			memRoot, err := config.MemoryDir()
			if err != nil {
				return err
			}
			mgrDir, err := config.ManagerDir()
			if err != nil {
				return err
			}
			home, _ := os.UserHomeDir()
			codexDir := os.Getenv("CODEX_HOME")
			if codexDir == "" && home != "" {
				codexDir = filepath.Join(home, ".codex")
			}
			geminiDir := ""
			if home != "" {
				geminiDir = filepath.Join(home, ".gemini")
			}
			projects, err := optionalProjects(cmd)
			if err != nil {
				return err
			}
			rep, err := memory.Diagnose(memory.DoctorOptions{
				ClaudeDir:     claudeDir,
				CodexDir:      codexDir,
				GeminiDir:     geminiDir,
				MemoryRoot:    memRoot,
				ManagerDir:    mgrDir,
				Projects:      projects,
				FilterProject: project,
			})
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), rep)
			}
			w := cmd.OutOrStdout()
			fmt.Fprintf(w, "Memory root: %s\n", rep.MemoryRoot)
			g := rep.Global
			fmt.Fprintf(w, "Global rules (%s): exists=%t\n", g.CanonicalPath, g.CanonicalExists)
			fmt.Fprintf(w, "  Claude CLAUDE.md: exists=%t imports_global=%t instruction_files=%s settings_allow=%t secret_guard=%t (covers_dev_memory=%t)\n",
				g.ClaudeRulesExists, g.ClaudeImportsGlobal, cmp.Or(g.ClaudeInstructionFiles, "unknown"), g.ClaudeAllowOK, g.SecretGuardExists, g.SecretGuardCoversDest)
			fmt.Fprintf(w, "  Codex AGENTS.md: %s (%s), global rules: %s\n", cmp.Or(g.CodexStatus, "unknown"), g.CodexRulesPath, g.CodexDelivery)
			fmt.Fprintf(w, "  Gemini config/AGENTS.md: exists=%t  GEMINI.md non-empty=%t\n", g.GeminiAgentsExists, g.GeminiRootNonEmpty)
			for _, warn := range g.Warnings {
				fmt.Fprintf(w, "  ⚠ %s\n", warn)
			}
			fmt.Fprintln(w, "\nProjects:")
			for _, p := range rep.Projects {
				fmt.Fprintf(w, "  %-24s topics=%-3d index=%-3d claude=%-10s share=%-5t rules=%s\n",
					p.Name, p.TopicCount, p.IndexLines, p.ClaudeStatus, p.ShareMemory, p.RulesStatus)
				for _, warn := range p.Warnings {
					fmt.Fprintf(w, "    ⚠ %s\n", warn)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "inspect one project only")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func parseScopeAndTopic(cmd *cobra.Command, args []string, global bool) (scope, topic string, err error) {
	if global {
		if len(args) != 1 {
			return "", "", errors.New("pass only <topic> when --global is set")
		}
		return memory.GlobalScope, args[0], nil
	}
	if len(args) == 2 {
		if err := memory.ValidateScope(args[0]); err != nil {
			return "", "", err
		}
		return args[0], args[1], nil
	}
	scope, err = resolveMemoryScope(cmd, "")
	if err != nil {
		return "", "", err
	}
	return scope, args[0], nil
}

func resolveMemoryScope(cmd *cobra.Command, explicit string) (string, error) {
	if explicit != "" {
		if err := memory.ValidateScope(explicit); err != nil {
			return "", err
		}
		return explicit, nil
	}
	if pane := os.Getenv("TMUX_PANE"); pane != "" {
		out, err := tmux.New().Run("display-message", "-p", "-t", pane, "#{session_name}\t#{@project}")
		if err == nil {
			sess, proj, _ := strings.Cut(strings.TrimSuffix(out, "\n"), "\t")
			sess, proj = strings.TrimSpace(sess), strings.TrimSpace(proj)
			if sess == herd.Manager {
				return memory.ManagerScope, nil
			}
			if proj != "" {
				return proj, nil
			}
		}
	}
	cwd, err := os.Getwd()
	if err == nil {
		cwdReal, _ := filepath.EvalSymlinks(cwd)
		repoRoot := memory.GitRepoRoot(cwd)
		mgrDir, _ := config.ManagerDir()
		if mgrDir != "" && sameDirPath(cwd, cwdReal, "", mgrDir) {
			return memory.ManagerScope, nil
		}
		if projects, perr := optionalProjects(cmd); perr == nil {
			for _, p := range projects {
				pdir, derr := p.Dir()
				if derr != nil {
					continue
				}
				if sameDirPath(cwd, cwdReal, repoRoot, pdir) {
					return p.Name, nil
				}
			}
		}
	}
	return "", errors.New("cannot detect project scope from tmux or working directory; pass <scope> explicitly or --global")
}

func sameDirPath(cwd, cwdReal, repoRoot, target string) bool {
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	realTarget, err := filepath.EvalSymlinks(absTarget)
	if err != nil {
		realTarget = filepath.Clean(absTarget)
	}
	for _, cand := range []string{cwd, cwdReal, repoRoot} {
		if cand == "" {
			continue
		}
		cleanCand := filepath.Clean(cand)
		if cleanCand == absTarget || cleanCand == realTarget {
			return true
		}
		if strings.HasPrefix(cleanCand, realTarget+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func optionalProjects(cmd *cobra.Command) ([]config.Project, error) {
	path, err := config.DefaultPath()
	if err != nil {
		return nil, err
	}
	projects, err := config.Load(path, reservedNames(cmd))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return projects, err
}

func activeClaudeProjects() (map[string]bool, error) {
	active := map[string]bool{}
	type row struct {
		Session string `tmux:"session_name"`
		Project string `tmux:"@project"`
		Cmd     string `tmux:"pane_current_command"`
	}
	rows, err := tmux.Query[row](tmux.New(), "list-panes", "-a")
	if err != nil {
		if tmux.IsNoServer(err) || errors.Is(err, tmux.ErrNoSocket) {
			return active, nil
		}
		return nil, err
	}
	for _, r := range rows {
		if !agent.ClaudeCommand(strings.TrimSpace(r.Cmd)) {
			continue
		}
		if r.Session == herd.Manager {
			active[memory.ManagerScope] = true
		} else if proj := strings.TrimSpace(r.Project); proj != "" {
			active[proj] = true
		}
	}
	return active, nil
}

func writeJSON(w io.Writer, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(data))
	return err
}
