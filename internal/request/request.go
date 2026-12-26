// SPDX-License-Identifier: AGPL-3.0-or-later

// Package request decodes and checks the bodies of the public POST routes
// (design 3.4, 3.7, 3.12, 3.15). anarchy-api uses it on every request, and
// anarchy-core again on every inbox entry: both sides apply the same rules.
//
// The JSON is strict: exactly one object with only the route's keys, each
// once (also when a key is written with escapes), every value a string,
// valid UTF-8, no trailing data. Errors name the field and the rule, never
// the input.
package request

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/al-maisan/anarchy/internal/fields"
	"github.com/al-maisan/anarchy/internal/keys"
)

// MaxBody is the largest body accepted (design 3.15).
const MaxBody = 16 << 10

// Limits of the free-text fields, in characters (design 3.7).
const (
	MaxName   = 100
	MaxNote   = 500
	maxAltcha = 2048
)

// Error is a refused body. Field and Rule are fixed strings, safe to log
// and count; they never hold input.
type Error struct{ Field, Rule string }

func (e *Error) Error() string {
	if e.Field == "" {
		return "body: " + e.Rule
	}
	return e.Field + ": " + e.Rule
}

func bad(field, rule string) error { return &Error{field, rule} }

// Book is the body of POST /api/<name>/book.
type Book struct{ ID, Slot, Name, Email, Note, Altcha string }

// Link is the body of POST …/confirm, …/cancel and …/nomail; Slot is set
// only for …/reschedule.
type Link struct{ Token, Slot, Altcha string }

// Strict reads body as one JSON object whose keys are exactly the required
// ones plus any of the optional ones, every value a string.
func Strict(body []byte, required, optional []string) (map[string]string, error) {
	if len(body) > MaxBody {
		return nil, bad("", "too large")
	}
	// The decoder would turn invalid UTF-8 into U+FFFD without a word.
	if !utf8.Valid(body) {
		return nil, bad("", "not valid UTF-8")
	}
	if bytes.IndexByte(body, 0) >= 0 {
		return nil, bad("", "NUL byte")
	}
	allowed := map[string]bool{}
	for _, k := range append(append([]string{}, required...), optional...) {
		allowed[k] = true
	}
	d := json.NewDecoder(bytes.NewReader(body))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, bad("", "not a JSON object")
	}
	out := map[string]string{}
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return nil, bad("", "malformed JSON")
		}
		k, ok := t.(string)
		if !ok {
			return nil, bad("", "malformed JSON")
		}
		if !allowed[k] {
			return nil, bad("", "unknown key")
		}
		if _, dup := out[k]; dup {
			return nil, bad(k, "duplicate key")
		}
		t, err = d.Token()
		if err != nil {
			return nil, bad("", "malformed JSON")
		}
		v, ok := t.(string) // also refuses null, numbers, booleans, objects, arrays
		if !ok {
			return nil, bad(k, "not a string")
		}
		out[k] = v
	}
	if t, err := d.Token(); err != nil || t != json.Delim('}') {
		return nil, bad("", "malformed JSON")
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, bad("", "trailing data")
	}
	for _, k := range required {
		if _, ok := out[k]; !ok {
			return nil, bad(k, "missing")
		}
	}
	return out, nil
}

// DecodeBook decodes and checks a booking request; the text fields come
// back in their canonical form.
func DecodeBook(body []byte) (*Book, error) {
	m, err := Strict(body, []string{"id", "slot", "name", "email", "altcha"}, []string{"note"})
	if err != nil {
		return nil, err
	}
	b := &Book{}
	if b.ID, err = ID(m["id"]); err != nil {
		return nil, err
	}
	if b.Slot, err = Slot(m["slot"]); err != nil {
		return nil, err
	}
	if b.Name, err = Name(m["name"]); err != nil {
		return nil, err
	}
	if b.Email, err = Email(m["email"]); err != nil {
		return nil, err
	}
	if b.Note, err = Note(m["note"]); err != nil {
		return nil, err
	}
	if b.Altcha, err = Altcha(m["altcha"]); err != nil {
		return nil, err
	}
	return b, nil
}

// Route is a link route.
type Route string

// The link routes.
const (
	Confirm    Route = "confirm"
	Cancel     Route = "cancel"
	Reschedule Route = "reschedule"
	NoMail     Route = "nomail"
)

// DecodeLink decodes and checks the body of a link route. Only the form of
// the token is checked here (design 3.4); anarchy-core verifies it.
func DecodeLink(r Route, body []byte) (*Link, error) {
	req := []string{"token", "altcha"}
	switch r {
	case Confirm, Cancel, NoMail:
	case Reschedule:
		req = append(req, "slot")
	default:
		return nil, bad("", "unknown route")
	}
	m, err := Strict(body, req, nil)
	if err != nil {
		return nil, err
	}
	l := &Link{Token: m["token"]}
	if r == NoMail {
		if !keys.NoMailTokenForm(l.Token) {
			return nil, bad("token", "malformed")
		}
	} else if _, _, ok := keys.ParseToken(l.Token); !ok {
		return nil, bad("token", "malformed")
	}
	if r == Reschedule {
		if l.Slot, err = Slot(m["slot"]); err != nil {
			return nil, err
		}
	}
	if l.Altcha, err = Altcha(m["altcha"]); err != nil {
		return nil, err
	}
	return l, nil
}

// refused reports a character that may not appear in any field: anything
// fields.Allowed does not allow (control and format characters, line and
// paragraph separators, private use, noncharacters, unassigned code points,
// and U+FFFD, which a lone surrogate escape like "\ud800" decodes to).
func refused(r rune) bool { return !fields.Allowed(r) }

// text checks the raw value for refused characters (before anything could
// hide them), then returns it in NFC, trimmed; with collapse, every run of
// whitespace inside becomes one space.
func text(field, s string, max int, collapse bool) (string, error) {
	for _, r := range s {
		if refused(r) {
			return "", bad(field, "character not allowed")
		}
	}
	s = strings.TrimSpace(norm.NFC.String(s))
	if collapse {
		s = strings.Join(strings.Fields(s), " ")
	}
	if utf8.RuneCountInString(s) > max {
		return "", bad(field, fmt.Sprintf("more than %d characters", max))
	}
	return s, nil
}

// Name checks and canonicalises the guest's name: not empty, at most 100
// characters, no "=?" (the name goes into mail subjects and display names,
// where a mail client would decode an RFC 2047 encoded-word such as
// "=?utf-8?q?...?=" into other text).
func Name(s string) (string, error) {
	s, err := text("name", s, MaxName, true)
	switch {
	case err != nil:
		return "", err
	case !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }):
		return "", bad("name", "no letter or digit")
	case strings.Contains(s, "=?"):
		return "", bad("name", "encoded-word marker")
	}
	return s, nil
}

// Note checks and canonicalises the optional note: at most 500 characters.
func Note(s string) (string, error) { return text("note", s, MaxNote, false) }

// Email checks one bare address (fields.Address) and returns it in lower
// case (design 3.15).
func Email(s string) (string, error) {
	for _, r := range s {
		if refused(r) {
			return "", bad("email", "character not allowed")
		}
	}
	s = strings.ToLower(s)
	if err := fields.Address(s); err != nil {
		return "", bad("email", "not one bare address")
	}
	return s, nil
}

var idRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// ID checks the browser's request UUID: lower case, version 4 (what
// crypto.randomUUID makes).
func ID(s string) (string, error) {
	if !idRe.MatchString(s) {
		return "", bad("id", "not a lower-case UUID v4")
	}
	return s, nil
}

var slotRe = regexp.MustCompile(`^([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}Z)/([0-9]{2,3})$`)

// Slot checks the form of a slot ID: the UTC start to the minute and the
// length in minutes, e.g. "2026-12-21T09:00Z/30" (design 3.5). Whether it is
// one of the tenant's slots is checked against the slots, not here.
func Slot(s string) (string, error) {
	m := slotRe.FindStringSubmatch(s)
	if m == nil {
		return "", bad("slot", "malformed")
	}
	t, err := time.Parse("2006-01-02T15:04Z", m[1])
	if err != nil || t.Format("2006-01-02T15:04Z") != m[1] {
		return "", bad("slot", "not a valid time")
	}
	n, err := strconv.Atoi(m[2])
	if err != nil || n < 10 || n > 240 || m[2][0] == '0' {
		return "", bad("slot", "length outside 10..240 minutes")
	}
	return s, nil
}

var altchaRe = regexp.MustCompile(`^[A-Za-z0-9+/=_-]+$`)

// Altcha checks only the form of the proof-of-work payload (base64, at
// most 2 KB); anarchy-api verifies it.
func Altcha(s string) (string, error) {
	if len(s) > maxAltcha || !altchaRe.MatchString(s) {
		return "", bad("altcha", "malformed")
	}
	return s, nil
}

// IsError reports whether err is a refused body (and not, say, a bug).
func IsError(err error) bool {
	e, ok := errors.AsType[*Error](err)
	return ok && e != nil
}
