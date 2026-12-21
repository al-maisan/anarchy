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
)

// Text checks a short display text: valid UTF-8, at most max characters,
// no control or format characters (Cc, Cf: CR, LF, BiDi overrides, ...),
// no leading or trailing space, not empty.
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
	for _, r := range s {
		if unicode.In(r, unicode.Cc, unicode.Cf) {
			return errors.New("control or format character")
		}
	}
	return nil
}

// Address checks one bare email address (design 3.12): at most 254 bytes,
// what net/mail parses is exactly the input with no display name, and none
// of the characters quote, space, ; : \ < >.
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
	return nil
}

var hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Hostname checks a DNS host name in lower case: labels of letters, digits
// and inner hyphens, at least two labels, at most 253 bytes.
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
	return nil
}
