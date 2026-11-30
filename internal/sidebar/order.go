package sidebar

import (
	"cmp"
	"slices"
	"strings"

	"github.com/ppf/dev/internal/tmux"
)

// SessionName is the session dev opens for project's worktree wt; wt "" is the main checkout.
func SessionName(project, wt string) string {
	if wt == "" {
		return project
	}
	return project + "-" + strings.ReplaceAll(wt, "/", "-")
}

// Group is a session's sidebar group: its @project, else its name cut at the last "-<digit>"
// (bash ${name%-[0-9]*}: app-2 → app, proj-12-fix → proj).
func Group(name, project string) string {
	if project != "" {
		return project
	}
	for i := len(name) - 2; i >= 0; i-- {
		if name[i] == '-' && name[i+1] >= '0' && name[i+1] <= '9' {
			return name[:i]
		}
	}
	return name
}

// Order returns sessions sorted by (Group, Name) in byte order, a group of projects (Parent) sorted as one under its
// name, each worker a coordinator started
// (StartedBy) moved right after it, into its group, one Depth deeper: the sidebar's rows,
// @sidebar_session_order, dev goto's numbers and the kill replacement all use it. A manager (a root boss
// that started bosses) keeps its bosses in their own groups at its Depth, all sharing its Root.
func Order(sessions []Session) []Session {
	sorted := slices.Clone(sessions)
	slices.SortStableFunc(sorted, func(a, b Session) int {
		return cmp.Or(strings.Compare(cmp.Or(a.Parent, a.Group), cmp.Or(b.Parent, b.Group)), cmp.Compare(boolRank(b.Parent != ""), boolRank(a.Parent != "")),
			strings.Compare(a.Group, b.Group), strings.Compare(a.Name, b.Name))
	})
	starters := map[string]string{} // @dev_started_by value → the starter's id
	for _, s := range sorted {
		if s.ID != "" {
			starters[Starter(s.ID, s.Name, false)] = s.ID
			if s.Boss {
				starters[Starter(s.ID, s.Name, true)] = s.ID
			}
		}
	}
	children := map[string][]Session{}
	var roots []Session
	for _, s := range sorted {
		if by, ok := starters[s.StartedBy]; ok && s.StartedBy != "" && by != s.ID {
			children[by] = append(children[by], s)
		} else {
			roots = append(roots, s)
		}
	}
	out := make([]Session, 0, len(sorted))
	placed := map[string]bool{}
	var place func(s Session, depth int, group, parent, root string)
	place = func(s Session, depth int, group, parent, root string) {
		if s.ID != "" {
			if placed[s.ID] {
				return
			}
			placed[s.ID] = true
		}
		s.Depth, s.Project, s.Group, s.Parent, s.Root = depth, s.Group, group, parent, root
		kids := children[s.ID]
		managing := depth == 0 && root == "" && s.Boss && slices.ContainsFunc(kids, func(c Session) bool { return c.Boss })
		if managing {
			root = s.Name
			s.Root = root
		}
		out = append(out, s)
		if !managing {
			for _, c := range kids {
				place(c, depth+1, group, parent, root)
			}
			return
		}
		// A manager's own workers come before its bosses, so no boss's roll-up counts them; each boss
		// keeps its own group, at the manager's depth
		for _, c := range kids {
			if !c.Boss {
				place(c, depth+1, group, parent, root)
			}
		}
		for _, c := range kids {
			if c.Boss {
				place(c, depth, c.Group, c.Parent, root)
			}
		}
	}
	for _, s := range roots {
		place(s, 0, s.Group, s.Parent, "")
	}
	// Only a cycle of starters leaves sessions unplaced: list them flat rather than drop them
	for _, s := range sorted {
		if s.ID != "" && !placed[s.ID] {
			place(s, 0, s.Group, s.Parent, "")
		}
	}
	return out
}

// LoadOrder lists the server's session names in Order, from one list-sessions query and projects.toml's groups; ungrouped
// when it can't read them, as the sidebar does, which shows why (so a broken projects.toml never blocks a kill or goto).
func LoadOrder(c *tmux.Client) ([]string, error) {
	rows, err := tmux.Query[struct {
		Name      string `tmux:"session_name"`
		Project   string `tmux:"@project"`
		ID        string `tmux:"session_id"`
		StartedBy string `tmux:"@dev_started_by"`
		Herd      string `tmux:"@dev_herd"`
	}](c, "list-sessions")
	if err != nil {
		return nil, err
	}
	groups, _ := ProjectGroups()
	sessions := make([]Session, len(rows))
	for i, r := range rows {
		sessions[i] = Session{Name: r.Name, Group: Group(r.Name, r.Project), ID: r.ID, Boss: r.Herd != "", StartedBy: r.StartedBy}
	}
	SetParents(sessions, groups)
	names := make([]string, 0, len(rows))
	for _, s := range Order(sessions) {
		names = append(names, s.Name)
	}
	return names, nil
}
