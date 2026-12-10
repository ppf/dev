package todo

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/sidebar"
)

// ImportSkippedFile records one broken file or skipped project encountered during history import.
// Reason never contains client text from items.
type ImportSkippedFile struct {
	Path   string
	Reason string
}

// ImportProjectReport summarizes imported rows for one project.
type ImportProjectReport struct {
	Project    string
	Imported   int
	Superseded int
	Duplicate  int
}

// ImportReport summarizes one run of ImportHistoryCopies.
type ImportReport struct {
	CopiesScanned int
	Projects      []ImportProjectReport
	Skipped       []ImportSkippedFile
}

// TotalImported returns the total number of new rows appended across all projects.
func (r ImportReport) TotalImported() int {
	n := 0
	for _, p := range r.Projects {
		n += p.Imported
	}
	return n
}

// TotalSuperseded returns the total number of newly imported rows marked superseded.
func (r ImportReport) TotalSuperseded() int {
	n := 0
	for _, p := range r.Projects {
		n += p.Superseded
	}
	return n
}

// TotalDuplicate returns the total number of candidates skipped because they were already in the journal.
func (r ImportReport) TotalDuplicate() int {
	n := 0
	for _, p := range r.Projects {
		n += p.Duplicate
	}
	return n
}

// ImportHistoryCopies imports ticked asks from historical todo copies under copiesDir
// into the current tmux server's decision journals under config.StateDir().
// Safe to repeat: deduplicates by identity against existing journal rows and between copies.
func ImportHistoryCopies(copiesDir, socket string) (ImportReport, error) {
	stateDir, err := config.StateDir()
	if err != nil {
		return ImportReport{}, err
	}
	return importHistoryCopiesIn(copiesDir, stateDir, config.ServerKey(socket))
}

type copyDirEntry struct {
	name  string
	path  string
	stamp time.Time
}

type projectCopySnapshot struct {
	copyIdx    int
	openAsks   []Item
	tickedAsks []Item
}

type projectImportBucket struct {
	boss      string
	snapshots []*projectCopySnapshot
	byCopy    map[int]*projectCopySnapshot
}

type importedCandidate struct {
	item         Item
	key          string
	firstCopyIdx int
	superseded   bool
}

func importHistoryCopiesIn(copiesDir, stateDir, serverKey string) (ImportReport, error) {
	st, err := os.Stat(copiesDir)
	if err != nil {
		return ImportReport{}, fmt.Errorf("cannot read %s: %w", copiesDir, err)
	}
	if !st.IsDir() {
		return ImportReport{}, fmt.Errorf("%s is not a directory", copiesDir)
	}

	entries, err := os.ReadDir(copiesDir)
	if err != nil {
		return ImportReport{}, fmt.Errorf("cannot list %s: %w", copiesDir, err)
	}

	var copies []copyDirEntry
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		stamp, ok := parseCopyStamp(name)
		if !ok {
			continue
		}
		copies = append(copies, copyDirEntry{
			name:  name,
			path:  filepath.Join(copiesDir, name),
			stamp: stamp,
		})
	}
	slices.SortFunc(copies, func(a, b copyDirEntry) int {
		return cmp.Or(a.stamp.Compare(b.stamp), strings.Compare(a.name, b.name))
	})

	report := ImportReport{CopiesScanned: len(copies)}
	buckets := make(map[string]*projectImportBucket)
	getSnap := func(project, boss string, copyIdx int) *projectCopySnapshot {
		b := buckets[project]
		if b == nil {
			b = &projectImportBucket{boss: boss, byCopy: make(map[int]*projectCopySnapshot)}
			buckets[project] = b
		}
		snap := b.byCopy[copyIdx]
		if snap == nil {
			snap = &projectCopySnapshot{copyIdx: copyIdx}
			b.byCopy[copyIdx] = snap
			b.snapshots = append(b.snapshots, snap)
		}
		return snap
	}

	for copyIdx, c := range copies {
		dirEntries, err := os.ReadDir(c.path)
		if err != nil {
			report.Skipped = append(report.Skipped, ImportSkippedFile{
				Path:   c.name,
				Reason: safeImportErr(err),
			})
			continue
		}

		processedDone := make(map[string]bool)
		for _, entry := range dirEntries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !matchesServerListPrefix(serverKey, name) {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(c.path, name))
			if err != nil {
				report.Skipped = append(report.Skipped, ImportSkippedFile{
					Path:   filepath.Join(c.name, name),
					Reason: safeImportErr(err),
				})
				continue
			}
			var f file
			if err := json.Unmarshal(raw, &f); err != nil {
				report.Skipped = append(report.Skipped, ImportSkippedFile{
					Path:   filepath.Join(c.name, name),
					Reason: safeImportErr(err),
				})
				continue
			}
			boss, project, ok := bossFromListFile(serverKey, name, f)
			if !ok {
				continue
			}
			processedDone[name] = true
			snap := getSnap(project, boss, copyIdx)
			collectCopyItems(snap, project, f.Items)

			donePath := filepath.Join(c.path, "done", name)
			doneItems, exists, err := readCopyDoneFile(donePath)
			if err != nil {
				report.Skipped = append(report.Skipped, ImportSkippedFile{
					Path:   filepath.Join(c.name, "done", name),
					Reason: safeImportErr(err),
				})
			} else if exists {
				collectCopyItems(snap, project, doneItems)
			}
		}

		doneDir := filepath.Join(c.path, "done")
		doneEntries, err := os.ReadDir(doneDir)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				report.Skipped = append(report.Skipped, ImportSkippedFile{
					Path:   filepath.Join(c.name, "done"),
					Reason: safeImportErr(err),
				})
			}
			continue
		}
		for _, entry := range doneEntries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if processedDone[name] || !matchesServerListPrefix(serverKey, name) {
				continue
			}
			boss, project, ok := bossFromFileName(serverKey, name)
			if !ok {
				continue
			}
			doneItems, exists, err := readCopyDoneFile(filepath.Join(doneDir, name))
			if err != nil {
				report.Skipped = append(report.Skipped, ImportSkippedFile{
					Path:   filepath.Join(c.name, "done", name),
					Reason: safeImportErr(err),
				})
				continue
			}
			if !exists {
				continue
			}
			snap := getSnap(project, boss, copyIdx)
			collectCopyItems(snap, project, doneItems)
		}
	}

	projects := make([]string, 0, len(buckets))
	for project := range buckets {
		projects = append(projects, project)
	}
	slices.Sort(projects)

	var botProjects []config.Project
	if ps, err := BotProjects(); err == nil {
		botProjects = ps
	}

	for _, project := range projects {
		bucket := buckets[project]
		candidates := buildImportCandidates(bucket.snapshots)
		if len(candidates) == 0 {
			continue
		}
		if alias := projectAlias(botProjects, project); alias != "" {
			report.Skipped = append(report.Skipped, ImportSkippedFile{
				Path:   project,
				Reason: fmt.Sprintf("project shares journal directory with %q", alias),
			})
			continue
		}
		projReport, skip, err := importProjectCandidates(stateDir, serverKey, bucket.boss, project, candidates)
		if err != nil {
			return report, err
		}
		if skip != nil {
			report.Skipped = append(report.Skipped, *skip)
			continue
		}
		report.Projects = append(report.Projects, projReport)
	}

	return report, nil
}

func parseCopyStamp(name string) (time.Time, bool) {
	if strings.HasSuffix(name, ".part") {
		return time.Time{}, false
	}
	switch len(name) {
	case len("20060102-1504"):
		t, err := time.Parse("20060102-1504", name)
		return t, err == nil
	case len("20060102-150405"):
		t, err := time.Parse("20060102-150405", name)
		return t, err == nil
	default:
		return time.Time{}, false
	}
}

func matchesServerListPrefix(serverKey, filename string) bool {
	if !strings.HasSuffix(filename, ".json") {
		return false
	}
	if filename == serverKey+"-"+sidebar.Manager+".json" {
		return true
	}
	return strings.HasPrefix(filename, serverKey+"-boss-")
}

func expectedListFileName(serverKey, boss string) string {
	key := serverKey + "-" + sessionKey(boss)
	return strings.Trim(unsafe.ReplaceAllString(key, "_"), "_") + ".json"
}

func bossToProject(boss string) (string, bool) {
	if boss == sidebar.Manager {
		return sidebar.Manager, true
	}
	project, ok := strings.CutPrefix(boss, "boss-")
	if !ok || project == "" || !openbot.ValidProjectName(project) {
		return "", false
	}
	return project, true
}

func bossFromListFile(serverKey, filename string, f file) (boss, project string, ok bool) {
	if f.MovedTo != "" {
		return "", "", false
	}
	if f.Boss != "" {
		project, ok = bossToProject(f.Boss)
		if !ok {
			return "", "", false
		}
		if expectedListFileName(serverKey, f.Boss) != filename {
			return "", "", false
		}
		return f.Boss, project, true
	}
	return bossFromFileName(serverKey, filename)
}

func bossFromFileName(serverKey, filename string) (boss, project string, ok bool) {
	rest, ok := strings.CutPrefix(filename, serverKey+"-")
	if !ok {
		return "", "", false
	}
	rest, ok = strings.CutSuffix(rest, ".json")
	if !ok || rest == "" {
		return "", "", false
	}
	project, ok = bossToProject(rest)
	if !ok {
		return "", "", false
	}
	if hasSessionKeyHash(rest) || sessionKey(rest) != rest {
		return "", "", false
	}
	if expectedListFileName(serverKey, rest) != filename {
		return "", "", false
	}
	return rest, project, true
}

// hasSessionKeyHash reports whether s could have been produced by sessionKey's hash suffix
// (an underscore from replacing an unsafe char plus a trailing -<8 lowercase hex chars>).
func hasSessionKeyHash(s string) bool {
	if !strings.Contains(s, "_") || len(s) < 10 || s[len(s)-9] != '-' {
		return false
	}
	suffix := s[len(s)-8:]
	for i := 0; i < len(suffix); i++ {
		c := suffix[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func readCopyDoneFile(path string) ([]Item, bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	var items []Item
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, true, err
	}
	return items, true, nil
}

func collectCopyItems(snap *projectCopySnapshot, project string, items []Item) {
	for _, it := range items {
		if it.Quiet || len(it.Options) == 0 {
			continue
		}
		if it.Done == 0 {
			snap.openAsks = append(snap.openAsks, it)
			continue
		}
		if it.Decided == nil && it.Answer == "" {
			continue
		}
		if it.OpenBot != nil && it.OpenBot.Project != "" && it.OpenBot.Project != project {
			continue
		}
		snap.tickedAsks = append(snap.tickedAsks, it)
	}
}

func buildImportCandidates(snapshots []*projectCopySnapshot) []importedCandidate {
	var candidates []importedCandidate
	seen := make(map[string]bool)
	for _, snap := range snapshots {
		for _, it := range snap.tickedAsks {
			key := tickedIdentity(it)
			if seen[key] {
				continue
			}
			seen[key] = true
			candidates = append(candidates, importedCandidate{
				item:         it,
				key:          key,
				firstCopyIdx: snap.copyIdx,
			})
		}
	}

	for i := range candidates {
		c := &candidates[i]
		for _, snap := range snapshots {
			if snap.copyIdx < c.firstCopyIdx {
				continue
			}
			sameCopy := snap.copyIdx == c.firstCopyIdx
			superseded := false
			for _, later := range snap.openAsks {
				if sameCopy && later.Added <= c.item.Added {
					continue
				}
				if isSupersededBy(c.item, later) {
					superseded = true
					break
				}
			}
			if !superseded {
				for _, later := range snap.tickedAsks {
					if sameCopy && later.Added <= c.item.Added {
						continue
					}
					if isSupersededBy(c.item, later) {
						superseded = true
						break
					}
				}
			}
			if superseded {
				c.superseded = true
				break
			}
		}
	}

	slices.SortFunc(candidates, func(a, b importedCandidate) int {
		return cmp.Or(
			cmp.Compare(candidateEventUnix(a.item), candidateEventUnix(b.item)),
			cmp.Compare(a.item.Done, b.item.Done),
			cmp.Compare(a.item.ID, b.item.ID),
			cmp.Compare(a.item.Added, b.item.Added),
			strings.Compare(a.item.Text, b.item.Text),
			cmp.Compare(boolOrder(a.item.Decided == nil), boolOrder(b.item.Decided == nil)),
			strings.Compare(a.item.Answer, b.item.Answer),
		)
	})
	return candidates
}

func candidateEventUnix(it Item) int64 {
	if it.Decided != nil {
		return cmp.Or(it.Decided.At, it.Done)
	}
	return it.Done
}

func decidedPick(d *Decided) string {
	if d == nil {
		return ""
	}
	return d.Pick
}

func isSupersededBy(earlier, later Item) bool {
	if later.Quiet || len(later.Options) == 0 || later.Text != earlier.Text {
		return false
	}
	if later.Added > earlier.Added {
		if later.ID == earlier.ID {
			return true
		}
		origCreated := cmp.Or(earlier.Created, earlier.Added)
		laterCreated := cmp.Or(later.Created, later.Added)
		return origCreated != 0 && laterCreated == origCreated
	}
	if later.ID == earlier.ID && later.Added == earlier.Added {
		if later.Done == 0 || later.Done > earlier.Done {
			return true
		}
		if (later.Decided != nil) != (earlier.Decided != nil) {
			return true
		}
		earlierPick := journalPick(earlier, cmp.Or(earlier.Answer, decidedPick(earlier.Decided)))
		laterPick := journalPick(later, cmp.Or(later.Answer, decidedPick(later.Decided)))
		return laterPick != earlierPick
	}
	return false
}

func importProjectCandidates(stateDir, serverKey, boss, project string, candidates []importedCandidate) (ImportProjectReport, *ImportSkippedFile, error) {
	listPath := filepath.Join(stateDir, "todo", expectedListFileName(serverKey, boss))
	s := Store{path: listPath, boss: boss, name: boss}
	report := ImportProjectReport{Project: project}
	var skipped *ImportSkippedFile

	err := s.locked(func() error {
		hasList, err := s.hasListFiles()
		if err != nil {
			return err
		}
		f, err := s.read()
		if err != nil {
			return err
		}
		err = s.withJournal(project, f, true, func(j *openbot.Journal) error {
			if hasList && f.OpenBot != nil {
				if err := s.recoverJournal(j, &f, false); err != nil {
					return err
				}
			} else {
				if err := j.Recover(nil); err != nil {
					return err
				}
			}

			known := make(map[string]bool)
			for _, ev := range j.Events(0, int(j.Tail())) {
				if key, _, ok := eventIdentity(ev, 0); ok {
					known[key] = true
				}
			}

			var newRows []openbot.Event
			for _, c := range candidates {
				if known[c.key] {
					report.Duplicate++
					continue
				}
				row, err := buildImportedEvent(boss, project, c.item, c.superseded)
				if err != nil {
					return err
				}
				newRows = append(newRows, row)
				known[c.key] = true
				report.Imported++
				if c.superseded {
					report.Superseded++
				}
			}
			if len(newRows) == 0 {
				return nil
			}
			if hasList && f.MovedTo == "" {
				if f.OpenBot == nil {
					f.OpenBot = &journalState{}
					j.Acknowledge(&f.OpenBot.Outbox)
				}
				f.OpenBot.stage(project, j.Tail(), newRows)
				if err := s.writeList(f, true); err != nil {
					return err
				}
				return s.recoverJournal(j, &f, false)
			}
			_, err := j.AppendAll(newRows)
			return err
		})
		if errors.Is(err, openbot.ErrSource) || errors.Is(err, openbot.ErrAlias) {
			skipped = &ImportSkippedFile{
				Path:   project,
				Reason: err.Error(),
			}
			return nil
		}
		return err
	})
	return report, skipped, err
}

func buildImportedEvent(boss, project string, it Item, superseded bool) (openbot.Event, error) {
	ref := newAskRef()
	if it.Decided != nil {
		d := it.Decided
		at := time.Unix(cmp.Or(d.At, it.Done), 0).UTC()
		actor, via, kind := "manager", "manager", "settle"
		if d.By == DecidedBoss {
			if boss == sidebar.Manager {
				actor = sidebar.Manager
			} else {
				actor = "boss:" + boss
			}
			via, kind = "cli", "decide"
			if strings.HasPrefix(it.DoneBy, "boss-") {
				actor = "boss:" + it.DoneBy
			}
		} else if boss == sidebar.Manager {
			actor, via, kind = sidebar.Manager, "cli", "decide"
		} else if it.Via == "" {
			via = "baseline"
		}
		snap := snapshot(it, "open")
		if !d.Unmarked && d.By == DecidedManager {
			snap.Obvious = d.Why
		}
		raw, err := json.Marshal(decisionData{
			Pick:       journalPick(it, cmp.Or(it.Answer, d.Pick)),
			Reason:     optionalText(d.Why),
			Knew:       optionalText(d.Knew),
			Basis:      optionalText(d.Basis),
			Unless:     optionalText(d.Unless),
			BasisRef:   d.BasisRef,
			Kind:       kind,
			Snapshot:   snap,
			ItemAdded:  it.Added,
			ItemDone:   it.Done,
			Rule:       d.Rule,
			Baseline:   true,
			Imported:   true,
			Superseded: superseded,
		})
		if err != nil {
			return openbot.Event{}, err
		}
		return openbot.Event{
			At:      at,
			Type:    "settle",
			Project: project,
			Actor:   actor,
			Via:     via,
			AskKey:  ref.Key,
			Rev:     ref.Rev,
			Item:    it.ID,
			Data:    raw,
		}, nil
	}

	via := cmp.Or(it.Via, "baseline")
	actor, behalf := "user", ""
	switch it.Via {
	case ViaManager:
		actor, behalf = "manager", "user"
	case ViaBot:
		actor, behalf = openbot.MessagePeer, "user"
	}
	raw, err := json.Marshal(answerData{
		Pick:       journalPick(it, it.Answer),
		Reason:     nil,
		OnBehalfOf: behalf,
		Snapshot:   snapshot(it, "open"),
		ItemAdded:  it.Added,
		ItemDone:   it.Done,
		Baseline:   true,
		Imported:   true,
		Superseded: superseded,
	})
	if err != nil {
		return openbot.Event{}, err
	}
	return openbot.Event{
		At:      time.Unix(it.Done, 0).UTC(),
		Type:    "answer",
		Project: project,
		Actor:   actor,
		Via:     via,
		AskKey:  ref.Key,
		Rev:     ref.Rev,
		Item:    it.ID,
		Data:    raw,
	}, nil
}

func safeImportErr(err error) string {
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return fmt.Sprintf("invalid JSON at byte %d", se.Offset)
	}
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		return fmt.Sprintf("invalid JSON type at byte %d", te.Offset)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "truncated JSON"
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return fmt.Sprintf("%s: %v", pe.Op, pe.Err)
	}
	return "unreadable or invalid file"
}
