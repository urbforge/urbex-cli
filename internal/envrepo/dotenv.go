package envrepo

import (
	"regexp"
	"strings"
)

// Compose reads an env_file in one of two formats (urbforge/urbex-cli#244).
// The default one expands $NAME and ${...}, cuts an unquoted value at " #",
// trims it and removes the quotes around it: urbex quotes the values it
// writes there that this would change. The raw one leaves every value as
// it is, on one line: the secrets are read with it, since they are also
// edited with plain sops.

// rawFormat is the line of compose.yaml that has the secrets read as they
// are.
const rawFormat = "        format: raw\n"

// expansion is what Compose expands: $NAME, ${...}, and $$, which becomes
// one $. A $ before anything else stays.
var expansion = regexp.MustCompile(`\$[${A-Za-z_]`)

// ComposeChanges reports whether Compose's default format gives a service
// something else than v, written as it is.
func ComposeChanges(v string) bool {
	return strings.ContainsAny(v, "\r\n") || strings.TrimSpace(v) != v ||
		strings.HasPrefix(v, `"`) || strings.HasPrefix(v, "'") ||
		strings.Contains(v, " #") || expansion.MatchString(v)
}

// envValue is v as urbex writes it in an env file: as it is, if Compose
// leaves it so, or in double quotes.
func envValue(v string) string {
	if !ComposeChanges(v) {
		return v
	}
	return `"` + envEscaper.Replace(v) + `"`
}

var envEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "\r", `\r`, "\n", `\n`)

// expandedByHand reports whether Compose expands or cuts a value written
// by hand in config.env, as it is in the file. Quotes around a value, and
// what they protect, are what its author meant.
func expandedByHand(written string) bool {
	v := strings.TrimSpace(written)
	switch {
	case strings.HasPrefix(v, "'"):
		return false
	case strings.HasPrefix(v, `"`):
		// Without the escaped characters, up to the closing quote.
		inside, _, _ := strings.Cut(escaped.ReplaceAllString(v[1:], ""), `"`)
		return expansion.MatchString(inside)
	}
	return strings.Contains(v, " #") || expansion.MatchString(v)
}

var escaped = regexp.MustCompile(`\\.`)
