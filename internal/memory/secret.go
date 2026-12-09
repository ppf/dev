// Package memory implements unified cross-model project memory, Claude migration, and rules diagnostics.
package memory

import (
	"fmt"

	"github.com/ppf/dev/internal/secrets"
)

// CheckSecrets rejects content containing literal credentials while permitting placeholder tokens.
func CheckSecrets(content string) error {
	if label, found := secrets.Check(content); found {
		return fmt.Errorf("blocked: memory entry would contain a %s; record the credential's location (env var, 1Password item, or file path) instead of its value", label)
	}
	return nil
}
