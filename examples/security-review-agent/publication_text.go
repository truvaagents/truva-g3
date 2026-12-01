package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"

	"github.com/truvaagents/truva-g3/core"
)

// The exact quote stays private for credential findings. The digest binds the
// two reviewers to the same physical source line without transporting its value.
func sourceLineDigest(line string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(line)))
}

func quoteStartsOnLine(lines []string, offset int, quote string) bool {
	if offset < 0 || offset >= len(lines) {
		return false
	}
	// Trim horizontal indentation only. Trimming newlines moves an anchor.
	quote = strings.Trim(strings.TrimRight(quote, "\r\n"), " \t")
	if quote == "" || strings.HasPrefix(quote, "\n") || strings.HasPrefix(quote, "\r") {
		return false
	}
	end := min(len(lines), offset+1+strings.Count(quote, "\n"))
	return strings.HasPrefix(strings.TrimLeft(strings.Join(lines[offset:end], "\n"), " \t"), quote)
}

var credentialLiteral = regexp.MustCompile(`(?s)-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----.*?(?:-----END (?:[A-Z0-9 ]+ )?PRIVATE KEY-----|$)|\b(?:gh[pousr]_[A-Za-z0-9_]{20,}|github_pat_[A-Za-z0-9_]{20,}|sk-(?:[A-Za-z0-9_-]{16,})|AKIA[A-Z0-9]{16}|xox[baprs]-[A-Za-z0-9-]{10,})`)

// Match the entire physical assignment. An empty-looking prefix can still precede a secret.
var emptyPasswordAssignment = regexp.MustCompile(`(?i)^\s*(?:[a-z0-9_.-]+[._-])?(?:password|passwd)\s*=\s*$`)
var credentialSubject = regexp.MustCompile(`(?i)\b(?:credentials?|secrets?|passwords?|private[ _-]keys?|api[ _-]keys?|access[ _-]tokens?|hard[ -]?coded tokens?)\b`)

var exposureLanguage = regexp.MustCompile(`(?i)hard[ -]?cod|expos|leak|rotat|plaintext|plain text|cleartext|in source|embedded|checked[ -]in|committed|secret store`)

// Publication handles structured credential values and recognizable literals.
// Diagnostic redaction is deliberately broader, including plain English such
// as "basic validation", and must not turn a code finding into a secret alert.
// #nosec G101 -- these are field names used to detect credentials, never their values.
const credentialField = `(?:api[_-]?key|appid|access[_-]?token|refresh[_-]?token|auth[_-]?token|authorization|client[_-]?secret|secret[_-]?(?:key|token)|password|passwd)`

var credentialValue = regexp.MustCompile(`(?i)(?:["']?\b` + credentialField + `\b["']?\s*[:=]\s*(?:"[^"\n]*"|'[^'\n]*'|(?:bearer|basic)\s+[^\s,;}&\]]+|[^\s,;}&\]]+)|[?&](?:` + credentialField + `|key|token)=[^&#\s]+|[a-z][a-z0-9+.-]*://[^/@\s]+@)`)

// A standalone Basic header encodes "user:password". Checking its decoded
// shape distinguishes it from ordinary prose such as "basic validation".
var authorizationLiteral = regexp.MustCompile(`(?i)\b(?:basic|bearer)[ \t]+[A-Za-z0-9._~+/=-]+`)

func redactAuthorization(match string) string {
	scheme, token, _ := strings.Cut(strings.ReplaceAll(match, "\t", " "), " ")
	if strings.EqualFold(scheme, "basic") {
		decoded, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(token), "="))
		if err != nil || !bytes.ContainsRune(decoded, ':') {
			return match
		}
	}
	return "[REDACTED]"
}

func publicationText(s string) string {
	s = strings.ReplaceAll(s, "[REDACTED]", "<redacted>")
	s = credentialValue.ReplaceAllStringFunc(s, core.RedactSensitiveText)
	s = authorizationLiteral.ReplaceAllStringFunc(s, redactAuthorization)
	s = credentialLiteral.ReplaceAllString(s, "[REDACTED]")
	return strings.ReplaceAll(s, "<redacted>", "[REDACTED]")
}

func privateFinding(claim, quote, fix string) bool {
	description := claim + " " + fix
	return (credentialSubject.MatchString(description) && exposureLanguage.MatchString(description)) ||
		publicationText(claim) != claim || publicationText(quote) != quote || publicationText(fix) != fix
}

const privateClaim = "Potential credential exposure at the cited source location."
const privateFix = "Inspect the cited source privately. Remove any exposed credential and rotate it."
