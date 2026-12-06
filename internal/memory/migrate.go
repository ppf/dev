package memory

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/config"
)

// ClaudeSource describes a discovered ~/.claude/projects/<slug>/memory directory.
type ClaudeSource struct {
	Slug          string `json:"slug"`
	SourceDir     string `json:"source_dir"`
	TargetScope   string `json:"target_scope"`
	Matched       bool   `json:"matched"`
	MatchReason   string `json:"match_reason,omitempty"`
	FileCount     int    `json:"file_count"`
	AlreadyLinked bool   `json:"already_linked"`
	LinkTarget    string `json:"link_target,omitempty"`
}

// MigrateOptions controls Migrate execution.
type MigrateOptions struct {
	ClaudeDir            string
	MemoryRoot           string
	ManagerDir           string
	Projects             []config.Project
	FilterProject        string
	IncludeUnmatched     bool
	DryRun               bool
	Force                bool
	LinkClaude           bool
	SkipPermissionCheck  bool
	ActiveClaudeProjects map[string]bool
	Now                  time.Time
}

// Conflict records a non-identical file skipped during migration unless --force is passed.
type Conflict struct {
	RelPath string `json:"rel_path"`
	Reason  string `json:"reason"`
}

// SourceMigrateResult summarizes migration actions for one Claude source directory.
type SourceMigrateResult struct {
	ClaudeSource
	Copied        int        `json:"copied"`
	Merged        int        `json:"merged"`
	Overwritten   int        `json:"overwritten"`
	Unchanged     int        `json:"unchanged"`
	SkippedLinked bool       `json:"skipped_linked,omitempty"`
	SkippedReason string     `json:"skipped_reason,omitempty"`
	Conflicts     []Conflict `json:"conflicts,omitempty"`
	Linked        bool       `json:"linked,omitempty"`
	BackupPath    string     `json:"backup_path,omitempty"`
	Warnings      []string   `json:"warnings,omitempty"`
	Errors        []string   `json:"errors,omitempty"`
}

// MigrateReport summarizes a complete Migrate run.
type MigrateReport struct {
	DryRun  bool                  `json:"dry_run"`
	Results []SourceMigrateResult `json:"results"`
}

// ClaudeSlug converts an absolute directory path into Claude Code's project directory slug.
func ClaudeSlug(absPath string) string {
	clean := filepath.Clean(absPath)
	return strings.Map(func(r rune) rune {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			return r
		}
		return '-'
	}, clean)
}

// GitRepoRoot returns the main repository root (resolving worktrees via --git-common-dir), or "" if dir is not in git.
func GitRepoRoot(dir string) string {
	if dir == "" {
		return ""
	}
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	common := filepath.Clean(strings.TrimSpace(string(out)))
	if filepath.Base(common) == ".git" {
		return filepath.Dir(common)
	}
	return ""
}

// ClaudeCandidateSlugs returns deduplicated Claude slug candidates for projectDir (raw path, symlink-resolved path,
// and git common-dir root if inside a git repo).
func ClaudeCandidateSlugs(projectDir string) []string {
	if projectDir == "" {
		return nil
	}
	abs, err := filepath.Abs(projectDir)
	if err != nil {
		abs = filepath.Clean(projectDir)
	}
	paths := []string{abs}
	if realDir, err := filepath.EvalSymlinks(abs); err == nil && realDir != abs {
		paths = append(paths, realDir)
	}
	if repo := GitRepoRoot(abs); repo != "" {
		paths = append(paths, repo)
		if realRepo, err := filepath.EvalSymlinks(repo); err == nil && realRepo != repo {
			paths = append(paths, realRepo)
		}
	}
	var slugs []string
	for _, p := range paths {
		s := ClaudeSlug(p)
		if !slices.Contains(slugs, s) {
			slugs = append(slugs, s)
		}
	}
	return slugs
}

// IsClaudeLinked reports whether Claude's project memory dir for projectDir symlinks to <memRoot>/<scope>.
func IsClaudeLinked(claudeDir, projectDir, memRoot, scope string) bool {
	if claudeDir == "" || projectDir == "" || memRoot == "" || ValidateScope(scope) != nil {
		return false
	}
	dest := filepath.Join(memRoot, scope)
	destReal, derr := filepath.EvalSymlinks(dest)
	if derr != nil {
		destReal = filepath.Clean(dest)
	}
	for _, slug := range ClaudeCandidateSlugs(projectDir) {
		memPath := filepath.Join(claudeDir, "projects", slug, "memory")
		info, err := os.Lstat(memPath)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		if srcReal, serr := filepath.EvalSymlinks(memPath); serr == nil && srcReal == destReal {
			return true
		}
	}
	return false
}

// SuggestedClaudeAllowRule returns the Claude settings.json Edit allow rule for memRoot.
func SuggestedClaudeAllowRule(memRoot string) string {
	abs, err := filepath.Abs(memRoot)
	if err != nil {
		abs = filepath.Clean(memRoot)
	}
	return "Edit(//" + strings.TrimPrefix(filepath.ToSlash(abs), "/") + "/**)"
}

// HasClaudeMemoryPermission checks whether <claudeDir>/settings.json or settings.local.json allows Edit(...) under memRoot.
func HasClaudeMemoryPermission(claudeDir, memRoot string) (ok bool, suggested string, err error) {
	suggested = SuggestedClaudeAllowRule(memRoot)
	if claudeDir == "" {
		return false, suggested, nil
	}
	absMem, _ := filepath.Abs(memRoot)
	realMem, _ := filepath.EvalSymlinks(absMem)
	home, _ := os.UserHomeDir()
	for _, name := range []string{"settings.json", "settings.local.json"} {
		path := filepath.Join(claudeDir, name)
		data, rerr := os.ReadFile(path)
		if errors.Is(rerr, fs.ErrNotExist) {
			continue
		}
		if rerr != nil {
			return false, suggested, rerr
		}
		var cfg struct {
			Permissions struct {
				Allow []string `json:"allow"`
			} `json:"permissions"`
		}
		if jerr := json.Unmarshal(data, &cfg); jerr != nil {
			return false, suggested, fmt.Errorf("parse %s: %w", path, jerr)
		}
		for _, rule := range cfg.Permissions.Allow {
			if matchesEditRule(rule, absMem, realMem, home) {
				return true, suggested, nil
			}
		}
	}
	return false, suggested, nil
}

func matchesEditRule(rule, absMem, realMem, home string) bool {
	if !strings.HasPrefix(rule, "Edit(") || !strings.HasSuffix(rule, ")") {
		return false
	}
	pattern := strings.TrimSuffix(strings.TrimPrefix(rule, "Edit("), ")")
	switch {
	case strings.HasPrefix(pattern, "//"):
		pattern = "/" + strings.TrimPrefix(pattern, "//")
	case strings.HasPrefix(pattern, "~/") && home != "" && home != "/":
		pattern = filepath.Join(home, strings.TrimPrefix(pattern, "~/"))
	default:
		// Single leading "/" or relative paths are settings-relative in Claude Code and do not grant access under memRoot.
		return false
	}
	pattern = filepath.ToSlash(pattern)
	// Strip trailing glob wildcards to find covered root prefix.
	prefix := strings.TrimRight(pattern, "*")
	prefix = strings.TrimSuffix(prefix, "/")
	if prefix == "" {
		return false
	}
	for _, target := range []string{absMem, realMem} {
		if target == "" {
			continue
		}
		t := filepath.ToSlash(filepath.Clean(target))
		if t == prefix || strings.HasPrefix(t, prefix+"/") {
			return true
		}
	}
	return false
}

// SecretGuardCoversMemory checks whether <claudeDir>/hooks/memory-secret-guard.py exists and matches memRoot.
func SecretGuardCoversMemory(claudeDir, memRoot string) (exists, covers bool) {
	if claudeDir == "" {
		return false, false
	}
	data, err := os.ReadFile(filepath.Join(claudeDir, "hooks", "memory-secret-guard.py"))
	if err != nil {
		return false, false
	}
	text := string(data)
	base := filepath.ToSlash(filepath.Join(filepath.Base(filepath.Dir(memRoot)), filepath.Base(memRoot)))
	return true, strings.Contains(text, base) || strings.Contains(text, "dev/memory")
}

// DiscoverClaude inspects <claudeDir>/projects/*/memory and maps each non-empty (or linked) dir to a dev scope.
func DiscoverClaude(claudeDir, memRoot, managerDir string, projects []config.Project) ([]ClaudeSource, error) {
	if claudeDir == "" {
		return nil, errors.New("memory: empty claude config directory")
	}
	projectsRoot := filepath.Join(claudeDir, "projects")
	entries, err := os.ReadDir(projectsRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("memory: scan %s: %w", projectsRoot, err)
	}

	slugToScope := map[string]string{}
	slugReason := map[string]string{}
	ambiguousSlugs := map[string][]string{}

	addCandidate := func(slug, scope, reason string) {
		if existing, exists := slugToScope[slug]; exists {
			if existing != scope {
				ambiguousSlugs[slug] = append(ambiguousSlugs[slug], existing, scope)
			}
			return
		}
		if _, isAmb := ambiguousSlugs[slug]; isAmb {
			ambiguousSlugs[slug] = append(ambiguousSlugs[slug], scope)
			return
		}
		slugToScope[slug] = scope
		slugReason[slug] = reason
	}

	exactSlugs := func(dir string) []string {
		abs, err := filepath.Abs(dir)
		if err != nil {
			abs = filepath.Clean(dir)
		}
		out := []string{ClaudeSlug(abs)}
		if realDir, err := filepath.EvalSymlinks(abs); err == nil && realDir != abs {
			s := ClaudeSlug(realDir)
			if !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
		return out
	}

	// Pass 1: exact directory path matches take precedence across all projects (and manager).
	for _, p := range projects {
		dir, err := p.Dir()
		if err != nil || ValidateScope(p.Name) != nil {
			continue
		}
		for _, slug := range exactSlugs(dir) {
			addCandidate(slug, p.Name, "projects.toml")
		}
	}
	if managerDir != "" {
		for _, slug := range exactSlugs(managerDir) {
			addCandidate(slug, ManagerScope, "manager")
		}
	}

	// Pass 2: Git-common-dir fallbacks (worktrees), flagging ambiguous shared repo roots instead of picking by order.
	for _, p := range projects {
		dir, err := p.Dir()
		if err != nil || ValidateScope(p.Name) != nil {
			continue
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			abs = filepath.Clean(dir)
		}
		repo := GitRepoRoot(abs)
		if repo == "" {
			continue
		}
		for _, cand := range []string{repo} {
			for _, slug := range exactSlugs(cand) {
				if _, exact := slugToScope[slug]; exact && slugReason[slug] == "projects.toml" {
					// Already claimed by an exact project path match at repo root; do not steal or mark ambiguous.
					continue
				}
				addCandidate(slug, p.Name, "projects.toml (git root)")
			}
		}
	}
	for slug, list := range ambiguousSlugs {
		delete(slugToScope, slug)
		delete(slugReason, slug)
		_ = list
	}

	var sources []ClaudeSource
	for _, e := range entries {
		slug := e.Name()
		if !e.IsDir() || strings.HasPrefix(slug, ".") {
			continue
		}
		scope, matched := slugToScope[slug]
		if !matched && (strings.HasPrefix(slug, "-private-tmp-") || strings.HasPrefix(slug, "-tmp-")) {
			continue
		}
		memDir := filepath.Join(projectsRoot, slug, "memory")
		info, err := os.Lstat(memDir)
		if err != nil {
			continue
		}
		linked := info.Mode()&os.ModeSymlink != 0
		linkTarget := ""
		if linked {
			linkTarget, _ = os.Readlink(memDir)
		} else if !info.IsDir() {
			continue
		}

		files, err := collectSourceFiles(memDir)
		if err != nil && !linked {
			continue
		}
		if len(files) == 0 && !linked {
			continue
		}

		reason := slugReason[slug]
		if !matched {
			// Preserve an explicit unmatched slug so user can decide (never guess _global from ~/.claude).
			scope = strings.TrimPrefix(slug, "-")
			if ValidateScope(scope) != nil {
				scope = ""
			}
			if list := ambiguousSlugs[slug]; len(list) > 0 {
				reason = fmt.Sprintf("ambiguous git root (%s)", strings.Join(dedupeStrings(list), ", "))
			} else {
				reason = "unmatched"
			}
		}
		alreadyLinked := false
		if linked && matched && memRoot != "" {
			destReal, derr := filepath.EvalSymlinks(filepath.Join(memRoot, scope))
			srcReal, serr := filepath.EvalSymlinks(memDir)
			if derr == nil && serr == nil && srcReal == destReal {
				alreadyLinked = true
			}
		}

		sources = append(sources, ClaudeSource{
			Slug:          slug,
			SourceDir:     memDir,
			TargetScope:   scope,
			Matched:       matched,
			MatchReason:   reason,
			FileCount:     len(files),
			AlreadyLinked: alreadyLinked,
			LinkTarget:    linkTarget,
		})
	}
	slices.SortFunc(sources, func(a, b ClaudeSource) int {
		return cmp.Or(strings.Compare(a.TargetScope, b.TargetScope), strings.Compare(a.Slug, b.Slug))
	})
	return sources, nil
}

// Migrate copies matched (or unmatched with IncludeUnmatched) Claude memory directories into MemoryRoot and,
// when LinkClaude is set, replaces the migrated Claude memory dirs with symlinks after backing up the originals.
func Migrate(opts MigrateOptions) (MigrateReport, error) {
	if opts.MemoryRoot == "" {
		return MigrateReport{}, errors.New("memory: empty memory root")
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	if opts.LinkClaude && !opts.DryRun && !opts.SkipPermissionCheck {
		ok, suggested, err := HasClaudeMemoryPermission(opts.ClaudeDir, opts.MemoryRoot)
		if err != nil {
			return MigrateReport{}, fmt.Errorf("memory migrate: check Claude settings: %w", err)
		}
		if !ok {
			return MigrateReport{}, fmt.Errorf("refusing --link-claude: %s/settings.json lacks %q in permissions.allow (add it first so Claude can write through the symlink, or pass --skip-permission-check)", opts.ClaudeDir, suggested)
		}
	}

	sources, err := DiscoverClaude(opts.ClaudeDir, opts.MemoryRoot, opts.ManagerDir, opts.Projects)
	if err != nil {
		return MigrateReport{}, err
	}
	report := MigrateReport{DryRun: opts.DryRun}
	for _, src := range sources {
		if opts.FilterProject != "" && src.TargetScope != opts.FilterProject && src.Slug != opts.FilterProject {
			continue
		}
		if !src.Matched && !opts.IncludeUnmatched && opts.FilterProject == "" {
			continue
		}
		res := migrateOne(src, opts)
		report.Results = append(report.Results, res)
	}
	return report, nil
}

func migrateOne(src ClaudeSource, opts MigrateOptions) SourceMigrateResult {
	res := SourceMigrateResult{ClaudeSource: src}
	if src.AlreadyLinked {
		res.SkippedLinked = true
		res.SkippedReason = "already linked to shared memory"
		return res
	}
	if src.TargetScope == "" || ValidateScope(src.TargetScope) != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("invalid target scope %q for slug %s", src.TargetScope, src.Slug))
		return res
	}
	destDir := filepath.Join(opts.MemoryRoot, src.TargetScope)
	files, err := collectSourceFiles(src.SourceDir)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return res
	}

	stamp := opts.Now.Format("20060102-150405")
	copiedBytes := make(map[string][]byte, len(files))

	runCopy := func() {
		for _, rel := range files {
			if !strings.Contains(rel, "/") && rel != IndexFile && strings.HasSuffix(rel, ".md") {
				base := strings.TrimSuffix(rel, ".md")
				if slices.Contains(reservedTopicBases, strings.ToLower(base)) {
					res.Warnings = append(res.Warnings, fmt.Sprintf("%s uses reserved topic filename and is hidden from dev memory list/show", rel))
				}
			}
			srcFile := filepath.Join(src.SourceDir, rel)
			srcData, err := os.ReadFile(srcFile)
			if err != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("read %s: %v", rel, err))
				continue
			}
			if strings.HasSuffix(rel, ".md") {
				if serr := CheckSecrets(string(srcData)); serr != nil {
					res.Errors = append(res.Errors, fmt.Sprintf("blocked secret in %s: %v", rel, serr))
					continue
				}
			}
			copiedBytes[rel] = srcData
			dstFile := filepath.Join(destDir, rel)
			dstData, derr := os.ReadFile(dstFile)
			switch {
			case errors.Is(derr, fs.ErrNotExist):
				if !opts.DryRun {
					if err := writeMigratedFile(dstFile, srcData); err != nil {
						res.Errors = append(res.Errors, fmt.Sprintf("write %s: %v", rel, err))
						continue
					}
				}
				res.Copied++
			case derr != nil:
				res.Errors = append(res.Errors, fmt.Sprintf("stat %s: %v", rel, derr))
			case bytes.Equal(srcData, dstData):
				res.Unchanged++
			case rel == IndexFile:
				merged, addedLines, totalLines := unionMergeIndex(string(dstData), string(srcData))
				if addedLines == 0 {
					res.Unchanged++
					continue
				}
				if !opts.DryRun {
					if err := writeMigratedFile(dstFile, []byte(merged)); err != nil {
						res.Errors = append(res.Errors, fmt.Sprintf("merge %s: %v", rel, err))
						continue
					}
				}
				res.Merged++
				if totalLines > IndexLineWarn {
					res.Warnings = append(res.Warnings, fmt.Sprintf("%s reached %d lines (> %d Claude auto-load limit)", IndexFile, totalLines, IndexLineWarn))
				}
			case opts.Force:
				if !opts.DryRun {
					bakDst := nextBackupPath(dstFile, filepath.Base(dstFile)+".pre-migrate."+stamp)
					if err := atomicWriteFile(bakDst, dstData, 0o644); err != nil {
						res.Errors = append(res.Errors, fmt.Sprintf("backup overwrite %s: %v", rel, err))
						continue
					}
					if err := writeMigratedFile(dstFile, srcData); err != nil {
						res.Errors = append(res.Errors, fmt.Sprintf("overwrite %s: %v", rel, err))
						continue
					}
				}
				res.Overwritten++
			default:
				res.Conflicts = append(res.Conflicts, Conflict{RelPath: rel, Reason: "destination exists with different content (re-run with --force to overwrite)"})
			}
		}

		if !opts.LinkClaude {
			return
		}
		if len(res.Errors) > 0 || (len(res.Conflicts) > 0 && !opts.Force) {
			res.Warnings = append(res.Warnings, "skipped linking because copy/merge had unresolved conflicts or errors")
			return
		}
		if opts.ActiveClaudeProjects[src.TargetScope] && !opts.Force {
			res.Warnings = append(res.Warnings, fmt.Sprintf("skipped linking %s: active Claude session running in project (close it first or pass --force)", src.TargetScope))
			return
		}
		backupPath := nextBackupPath(src.SourceDir, "memory.pre-migrate."+stamp)
		if opts.DryRun {
			res.Linked = true
			res.BackupPath = backupPath
			return
		}
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("mkdir %s: %v", destDir, err))
			return
		}
		if err := os.Rename(src.SourceDir, backupPath); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("backup rename %s: %v", src.SourceDir, err))
			return
		}
		if err := os.Symlink(destDir, src.SourceDir); err != nil {
			// Rollback rename if creating the symlink fails; report clearly if rollback itself fails.
			if rerr := os.Rename(backupPath, src.SourceDir); rerr != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("symlink %s -> %s failed (%v) AND rollback rename from backup %s failed (%v)", src.SourceDir, destDir, err, backupPath, rerr))
			} else {
				res.Errors = append(res.Errors, fmt.Sprintf("symlink %s -> %s: %v", src.SourceDir, destDir, err))
			}
			return
		}
		// Detect concurrent writes that landed in source between copy and rename.
		if postFiles, perr := collectSourceFiles(backupPath); perr == nil {
			for _, rel := range postFiles {
				postData, rerr := os.ReadFile(filepath.Join(backupPath, rel))
				if rerr != nil {
					continue
				}
				prev, existed := copiedBytes[rel]
				if !existed || !bytes.Equal(prev, postData) {
					res.Warnings = append(res.Warnings, fmt.Sprintf("%s changed concurrently during migration; check backup %s", rel, filepath.Join(backupPath, rel)))
				}
			}
		}
		res.Linked = true
		res.BackupPath = backupPath
	}

	if opts.DryRun {
		runCopy()
	} else {
		if err := withScopeLock(destDir, func() error { runCopy(); return nil }); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("lock %s: %v", destDir, err))
		}
	}
	return res
}

func writeMigratedFile(dst string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return atomicWriteFile(dst, data, 0o644)
}

func collectSourceFiles(srcDir string) ([]string, error) {
	resolvedSrc, err := filepath.EvalSymlinks(srcDir)
	if err != nil {
		return nil, err
	}
	var files []string
	err = filepath.WalkDir(resolvedSrc, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := d.Name()
		if path != resolvedSrc && strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(name, ".tmp") || name == ".DS_Store" || name == ".memory.lock" {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if _, ok := safeSubpath(resolvedSrc, path); !ok {
				// Ignore symlinks pointing outside the source memory tree.
				return nil
			}
		}
		rel, err := filepath.Rel(resolvedSrc, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	slices.Sort(files)
	return files, err
}

func unionMergeIndex(dst, src string) (merged string, addedLines, totalLines int) {
	dstNorm := strings.ReplaceAll(dst, "\r\n", "\n")
	srcNorm := strings.ReplaceAll(src, "\r\n", "\n")
	var lines []string
	if strings.TrimSpace(dstNorm) != "" {
		lines = strings.Split(strings.TrimRight(dstNorm, "\n"), "\n")
	}
	seenTargets := make(map[string]bool, len(lines))
	seenExact := make(map[string]bool, len(lines))
	for _, l := range lines {
		if m := indexLinkRe.FindStringSubmatch(l); m != nil {
			seenTargets[m[1]] = true
		}
		if t := strings.TrimSpace(l); t != "" {
			seenExact[t] = true
		}
	}
	for _, l := range strings.Split(strings.TrimRight(srcNorm, "\n"), "\n") {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			continue
		}
		if m := indexLinkRe.FindStringSubmatch(trimmed); m != nil {
			if seenTargets[m[1]] {
				continue
			}
			seenTargets[m[1]] = true
			lines = append(lines, l)
			addedLines++
			continue
		}
		if !seenExact[trimmed] {
			seenExact[trimmed] = true
			lines = append(lines, l)
			addedLines++
		}
	}
	totalLines = len(lines)
	if len(lines) == 0 {
		return "", addedLines, 0
	}
	return strings.Join(lines, "\n") + "\n", addedLines, totalLines
}

func nextBackupPath(srcDir, baseName string) string {
	parent := filepath.Dir(srcDir)
	for i := 1; ; i++ {
		name := baseName
		if i > 1 {
			name = fmt.Sprintf("%s.%d", baseName, i)
		}
		candidate := filepath.Join(parent, name)
		if _, err := os.Lstat(candidate); errors.Is(err, fs.ErrNotExist) {
			return candidate
		}
	}
}

func dedupeStrings(in []string) []string {
	var out []string
	for _, s := range in {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
