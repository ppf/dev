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
	// Split fragment before url.Parse so invalid percent-escapes in the fragment
	// (e.g. #token=secret&bad%ZZ) never make url.Parse fail open.
	base, rawFrag, hasFrag := strings.Cut(raw, "#")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return sanitizeMalformedURL(raw)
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
	frag := rawFrag
	if hasFrag && rawFrag != "" {
		if cleaned, fChanged := sanitizeFragment(rawFrag); fChanged {
			frag = cleaned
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
	out := u.String()
	if hasFrag && frag != "" {
		out += "#" + frag
	}
	return out
}

// sanitizeMalformedURL handles http(s) URLs that url.Parse rejects (e.g. invalid % escapes in the path),
// stripping userinfo, secret query/fragment parameters, and bare tokens rather than failing open.
func sanitizeMalformedURL(raw string) string {
	base, rawFrag, hasFrag := strings.Cut(raw, "#")
	beforeQ, rawQ, hasQ := strings.Cut(base, "?")
	changed := false
	// Strip userinfo in authority if present (scheme://user:pass@host/...).
	if idx := strings.Index(beforeQ, "://"); idx >= 0 {
		rest := beforeQ[idx+3:]
		slash := strings.IndexByte(rest, '/')
		authority := rest
		pathPart := ""
		if slash >= 0 {
			authority = rest[:slash]
			pathPart = rest[slash:]
		}
		if at := strings.LastIndexByte(authority, '@'); at >= 0 {
			beforeQ = beforeQ[:idx+3] + authority[at+1:] + pathPart
			changed = true
		}
	}
	if p := redactBareTokens(beforeQ); p != beforeQ {
		beforeQ = p
		changed = true
	}
	q := rawQ
	if hasQ && rawQ != "" {
		if cleaned, qChanged := sanitizeQueryPairs(rawQ); qChanged {
			q = cleaned
			changed = true
		}
	}
	frag := rawFrag
	if hasFrag && rawFrag != "" {
		if cleaned, fChanged := sanitizeFragment(rawFrag); fChanged {
			frag = cleaned
			changed = true
		}
	}
	if !changed {
		return redactBareTokens(raw)
	}
	out := beforeQ
	if hasQ && q != "" {
		out += "?" + q
	}
	if hasFrag && frag != "" {
		out += "#" + frag
	}
	return out
}

// HasSecretInText reports whether text contains any URL credential or bare secret token
// that the OpenBot redactor would strip or mask.
func HasSecretInText(text string) bool {
	return text != "" && sanitizeText(text) != text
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
	isStandalone := func(s string) bool {
		dec := unescapePermissive(s)
		_, afterEqRaw, hasEqRaw := strings.Cut(s, "=")
		_, afterEqDec, hasEqDec := strings.Cut(dec, "=")
		return !strings.ContainsAny(s, "&;") && !strings.ContainsAny(dec, "&;") &&
			(!hasEqRaw || strings.Trim(afterEqRaw, "=") == "") &&
			(!hasEqDec || strings.Trim(afterEqDec, "=") == "")
	}
	isStandaloneSecret := func(s string) bool {
		if !isStandalone(s) {
			return false
		}
		dec := unescapePermissive(s)
		qDec := strings.ReplaceAll(dec, "+", " ")
		return looksLikeURLToken(s) || looksLikeURLToken(dec) || looksLikeURLToken(qDec)
	}
	// Check standalone fragments (no '&'/';', and any '=' is trailing Base64 padding) before query-pair splitting.
	if isStandaloneSecret(frag) {
		return "", true
	}
	cur := frag
	changed := false
	if strings.ContainsAny(cur, "=;&") {
		if cleaned, c := sanitizeQueryPairs(cur); c {
			cur, changed = cleaned, true
		}
	}
	for range 2 {
		dec := unescapePermissive(cur)
		if dec == cur {
			break
		}
		if strings.ContainsAny(dec, "=;&") {
			if cleaned, c := sanitizeQueryPairs(dec); c {
				cur, changed = cleaned, true
				continue
			}
		}
		break
	}
	if cur == "" {
		return "", changed
	}
	dec := unescapePermissive(cur)
	qDec := strings.ReplaceAll(dec, "+", " ")
	if isStandalone(cur) && (looksLikeURLToken(cur) || looksLikeURLToken(dec) || looksLikeURLToken(qDec)) {
		return "", true
	}
	if redactBareTokens(cur) != cur || redactBareTokens(dec) != dec {
		return "", true
	}
	if !changed && (looksLikeURLToken(cur) || looksLikeURLToken(dec) || looksLikeURLToken(qDec)) {
		return "", true
	}
	return cur, changed
}

// sanitizeQueryPairs strips credential-bearing query or fragment parameters without dropping
// or failing open on raw semicolons, percent-encoded groups, or invalid percent-escapes.
func sanitizeQueryPairs(raw string) (string, bool) {
	return sanitizeQueryPairsDepth(raw, 0)
}

func sanitizeQueryPairsDepth(raw string, depth int) (string, bool) {
	parts := strings.Split(raw, "&")
	kept := make([]string, 0, len(parts))
	changed := false
	for _, part := range parts {
		if part == "" {
			continue
		}
		if depth < 2 && !strings.Contains(part, "=") {
			if dec := unescapePermissive(part); dec != part && strings.ContainsAny(dec, "&;") {
				if cleaned, c := sanitizeQueryPairsDepth(dec, depth+1); c {
					changed = true
					if cleaned != "" {
						kept = append(kept, cleaned)
					}
					continue
				}
			}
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
				if sub == "" {
					continue
				}
				if depth < 2 && !strings.Contains(sub, "=") {
					if dec := unescapePermissive(sub); dec != sub && strings.ContainsAny(dec, "&;") {
						if cleaned, c := sanitizeQueryPairsDepth(dec, depth+1); c {
							subChanged = true
							if cleaned != "" {
								subKept = append(subKept, cleaned)
							}
							continue
						}
					}
				}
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
		if depth < 2 {
			if dec := unescapePermissive(part); dec != part && strings.ContainsAny(dec, "&;") {
				if cleaned, c := sanitizeQueryPairsDepth(dec, depth+1); c {
					changed = true
					if cleaned != "" {
						kept = append(kept, cleaned)
					}
					continue
				}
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

func unescapePermissive(s string) string {
	if !strings.ContainsRune(s, '%') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := unhex(s[i+1])
			lo, ok2 := unhex(s[i+2])
			if ok1 && ok2 {
				b.WriteByte(hi<<4 | lo)
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unhex(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func isSecretPair(pair string) bool {
	if pair == "" {
		return false
	}
	rawKey, rawVal, hasEq := strings.Cut(pair, "=")
	key := strings.ReplaceAll(unescapePermissive(rawKey), "+", " ")
	val := strings.ReplaceAll(unescapePermissive(rawVal), "+", " ")
	if isSecretParamName(rawKey) || isSecretParamName(key) {
		return true
	}
	if hasEq && (looksLikeURLToken(rawVal) || looksLikeURLToken(val)) {
		return true
	}
	// Bare param or Base64 token with trailing '=' padding (no real value after '=').
	if !hasEq || strings.Trim(rawVal, "=") == "" {
		decodedPair := strings.ReplaceAll(unescapePermissive(pair), "+", " ")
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
