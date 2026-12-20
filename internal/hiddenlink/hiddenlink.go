// Package hiddenlink encodes a URL as an invisible masked link so the bot can
// recover it from its own message after the tracking token has been purged.
package hiddenlink

import (
	"regexp"
	"strings"
)

const zws = "\u200b" // zero-width space: el "texto" del link no se ve

var (
	pattern = regexp.MustCompile(`\[` + zws + `\]\((https?://[^)\s]+)\)`)
	escaper = strings.NewReplacer(")", "%29", "(", "%28", " ", "%20")
)

// Encode returns markdown that renders as nothing but carries the URL.
func Encode(url string) string {
	return "[" + zws + "](" + escaper.Replace(url) + ")"
}

// Decode extracts the URL written by Encode.
func Decode(text string) (string, bool) {
	match := pattern.FindStringSubmatch(text)
	if match == nil {
		return "", false
	}
	return match[1], true
}
