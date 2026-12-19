// Package textclean bounds and cleans text that arrives from outside the
// server (request headers, upstream identity claims) before it is stored or
// printed. Storage needs valid UTF-8 of a known size; a terminal needs no
// control characters it would interpret.
package textclean

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// MaxUserAgent is the most of a User-Agent header the server keeps. Real
// browser strings are under 300 bytes.
const MaxUserAgent = 512

// UserAgent returns the part of a User-Agent header the server stores or
// logs: one line of valid UTF-8, at most MaxUserAgent bytes.
func UserAgent(s string) string {
	return Line(s, MaxUserAgent)
}

// Line returns s as one line of printable text of at most maxBytes bytes:
// invalid UTF-8 becomes U+FFFD, C0 and C1 control characters and DEL are
// dropped, and the result is cut on a character boundary. maxBytes <= 0
// leaves the length alone.
func Line(s string, maxBytes int) string {
	s = strings.ToValidUTF8(s, "�")
	if strings.IndexFunc(s, isControl) >= 0 {
		s = strings.Map(func(r rune) rune {
			if isControl(r) {
				return -1
			}
			return r
		}, s)
	}
	return Truncate(s, maxBytes)
}

// Truncate cuts s to at most maxBytes bytes without splitting a UTF-8
// sequence. maxBytes <= 0 returns s unchanged.
func Truncate(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Terminal returns s with every control character and invalid byte written
// as a visible escape (\x1b, \u0085), so printing it cannot move the cursor,
// recolour the screen or reach the clipboard. Printable text is unchanged.
func Terminal(s string) string {
	if utf8.ValidString(s) && strings.IndexFunc(s, isControl) < 0 {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r < 0x80 && isControl(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		case isControl(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// isControl reports C0 controls, DEL and C1 controls.
func isControl(r rune) bool {
	return r < 0x20 || (r >= 0x7f && r <= 0x9f)
}
