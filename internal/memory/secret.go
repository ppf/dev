// Package memory implements unified cross-model project memory, Claude migration, and rules diagnostics.
package memory

import (
	"fmt"
	"regexp"
)

type secretRule struct {
	re          *regexp.Regexp
	label       string
	valueGroup  int  // >0: check allowlist against capture group only; 0: whole match
	strictAllow bool // true: allow only literalAllowRe (for literal token prefixes)
}

var secretRules = []secretRule{
	{regexp.MustCompile(`(?i)["']?(?:password|passwd|api[_-]?key|token|secret|bearer|credential)["']?[ \t]*(?:[:=]|=>)[ \t]*["'` + "`" + `]?([^\s"',;}{:()\[\]=` + "`" + `][^\s"',;}{` + "`" + `]{5,})["'` + "`" + `]?`), "key=value credential", 1, false},
	{regexp.MustCompile(`(?i)authorization[ \t]*[:=][ \t]*["']?bearer[ \t]+([^\s"',;}{` + "`" + `]{6,})["']?`), "Bearer authorization header", 1, false},
	{regexp.MustCompile(`BEGIN [A-Z ]*PRIVATE KEY`), "private key block", 0, true},
	{regexp.MustCompile(`(?:^|[^A-Za-z0-9_])((?:AKIA|ASIA)[A-Z0-9]{16})`), "AWS access key ID", 1, true},
	{regexp.MustCompile(`[a-z]+://[^/\s]+:([^/@\s]+)@`), "credentials embedded in URL", 1, false},
	{regexp.MustCompile(`(?:^|[^A-Za-z0-9_])(gh[pousr]_[A-Za-z0-9]{20,})`), "GitHub token", 1, true},
	{regexp.MustCompile(`(?:^|[^A-Za-z0-9_])(github_pat_[A-Za-z0-9_]{20,})`), "GitHub fine-grained token", 1, true},
	{regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(xox[baprs]-[A-Za-z0-9-]{10,})`), "Slack token", 1, true},
	{regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(sk-[A-Za-z0-9_-]{20,})`), "API secret key (sk-)", 1, true},
	{regexp.MustCompile(`(?:^|[^A-Za-z0-9_])(AIza[0-9A-Za-z_-]{35})`), "Google API key", 1, true},
	{regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`), "JWT token", 0, true},
}

var (
	valueAllowRe   = regexp.MustCompile(`(?i)^(?:\$\{?[A-Za-z_][A-Za-z0-9_]*\}?|<[^>]{1,40}>|\.{3,}|x{3,}|redacted|placeholder|example|\*{3,}|no-check|true|false|null|nil|none|empty|n/a|enabled|disabled|required|optional)$`)
	literalAllowRe = regexp.MustCompile(`(?:(?i)(?:^|[-_])(?:x{3,}|redacted|placeholder|example)(?:$|[-_])|EXAMPLE$|[xX]{5,}|\*{3,})`)
)

// CheckSecrets rejects content containing literal credentials while permitting placeholder tokens.
func CheckSecrets(content string) error {
	if content == "" {
		return nil
	}
	for _, rule := range secretRules {
		for _, sub := range rule.re.FindAllStringSubmatch(content, -1) {
			target := sub[0]
			if rule.valueGroup > 0 && len(sub) > rule.valueGroup {
				target = sub[rule.valueGroup]
			}
			allowRe := valueAllowRe
			if rule.strictAllow {
				allowRe = literalAllowRe
			}
			if allowRe.MatchString(target) {
				continue
			}
			return fmt.Errorf("blocked: memory entry would contain a %s; record the credential's location (env var, 1Password item, or file path) instead of its value", rule.label)
		}
	}
	return nil
}
