package cjobs

import (
	"regexp"
	"strings"
)

const (
	maxErrorLength = 4000
	redacted       = "[redacted]"
)

var (
	// A quoted address ends at its closing quote, since a malformed one can hold spaces. Any other
	// ends at a space, which can also hide the words stuck to it but never leaves part of a secret.
	// The slashes can be escaped, as some services do in the JSON they answer with.
	addressPattern = regexp.MustCompile(`"[A-Za-z][A-Za-z0-9+.-]*:(?:\\*/){2}(?:[^"\\]|\\.)*"?|[A-Za-z][A-Za-z0-9+.-]*:(?:\\*/){2}\S*`)
	slashesPattern = regexp.MustCompile(`:(?:\\*/){2}`)
	hostPattern    = regexp.MustCompile(`^(?:[A-Za-z0-9._-]+|\[[0-9A-Fa-f:.]+\])(?::[0-9]*)?$`)
)

// cleanError makes an error's text safe to save and log. Errors from HTTP clients hold the full
// address of the request, and services often put keys in it, so only its scheme and host are kept.
func cleanError(text string) string {
	// Postgres refuses these, which would stop the result from ever being saved.
	text = strings.ReplaceAll(strings.ToValidUTF8(text, "\uFFFD"), "\x00", "")

	text = addressPattern.ReplaceAllStringFunc(text, func(address string) string {
		if strings.HasPrefix(address, `"`) {
			return `"` + redactAddress(strings.Trim(address, `"`)) + `"`
		}

		return redactAddress(address)
	})

	if strings.TrimSpace(text) == "" {
		return "the error has no message"
	}

	runes := []rune(text)
	if len(runes) > maxErrorLength {
		return string(runes[:maxErrorLength]) + "... [truncated]"
	}

	return text
}

func redactAddress(address string) string {
	var (
		slashes      = slashesPattern.FindStringIndex(address)
		scheme, rest = address[:slashes[0]], address[slashes[1]:]
		host, tail   = rest, ""
	)

	if end := strings.IndexAny(rest, `/?#\`); end >= 0 {
		host, tail = rest[:end], rest[end:]
	}

	at := strings.LastIndex(host, "@")

	switch {
	case !hostPattern.MatchString(host[at+1:]),
		// The "host" may be the start of a password that has a slash in it.
		at < 0 && strings.Contains(tail, "@"):
		return scheme + "://" + redacted
	case at < 0 && (tail == "" || tail == "/"):
		return address
	default:
		return scheme + "://" + host[at+1:] + "/" + redacted
	}
}
