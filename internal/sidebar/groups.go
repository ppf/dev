package sidebar

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ppf/dev/internal/config"
)

// groupsCache keeps projects.toml's groups until the file changes: the sidebar reads them every tick.
var groupsCache struct {
	sync.Mutex
	path   string
	mod    time.Time
	size   int64
	groups map[string]string
}

// ProjectGroups is each grouped project's group in projects.toml (its group field), none without the file.
func ProjectGroups() (map[string]string, error) {
	path, err := config.DefaultPath()
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c := &groupsCache
	c.Lock()
	defer c.Unlock()
	if c.path == path && c.mod.Equal(fi.ModTime()) && c.size == fi.Size() {
		return c.groups, nil
	}
	groups, err := config.Groups(path)
	if err != nil {
		return nil, err
	}
	c.path, c.mod, c.size, c.groups = path, fi.ModTime(), fi.Size(), groups
	return groups, nil
}

// SetParents sets each session's Parent: its project's group.
func SetParents(sessions []Session, groups map[string]string) {
	for i := range sessions {
		sessions[i].Parent = groups[sessions[i].Group]
	}
}

// SubLabel is project as its group shows it: its name less the group's "<group>-", else whole.
func SubLabel(project, group string) string {
	if rest, ok := strings.CutPrefix(project, group+"-"); ok && group != "" && rest != "" {
		return rest
	}
	return project
}
