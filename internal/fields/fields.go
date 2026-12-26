// SPDX-License-Identifier: AGPL-3.0-or-later

// Package fields holds the character and format rules for values that end
// up in mails, calendar events and pages (design 3.7, 3.12).
package fields

import (
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Allowed reports whether a character may appear in a text that ends up in
// a mail, a calendar event or a page: an allowlist of letters, marks,
// numbers, punctuation, symbols and the plain space separators (Unicode L,
// M, N, P, S, Zs). Everything else is refused: control and format
// characters (CR, LF, tab, BiDi, zero-width), line and paragraph
// separators, private use, surrogates, noncharacters and unassigned code
// points. Also refused: U+FFFD (what a broken encoding, such as a lone
// surrogate escape in JSON, turns into), the characters Unicode lists as
// invisible by default although they are letters or marks (the Hangul
// fillers U+115F, U+1160, U+3164, U+FFA0, the combining grapheme joiner,
// ...), and the blank braille pattern U+2800: they look like nothing or
// like a space. The joiners ZWNJ and ZWJ (U+200C, U+200D) are format
// characters and so refused too, also inside Persian or Indic names.
func Allowed(r rune) bool {
	return r != utf8.RuneError && r != 0x2800 && !unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) &&
		unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Zs)
}

// Text checks a short display text: valid UTF-8, at most max characters,
// only Allowed characters, no "=?" (such texts reach mail headers, where an
// RFC 2047 encoded-word would be decoded into other text), no leading or
// trailing space, not empty.
func Text(s string, max int) error {
	if !utf8.ValidString(s) {
		return errors.New("not valid UTF-8")
	}
	if s == "" {
		return errors.New("empty")
	}
	if n := utf8.RuneCountInString(s); n > max {
		return fmt.Errorf("%d characters, at most %d", n, max)
	}
	if strings.TrimSpace(s) != s {
		return errors.New("leading or trailing space")
	}
	if strings.Contains(s, "=?") {
		return errors.New("encoded-word marker =?")
	}
	for _, r := range s {
		if !Allowed(r) {
			return errors.New("character not allowed")
		}
	}
	return nil
}

// Address checks one bare email address (design 3.12): at most 254 bytes,
// what net/mail parses is exactly the input with no display name, none of
// the characters quote, space, ; : \ < >, and an ASCII domain that is a
// host name (Hostname, any case: no address literal, no "localhost", no
// numbers only). A non-ASCII
// (IDN) domain is refused: it is the same mailbox as its xn-- form, and two
// spellings would give two keys for the never-mail list and the limits.
func Address(s string) error {
	if s == "" || len(s) > 254 {
		return errors.New("empty or longer than 254 bytes")
	}
	if strings.ContainsAny(s, "\" ;:\\<>") {
		return errors.New("not a bare address")
	}
	for _, r := range s {
		if r < 0x21 || r == 0x7f || !utf8.ValidRune(r) {
			return errors.New("control character")
		}
	}
	a, err := mail.ParseAddress(s)
	if err != nil || a.Name != "" || a.Address != s {
		return errors.New("not a bare address")
	}
	domain := s[strings.LastIndexByte(s, '@')+1:]
	for _, r := range domain {
		if r > 0x7f {
			return errors.New("non-ASCII domain: use its ASCII (xn--) form")
		}
	}
	if err := Hostname(strings.ToLower(domain)); err != nil {
		return fmt.Errorf("domain: %w", err)
	}
	return nil
}

// PrintableASCII reports whether s holds only printable ASCII (0x21-0x7e):
// no space, no control character, nothing beyond ASCII. The rule for URLs
// written into events and mails (the video URL and its template).
func PrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

var hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Hostname checks a DNS host name in lower case: labels of letters, digits
// and inner hyphens, at least two labels, the last not all digits, at
// most 253 bytes.
func Hostname(s string) error {
	if len(s) > 253 {
		return errors.New("longer than 253 bytes")
	}
	labels := strings.Split(s, ".")
	if len(labels) < 2 {
		return errors.New("not a full host name")
	}
	for _, l := range labels {
		if !hostLabel.MatchString(l) {
			return errors.New("not a lower-case host name")
		}
	}
	if strings.Trim(labels[len(labels)-1], "0123456789") == "" {
		return errors.New("last label is all digits (an IP address?)")
	}
	return nil
}

// AddressKey is the normalised form of an address for everything keyed by
// address: the per-address limits, the service-wide counter and the "never
// mail me again" list (design 3.12). Unicode NFC, lower case, the +tag of
// the local part removed; for Gmail also the dots of the local part, and
// googlemail.com read as gmail.com. It errs toward one key for several
// spellings: an opt-out must cover them all. Mail always goes to the
// address as given.
func AddressKey(addr string) string {
	a := strings.ToLower(norm.NFC.String(addr))
	at := strings.LastIndexByte(a, '@')
	if at < 0 {
		return a
	}
	local, domain := a[:at], a[at+1:]
	local, _, _ = strings.Cut(local, "+")
	if domain == "googlemail.com" {
		domain = "gmail.com"
	}
	if domain == "gmail.com" {
		local = strings.ReplaceAll(local, ".", "")
	}
	return local + "@" + domain
}
