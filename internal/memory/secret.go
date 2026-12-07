// Package memory implements unified cross-model project memory, Claude migration, and rules diagnostics.
package memory

import (
	"fmt"
	"regexp"
	"strings"
)

type secretRule struct {
	re         *regexp.Regexp
	label      string
	valueGroup int            // >0: check allowlist against capture group only; 0: whole match
	allow      *regexp.Regexp // values that are no secret
}

// shortKey names are also ordinary words: quoted, after "_" or before "=" they are settings;
// before a plain colon ("Tests pass: ...") only a value like a password counts.
const (
	shortKey   = `(?:has[łl]o|pwd|pass)`
	shortStart = `(?i)(?:^|[^\pL\pM\pN])`
	entryStart = "(?im:^[ \\t]*(?:[-*+][ \\t]+)?|[,;|(/][ \\t]*)[*`]*" // not "First pass:"
	shortValue = "([^\\s\"',;}{:()\\[\\]=*`][^\\s\"',;}{`]{5,})"
)

var secretRules = []secretRule{
	{regexp.MustCompile(`(?i)["']?(?:password|passwd|api[_-]?key|token|secret|bearer|credential)["']?[ \t]*(?:[:=]|=>)[ \t]*["'` + "`" + `]?([^\s"',;}{:()\[\]=` + "`" + `][^\s"',;}{` + "`" + `]{5,})["'` + "`" + `]?`), "key=value credential", 1, valueAllowRe},
	{regexp.MustCompile(`(?:(?i)(?:["']` + shortKey + `["']|_` + shortKey + "[*`]*)[ \\t]*:|" + shortStart + shortKey + "[\"'*`]*[ \\t]*=>?)[ \\t*]*[\"'`]?" + shortValue), "key=value credential", 1, settingAllowRe},
	{regexp.MustCompile("(?:" + shortStart + "(?:has[łl]o|pwd)|" + entryStart + "pass)[*`]*[ \\t]*:[*`]*[ \\t]*[\"'*`]*" + shortValue), "key=value credential", 1, proseAllowRe},
	{regexp.MustCompile(`(?i)authorization[ \t]*[:=][ \t]*["']?bearer[ \t]+([^\s"',;}{` + "`" + `]{6,})["']?`), "Bearer authorization header", 1, valueAllowRe},
	{regexp.MustCompile(`BEGIN [A-Z ]*PRIVATE KEY`), "private key block", 0, literalAllowRe},
	{regexp.MustCompile(`(?:^|[^A-Za-z0-9_])((?:AKIA|ASIA)[A-Z0-9]{16})`), "AWS access key ID", 1, literalAllowRe},
	{regexp.MustCompile(`[a-z]+://[^/\s]+:([^/@\s]+)@`), "credentials embedded in URL", 1, valueAllowRe},
	{regexp.MustCompile(`(?:^|[^A-Za-z0-9_])(gh[pousr]_[A-Za-z0-9]{20,})`), "GitHub token", 1, literalAllowRe},
	{regexp.MustCompile(`(?:^|[^A-Za-z0-9_])(github_pat_[A-Za-z0-9_]{20,})`), "GitHub fine-grained token", 1, literalAllowRe},
	{regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(xox[baprs]-[A-Za-z0-9-]{10,})`), "Slack token", 1, literalAllowRe},
	{regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(sk-[A-Za-z0-9_-]{20,})`), "API secret key (sk-)", 1, literalAllowRe},
	{regexp.MustCompile(`(?:^|[^A-Za-z0-9_])(AIza[0-9A-Za-z_-]{35})`), "Google API key", 1, literalAllowRe},
	{regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`), "JWT token", 0, literalAllowRe},
}

var (
	valueAllowRe   = regexp.MustCompile(`(?i)^(?:\$\{?[A-Za-z_][A-Za-z0-9_]*\}?|<[^>]{1,40}>|\.{3,}|x{3,}|redacted|placeholder|example|\*{3,}|no-check|true|false|null|nil|none|empty|n/a|enabled|disabled|required|optional)$`)
	literalAllowRe = regexp.MustCompile(`(?:(?i)(?:^|[-_])(?:x{3,}|redacted|placeholder|example)(?:$|[-_])|EXAMPLE$|[xX]{5,}|\*{3,})`)
)

// location matches where a credential is kept, or a path: $HOME/x, /a/b, $(cmd), op://vault/item, 1Password.
const location = `(?:\$\{?\w+\}?|~|\.{1,2})/\S*|/[^/\s]+/\S*|\$\(\S*|[a-z]+://\S+|1Password(?:[^\pL\pN]\S*)?`

var (
	settingAllowRe = regexp.MustCompile(strings.TrimSuffix(valueAllowRe.String(), "$") + `[.!?)*]*$|^(?:` + location + `|\d+/\d+|[\w.]+\(\S*\))[.!?)*]*$`)
	// proseAllowRe adds values without a digit, separated numbers and dates, versions, file, test and ticket names.
	proseAllowRe = regexp.MustCompile(settingAllowRe.String() + `|^(?:\D+|#?\d+(?:[-/.:+]\d+)+%?|\d{4}-\d\d-\d\d[T_.-]\S*|v?\d+(?:\.\d+)+(?:-\S+)?|` +
		`[\w./-]+\.(?:md|go|js|ts|vue|php|py|sh|json|toml|ya?ml|txt|log|html)(?::\d+)?|(?-i:Test[A-Z]\w*|[A-Z]+-\d+|PR#?\d+))[.!?)*]*$`)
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
			if rule.allow.MatchString(target) {
				continue
			}
			return fmt.Errorf("blocked: memory entry would contain a %s; record the credential's location (env var, 1Password item, or file path) instead of its value", rule.label)
		}
	}
	return nil
}
