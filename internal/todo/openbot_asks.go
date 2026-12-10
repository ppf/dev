package todo

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ppf/dev/internal/rules"
)

// Types are the decision types of an ask (dev todo ask --type).
var Types = []string{"local_check", "work_order", "draft", "people", "money", "access_secrets", "irreversible", "new_scope", "taste", "permission", "other"}

// ManagerOnlyTypes are the communication and preference decision types that a project boss may never settle
// itself (--decided) or mark --obvious; they go to the manager as open asks and can only be settled via an
// approved active rule (or answered by the user).
var ManagerOnlyTypes = []string{"draft", "people", "taste"}

// IsManagerOnlyType reports whether kind is a communication or preference type reserved for the manager/user.
func IsManagerOnlyType(kind string) bool {
	return slices.Contains(ManagerOnlyTypes, kind)
}

// IsBossRestrictedType reports whether kind may never be settled or marked --obvious by a project boss:
// communication/preference types (ManagerOnlyTypes) plus any custom question kind (manager-first per #725/#730).
func IsBossRestrictedType(kind string) bool {
	if kind == "" {
		return false
	}
	return IsManagerOnlyType(kind) || !slices.Contains(Types, kind)
}

// CheckType refuses a type that isn't one of built-in Types.
func CheckType(kind string) error {
	if !slices.Contains(Types, kind) {
		return fmt.Errorf("--type %q: one of %s", kind, strings.Join(Types, ", "))
	}
	return nil
}

// CheckTypeWithStore accepts built-in Types or an approved, active custom kind from rs
// (defaulting to rules.DefaultStore when rs is nil) that covers project (when non-empty).
func CheckTypeWithStore(rs *rules.Store, project, kind string) error {
	if slices.Contains(Types, kind) {
		return nil
	}
	if rules.IsForbiddenCustomKind(kind) {
		return fmt.Errorf("--type %q: one of %s", kind, strings.Join(Types, ", "))
	}
	if rs == nil {
		var err error
		rs, err = rules.DefaultStore()
		if err != nil {
			return fmt.Errorf("--type %q: one of %s (custom kinds unavailable: %v)", kind, strings.Join(Types, ", "), err)
		}
	}
	k, found, err := rs.FindKind(kind)
	if err != nil {
		return fmt.Errorf("--type %q: cannot verify custom kinds: %w", kind, err)
	}
	if !found {
		return fmt.Errorf("--type %q: one of %s (or an approved custom kind)", kind, strings.Join(Types, ", "))
	}
	if !k.Usable() {
		return fmt.Errorf("--type %q: custom kind is %s, not active (approve with: dev rules approve-kind %s)", kind, k.State, kind)
	}
	if project != "" && !k.AppliesTo(project) {
		return fmt.Errorf("--type %q: custom kind applies to %s, not project %q", kind, strings.Join(k.Projects, ", "), project)
	}
	return nil
}

// ErrBotAsk refuses the manager a change to an ask of a project whose asks go to OpenBot.
var ErrBotAsk = errors.New("this project's asks go to OpenBot, not through the manager: leave it to the user, who answers there, on a board or in a shell")

// BotOn reports whether the asks of boss's project go to OpenBot on this server.
func BotOn(boss, socket string) bool {
	project, ok := strings.CutPrefix(boss, "boss-")
	if !ok {
		return false
	}
	s, err := BotStore(project, socket)
	if err != nil {
		return false
	}
	return s.BotOn()
}

// BotOn reports whether this list's asks go to OpenBot.
func (s Store) BotOn() bool {
	project, ok := strings.CutPrefix(s.boss, "boss-")
	if !ok {
		return false
	}
	p, _, err := projectSwitch(project)
	if err == nil {
		return p.BotEnabled()
	}
	f, err := s.read()
	return err == nil && f.botEnrolled()
}

// botOn uses the list's last enrolment if the switch cannot be read. Its caller holds the list lock.
func (s Store) botOn(f *file) bool {
	project, ok := strings.CutPrefix(s.boss, "boss-")
	if !ok {
		return false
	}
	p, _, err := projectSwitch(project)
	return f.botOn(p, err)
}

// keepManagerOut refuses the manager's answer or settlement on f while its project's asks go to OpenBot.
func (s Store) keepManagerOut(f *file) error {
	if s.botOn(f) {
		return ErrBotAsk
	}
	return nil
}

// caller is who changes the list, "" when the store wasn't told.
func (s Store) caller() (string, error) {
	if s.journalCaller == nil {
		return s.journalActor, nil
	}
	actor, err := (*s.journalCaller)()
	if err != nil {
		return "", fmt.Errorf("cannot verify who changed the list for OpenBot: %w", err)
	}
	return actor, nil
}

// checkType refuses it a type from anyone but the list's own boss, refuses --decided and --obvious on
// ManagerOnlyTypes (communication and preferences), requires --type on a boss's --decided in every project,
// and requires --type on any new ask while its project's asks go to OpenBot.
func (s Store) checkType(f *file, it Item, added, decided bool) error {
	own := "boss:" + s.boss
	if s.boss == ViaManager {
		own = ViaManager
	}
	if it.Type != "" {
		project := ""
		if p, ok := strings.CutPrefix(s.boss, "boss-"); ok {
			project = p
		}
		if err := CheckTypeWithStore(s.rulesStore, project, it.Type); err != nil {
			return err
		}
		actor, err := s.caller()
		if err != nil {
			return Refused{fmt.Errorf("only the list's own boss gives its asks a --type: %w", err)}
		}
		if actor != "" && actor != own {
			return Refused{errors.New("only the list's own boss gives its asks a --type")}
		}
		if decided && !slices.Contains(Types, it.Type) {
			return Refused{fmt.Errorf("--decided cannot be used for custom kind --type %s: custom-kind decisions must be settled on a project boss's ask with an approved rule (--rule <n>)", it.Type)}
		}
		if decided && s.boss != ViaManager && IsBossRestrictedType(it.Type) {
			return Refused{fmt.Errorf("--decided cannot be used for --type %s: communication, preference, and custom-kind decisions go to the manager as an open dev todo ask", it.Type)}
		}
		if it.Obvious != "" && it.Obvious != NotObvious && IsBossRestrictedType(it.Type) {
			return Refused{fmt.Errorf("--obvious cannot be used with --type %s: submit as a plain ask so the manager checks an approved rule or escalates to the user", it.Type)}
		}
		return nil
	}
	if !added || it.Quiet || len(it.Options) == 0 {
		return nil
	}
	needsType := decided || (it.Obvious != "" && it.Obvious != NotObvious)
	if needsType && s.boss != ViaManager {
		actor, err := s.caller()
		if err == nil && actor == own {
			flag := "--decided"
			if !decided {
				flag = "--obvious"
			}
			return fmt.Errorf("%s needs --type (technical: local_check, work_order, other; draft, people and taste go to the manager as a plain open ask)", flag)
		}
		if err != nil && s.botOn(f) {
			return err
		}
		if !s.botOn(f) {
			return nil
		}
	}
	if !s.botOn(f) {
		return nil
	}
	actor, err := s.caller()
	if err == nil && actor == own {
		err = fmt.Errorf("this project's asks go to OpenBot: give it --type, one of %s", strings.Join(Types, ", "))
	}
	return err
}

// asksChanged reports an open ask of old that f closes, edits or no longer has, other than by dev's own tick.
func asksChanged(old, f file, boss string) bool {
	items := slices.Concat(f.Items, f.dropped)
	return slices.ContainsFunc(old.Items, func(was Item) bool {
		if !openAsk(was, boss) {
			return false
		}
		i := slices.IndexFunc(items, func(it Item) bool { return it.ID == was.ID })
		switch {
		case i < 0:
			return true
		case items[i].Done != 0:
			by := items[i].DoneBy
			return by != DoneByDev && by != DoneByUntil && by != DoneByPR
		}
		return !openAsk(items[i], boss) || askEdited(was, items[i], old.Items, f.Items)
	})
}
