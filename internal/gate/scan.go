// SPDX-License-Identifier: AGPL-3.0-or-later

package gate

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Normalize prepares text for matching: NFKC (so full-width letters,
// ligatures and decomposed accents fold to their plain form), then it drops
// NUL bytes (UTF-16 text in the ASCII range then matches), format and other
// invisible characters (zero-width, BiDi controls, soft hyphen, BOM),
// variation selectors and combining marks that NFKC left alone, so none of
// them can split a word. Invalid UTF-8 becomes U+FFFD; ASCII letters next
// to it still match.
func Normalize(s string) string {
	s = norm.NFKC.String(strings.ToValidUTF8(s, "�"))
	return strings.Map(func(r rune) rune {
		if r == 0 || unicode.In(r, unicode.Cf, unicode.Mn, unicode.Me,
			unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) {
			return -1
		}
		return r
	}, s)
}

// Hit is one line that holds a private word.
type Hit struct {
	Label string
	Line  string // cleaned for printing, at most 160 runes
}

// Scan returns the lines of text that hold a private word, the maintainer's
// name parts or email, or the account. Two exceptions are removed first, as
// exact strings: the module path and "Copyright (C) <year>[-<year>] <name>".
func (c *Config) Scan(label, text string) []Hit {
	var hits []Hit
	for _, line := range strings.Split(text, "\n") {
		n := Normalize(line)
		n = strings.ReplaceAll(n, c.Module, "")
		n = c.copyright.ReplaceAllString(n, "")
		if c.matches(n) {
			hits = append(hits, Hit{label, printable(line)})
		}
	}
	return hits
}

func (c *Config) matches(s string) bool {
	low := strings.ToLower(s)
	for _, f := range c.Fixed {
		if strings.Contains(low, f) {
			return true
		}
	}
	for _, re := range c.Patterns {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// printable cuts a line to 160 runes and replaces control characters, so
// pushed content cannot send escape sequences to the terminal.
func printable(s string) string {
	r := []rune(strings.ToValidUTF8(s, "?"))
	if len(r) > 160 {
		r = r[:160]
	}
	for i, c := range r {
		if unicode.IsControl(c) || unicode.Is(unicode.Cf, c) {
			r[i] = '?'
		}
	}
	return string(r)
}
