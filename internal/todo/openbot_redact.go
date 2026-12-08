package todo

import (
	"net/url"
	"regexp"
	"strings"
)

var (
	// urlInText matches http/https URLs (case-insensitively) inside prose; trailing punctuation is trimmed separately.
	urlInText = regexp.MustCompile(`(?i)https?://[^\s<>"]+`)

	// bareTokenPatterns match clear literal tokens in URLs or prose.
	bareTokenPatterns = []*regexp.Regexp{
		regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`),
		regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
		regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
		regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`),
		regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}\b`),
		regexp.MustCompile(`\b(?:pk|rk)_live_[A-Za-z0-9]{16,}\b`),
		regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
		regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`),
		regexp.MustCompile(`\bATATT[A-Za-z0-9_-]{20,}\b`),
		regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}\b`),
		regexp.MustCompile(`\bnpm_[A-Za-z0-9]{20,}\b`),
		regexp.MustCompile(`\bpypi-[A-Za-z0-9_-]{20,}\b`),
	}
	bearerPattern = regexp.MustCompile(`(?i)\b(bearer\s+)([A-Za-z0-9._~+/=-]{12,})`)

	uuidPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

func sanitizeLink(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return redactBareTokens(raw)
	}
	changed := false
	if u.User != nil {
		u.User = nil
		changed = true
	}
	if u.RawQuery != "" {
		if cleaned, qChanged := sanitizeQueryPairs(u.RawQuery); qChanged {
			u.RawQuery = cleaned
			changed = true
		}
	}
	if u.Fragment != "" || u.RawFragment != "" {
		rawFrag := u.RawFragment
		if rawFrag == "" {
			rawFrag = u.Fragment
		}
		if frag, fChanged := sanitizeFragment(rawFrag); fChanged {
			u.Fragment = frag
			u.RawFragment = ""
			changed = true
		}
	}
	if u.Path != "" {
		if p := redactBareTokens(u.Path); p != u.Path {
			u.Path = p
			u.RawPath = ""
			changed = true
		}
	}
	if !changed {
		return raw
	}
	return u.String()
}

func sanitizeText(text string) string {
	if text == "" {
		return ""
	}
	out := urlInText.ReplaceAllStringFunc(text, func(match string) string {
		trimmed, suffix := splitURLTrailing(match)
		return sanitizeLink(trimmed) + suffix
	})
	return redactBareTokens(out)
}

func splitURLTrailing(s string) (urlPart, suffix string) {
	end := len(s)
	for end > 0 {
		ch := s[end-1]
		switch ch {
		case '.', ',', ';', ':', '!', '?', '\'', '`':
			end--
		case ')':
			if strings.Count(s[:end], "(") < strings.Count(s[:end], ")") {
				end--
			} else {
				return s[:end], s[end:]
			}
		case ']':
			if strings.Count(s[:end], "[") < strings.Count(s[:end], "]") {
				end--
			} else {
				return s[:end], s[end:]
			}
		default:
			return s[:end], s[end:]
		}
	}
	return s[:end], s[end:]
}

func sanitizeFragment(frag string) (string, bool) {
	decoded, err := url.PathUnescape(frag)
	if err != nil {
		decoded = frag
	}
	qDecoded, err := url.QueryUnescape(frag)
	if err != nil {
		qDecoded = decoded
	}
	// Check standalone fragments (no '&'/';', and any '=' is trailing Base64 padding) before query-pair splitting.
	_, afterEqRaw, hasEqRaw := strings.Cut(frag, "=")
	_, afterEqDec, hasEqDec := strings.Cut(decoded, "=")
	standalone := !strings.ContainsAny(frag, "&;") && !strings.ContainsAny(decoded, "&;") &&
		(!hasEqRaw || strings.Trim(afterEqRaw, "=") == "") &&
		(!hasEqDec || strings.Trim(afterEqDec, "=") == "")
	if standalone && (looksLikeURLToken(frag) || looksLikeURLToken(decoded) || looksLikeURLToken(qDecoded)) {
		return "", true
	}
	if strings.ContainsAny(frag, "=;") {
		if cleaned, changed := sanitizeQueryPairs(frag); changed {
			return cleaned, true
		}
	}
	if decoded != frag && strings.ContainsAny(decoded, "=;") {
		if cleaned, changed := sanitizeQueryPairs(decoded); changed {
			return cleaned, true
		}
	}
	if looksLikeURLToken(frag) || looksLikeURLToken(decoded) || looksLikeURLToken(qDecoded) ||
		redactBareTokens(frag) != frag || redactBareTokens(decoded) != decoded {
		return "", true
	}
	return frag, false
}

// sanitizeQueryPairs strips credential-bearing query or fragment parameters without dropping
// or failing open on raw semicolons or invalid percent-escapes.
func sanitizeQueryPairs(raw string) (string, bool) {
	parts := strings.Split(raw, "&")
	kept := make([]string, 0, len(parts))
	changed := false
	for _, part := range parts {
		if part == "" {
			kept = append(kept, part)
			continue
		}
		if isSecretPair(part) {
			changed = true
			continue
		}
		if strings.Contains(part, ";") {
			subParts := strings.Split(part, ";")
			subKept := make([]string, 0, len(subParts))
			subChanged := false
			for _, sub := range subParts {
				if isSecretPair(sub) {
					subChanged = true
					continue
				}
				if redacted := redactBareTokens(sub); redacted != sub {
					subChanged = true
					sub = redacted
				}
				subKept = append(subKept, sub)
			}
			if subChanged {
				changed = true
				if len(subKept) > 0 {
					kept = append(kept, strings.Join(subKept, ";"))
				}
				continue
			}
		}
		if redacted := redactBareTokens(part); redacted != part {
			changed = true
			part = redacted
		}
		kept = append(kept, part)
	}
	if !changed {
		return raw, false
	}
	return strings.Join(kept, "&"), true
}

func isSecretPair(pair string) bool {
	if pair == "" {
		return false
	}
	rawKey, rawVal, hasEq := strings.Cut(pair, "=")
	key, err := url.QueryUnescape(rawKey)
	if err != nil {
		key = rawKey
	}
	val, err := url.QueryUnescape(rawVal)
	if err != nil {
		val = rawVal
	}
	if isSecretParamName(rawKey) || isSecretParamName(key) {
		return true
	}
	if hasEq && (looksLikeURLToken(rawVal) || looksLikeURLToken(val)) {
		return true
	}
	// Bare param or Base64 token with trailing '=' padding (no real value after '=').
	if !hasEq || strings.Trim(rawVal, "=") == "" {
		decodedPair, err := url.QueryUnescape(pair)
		if err != nil {
			decodedPair = pair
		}
		if dk, dv, dHasEq := strings.Cut(decodedPair, "="); dHasEq && strings.Trim(dv, "=") != "" {
			if isSecretParamName(dk) || looksLikeURLToken(dv) {
				return true
			}
		}
		if looksLikeURLToken(pair) || looksLikeURLToken(decodedPair) {
			return true
		}
	}
	return false
}

func isSecretParamName(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	switch low {
	case "token", "auth", "authorization", "password", "passwd", "pwd", "pass", "passphrase",
		"key", "sig", "signature", "secret", "bearer", "jwt", "sas", "apikey",
		"credential", "credentials", "session", "sessionid", "cookie", "private", "hmac":
		return true
	}
	parts := strings.FieldsFunc(low, func(r rune) bool {
		return r == '_' || r == '-' || r == '.'
	})
	hasKey := false
	hasKeyQualifier := false
	for _, p := range parts {
		switch p {
		case "token", "secret", "password", "passwd", "pwd", "auth", "authorization",
			"apikey", "sig", "signature", "credential", "credentials", "bearer", "jwt", "private", "hmac", "cookie":
			return true
		case "key":
			hasKey = true
		case "api", "access", "session", "signing", "app", "client", "master", "encryption", "x", "amz", "goog":
			hasKeyQualifier = true
		}
	}
	return hasKey && hasKeyQualifier
}

func looksLikeURLToken(v string) bool {
	v = strings.TrimSpace(v)
	if len(v) < 12 {
		return false
	}
	for _, re := range bareTokenPatterns {
		if re.MatchString(v) {
			return true
		}
	}
	if bearerPattern.MatchString(v) {
		return true
	}
	if len(v) < 24 || uuidPattern.MatchString(v) {
		return false
	}
	// Reject values with spaces, paths, or ordinary sentence punctuation.
	var upper, lower, digit, other int
	for _, r := range v {
		switch {
		case r >= 'A' && r <= 'Z':
			upper++
		case r >= 'a' && r <= 'z':
			lower++
		case r >= '0' && r <= '9':
			digit++
		case r == '-' || r == '_' || r == '.' || r == '+' || r == '/' || r == '=':
			other++
		default:
			return false
		}
	}
	// High-entropy opaque token: mixed uppercase, lowercase, and digits (e.g. base64/base64url/random token).
	return upper >= 2 && lower >= 2 && digit >= 2
}

func redactBareTokens(s string) string {
	out := bearerPattern.ReplaceAllString(s, "${1}[redacted]")
	for _, re := range bareTokenPatterns {
		out = re.ReplaceAllString(out, "[redacted]")
	}
	return out
}
