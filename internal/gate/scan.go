// SPDX-License-Identifier: AGPL-3.0-or-later

package gate

import (
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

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
// Text that is not valid UTF-8 is also read as Latin-1, and all text also
// as UTF-16 (both byte orders, from both byte offsets: a line cut out of
// UTF-16 text may start in the middle of a unit; UTF-16 of non-Latin
// letters need not hold a NUL byte), so words in those encodings are found
// too. Read as UTF-16, normal text turns into noise that matches nothing.
func (c *Config) Scan(label, text string) []Hit {
	var hits []Hit
	seen := map[string]bool{}
	for _, v := range decodings(text) {
		for _, line := range strings.Split(v, "\n") {
			n := Normalize(line)
			n = strings.ReplaceAll(n, c.Module, "")
			n = c.copyright.ReplaceAllString(n, "")
			if p := printable(line); c.matches(n) && !seen[p] {
				seen[p] = true
				hits = append(hits, Hit{label, p})
			}
		}
	}
	return hits
}

// decodings returns text and the other readings of it described at Scan.
func decodings(text string) []string {
	out := []string{text}
	if !utf8.ValidString(text) {
		r := make([]rune, len(text))
		for i := 0; i < len(text); i++ {
			r[i] = rune(text[i])
		}
		out = append(out, string(r))
	}
	if len(text) > 1 {
		for start := 0; start < 2; start++ {
			for _, le := range []bool{true, false} {
				u := make([]uint16, 0, len(text)/2)
				for i := start; i+1 < len(text); i += 2 {
					a, b := uint16(text[i]), uint16(text[i+1])
					if le {
						u = append(u, a|b<<8)
					} else {
						u = append(u, a<<8|b)
					}
				}
				out = append(out, string(utf16.Decode(u)))
			}
		}
	}
	return out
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
