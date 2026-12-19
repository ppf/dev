package todo

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ppf/dev/internal/config"
)

// NoAction is a replace's Action that removes it (dev todo ask --replaces <n> --action -).
const NoAction = "-"

// neverAutoTypes are the decision types Auto Mode never settles, whatever the project allows.
var neverAutoTypes = []string{"money", "access_secrets", "irreversible", "new_scope", "people", "taste", "permission"}

// CheckAutoAction refuses an ask of type kind that Auto Mode may not settle as action, in any project. A draft passes
// only to be prepared.
func CheckAutoAction(kind, action string) error {
	switch {
	case action == "":
		return errors.New("no --action named: the user answers it")
	case !slices.Contains(config.KnownAutoModeActions, action):
		return fmt.Errorf("--action %q: one of %s", action, strings.Join(config.KnownAutoModeActions, ", "))
	case kind == "":
		return errors.New("--action needs --type")
	case slices.Contains(neverAutoTypes, kind) || !slices.Contains(Types, kind):
		return fmt.Errorf("--type %s is always the user's: no --action", kind)
	case kind == "draft" && action != config.AutoModeActionDraftPrepare:
		return fmt.Errorf("--type draft takes only --action %s: the user confirms and sends drafts", config.AutoModeActionDraftPrepare)
	}
	return nil
}

// checkAction refuses naming it's Action to anyone but the list's own boss, and on an item Auto Mode never settles.
func (s Store) checkAction(it Item) error {
	if it.Action == "" {
		return nil
	}
	if len(it.Options) == 0 || it.HandOn != nil || it.ClearOffer {
		return errors.New("--action is for a plain ask, not a hand-on or a to do item")
	}
	if err := CheckAutoAction(it.Type, it.Action); err != nil {
		return err
	}
	actor, err := s.caller()
	if err != nil {
		return Refused{fmt.Errorf("only the list's own boss names an ask's --action: %w", err)}
	}
	own := "boss:" + s.boss
	if s.boss == ViaManager {
		own = ViaManager
	}
	if actor != "" && actor != own {
		return Refused{errors.New("only the list's own boss names an ask's --action")}
	}
	return nil
}
