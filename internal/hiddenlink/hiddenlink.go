// Package hiddenlink stores a URL as zero-width characters so the bot can
// recover it from its own message. It is neither visible nor clickable.
package hiddenlink

import (
	"regexp"
	"strings"
)

const (
	zero  = '\u200b' // bit 0
	one   = '\u200c' // bit 1
	fence = "\u200d\u200d\u200d"
)

// Formato anterior ([⠀](url)); se mantiene solo para leer avisos ya enviados.
var maskedPattern = regexp.MustCompile(
	`\[[` + string(zero) + "\u2800" + `]\]\((https?://[^)\s]+)\)`,
)

// Encode returns an invisible, non-clickable block carrying raw.
func Encode(raw string) string {
	var out strings.Builder
	out.WriteString(fence)
	for _, value := range []byte(raw) {
		for bit := 7; bit >= 0; bit-- {
			if value>>uint(bit)&1 == 1 {
				out.WriteRune(one)
			} else {
				out.WriteRune(zero)
			}
		}
	}
	out.WriteString(fence)
	return out.String()
}

// Decode extracts the URL written by Encode, or by the older masked format.
func Decode(text string) (string, bool) {
	if raw, ok := decodeInvisible(text); ok {
		return raw, true
	}
	if match := maskedPattern.FindStringSubmatch(text); match != nil {
		return match[1], true
	}
	return "", false
}

func decodeInvisible(text string) (string, bool) {
	end := strings.LastIndex(text, fence)
	if end < 0 {
		return "", false
	}
	head := text[:end]
	start := strings.LastIndex(head, fence)
	if start < 0 {
		return "", false
	}
	bits := []rune(head[start+len(fence):])
	if len(bits) == 0 || len(bits)%8 != 0 {
		return "", false
	}
	decoded := make([]byte, 0, len(bits)/8)
	for index := 0; index < len(bits); index += 8 {
		var value byte
		for _, bit := range bits[index : index+8] {
			value <<= 1
			switch bit {
			case one:
				value |= 1
			case zero:
			default:
				return "", false
			}
		}
		decoded = append(decoded, value)
	}
	raw := string(decoded)
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		return "", false
	}
	return raw, true
}
