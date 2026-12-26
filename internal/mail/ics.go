// SPDX-License-Identifier: AGPL-3.0-or-later

package mail

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/al-maisan/anarchy/internal/fields"
	"github.com/al-maisan/anarchy/internal/keys"
)

// Event is a booking as an iCalendar event (design 3.5 step 4). Core always
// writes the whole event from its request state.
type Event struct {
	UID           string // the request ID
	OrganizerName string // the tenant's display name
	Organizer     string // the service's sender address (stored per booking)
	AttendeeName  string // the guest
	Attendee      string
	Start, End    time.Time
	Sequence      int
	Generation    uint64 // of the reschedule links (design 3.19), also covered by the mark
	MoveCount     uint64 // the guest's moves so far (reschedule_count)
	Summary       string
	Description   string
	VideoURL      string // "" when the tenant has no video rooms
	Note          string // the guest's note, also in its own property
	Mark          string // core's mark (design 3.21), "" when not set yet
	Stamp         time.Time
	Cancel        bool // METHOD:CANCEL with STATUS:CANCELLED
}

// escapeText escapes a TEXT value (RFC 5545 3.3.11).
func escapeText(s string) string {
	return strings.NewReplacer(`\`, `\\`, ";", `\;`, ",", `\,`, "\r\n", `\n`, "\n", `\n`, "\r", `\n`).Replace(s)
}

// quoteParam encodes a parameter value (RFC 6868: ^ ^^, newline ^n, " ^')
// and always puts it in quotes, so ";", ":" and "," cannot end it.
func quoteParam(s string) string {
	s = strings.NewReplacer("^", "^^", "\r\n", "^n", "\n", "^n", "\r", "^n", `"`, "^'").Replace(s)
	return `"` + s + `"`
}

// fold writes one content line folded at 75 octets without splitting a
// UTF-8 sequence (RFC 5545 3.1).
func fold(b *strings.Builder, line string) {
	n := 0
	for len(line) > 0 {
		max := 75
		if n > 0 {
			max = 74 // the leading space counts
			b.WriteString("\r\n ")
		}
		cut := len(line)
		if cut > max {
			cut = max
			for cut > 0 && !utf8.RuneStart(line[cut]) {
				cut--
			}
			if cut == 0 { // no character start found (invalid UTF-8): move on anyway
				cut = max
			}
		}
		b.WriteString(line[:cut])
		line = line[cut:]
		n++
	}
	b.WriteString("\r\n")
}

const icsTime = "20060102T150405Z"

// check refuses an event whose values could break the format: the
// addresses and the ID are checked again here, so a caller's mistake cannot
// inject a line.
func (e *Event) check() error {
	// Only what the field rules allow (fields.Allowed): no control
	// characters, no Unicode line or paragraph separators (U+2028, U+2029,
	// U+0085), which a reader may take as line breaks. The description may
	// hold "\n" (escaped by the writer).
	for i, s := range []string{e.Description, e.OrganizerName, e.AttendeeName, e.Summary, e.Note, e.Mark} {
		if !utf8.ValidString(s) {
			return errors.New("ics: text is not valid UTF-8")
		}
		for _, r := range s {
			if !fields.Allowed(r) && (i != 0 || r != '\n') {
				return fmt.Errorf("ics: character %U not allowed", r)
			}
		}
	}
	if !fields.PrintableASCII(e.VideoURL) {
		return errors.New("ics: bad video URL")
	}
	if !keys.ValidRequestID(e.UID) {
		return errors.New("ics: UID is not a request ID")
	}
	for _, a := range []string{e.Organizer, e.Attendee} {
		if err := fields.Address(a); err != nil {
			return fmt.Errorf("ics: address: %w", err)
		}
	}
	if !e.End.After(e.Start) || e.Sequence < 0 {
		return errors.New("ics: bad times or sequence")
	}
	if e.VideoURL != "" && (!strings.HasPrefix(e.VideoURL, "https://") || strings.ContainsAny(e.VideoURL, "\r\n \"")) {
		return errors.New("ics: bad video URL")
	}
	if strings.ContainsAny(e.Mark, "\r\n") {
		return errors.New("ics: bad mark")
	}
	return nil
}

// ICS writes the event as a VCALENDAR with METHOD REQUEST or CANCEL (the
// part of an invite mail, RFC 5546) or, with method "", as the object stored
// in the bookings collection.
func (e *Event) ICS(method string) (string, error) {
	if err := e.check(); err != nil {
		return "", err
	}
	if method != "" && method != "REQUEST" && method != "CANCEL" {
		return "", errors.New("ics: unknown method")
	}
	var b strings.Builder
	line := func(s string) { fold(&b, s) }
	line("BEGIN:VCALENDAR")
	line("VERSION:2.0")
	line("PRODID:-//anarchy//booking//EN")
	if method != "" {
		line("METHOD:" + method)
	}
	line("BEGIN:VEVENT")
	line("UID:" + e.UID)
	line("DTSTAMP:" + e.Stamp.UTC().Format(icsTime))
	line("DTSTART:" + e.Start.UTC().Format(icsTime))
	line("DTEND:" + e.End.UTC().Format(icsTime))
	line(fmt.Sprintf("SEQUENCE:%d", e.Sequence))
	line("SUMMARY:" + escapeText(e.Summary))
	line("DESCRIPTION:" + escapeText(e.Description))
	line("ORGANIZER;CN=" + quoteParam(e.OrganizerName) + ":mailto:" + e.Organizer)
	line("ATTENDEE;CN=" + quoteParam(e.AttendeeName) + ";ROLE=REQ-PARTICIPANT;RSVP=FALSE:mailto:" + e.Attendee)
	line("TRANSP:OPAQUE")
	if e.Cancel {
		line("STATUS:CANCELLED")
	} else {
		line("STATUS:CONFIRMED")
	}
	if e.VideoURL != "" {
		line("LOCATION:" + escapeText(e.VideoURL))
		line("X-ANARCHY-VIDEO-URL:" + escapeText(e.VideoURL))
	}
	if e.Note != "" {
		line("X-ANARCHY-NOTE:" + escapeText(e.Note))
	}
	line(fmt.Sprintf("X-ANARCHY-GENERATION:%d", e.Generation))
	line(fmt.Sprintf("X-ANARCHY-RESCHEDULE-COUNT:%d", e.MoveCount))
	if e.Mark != "" {
		line("X-ANARCHY-MARK:" + escapeText(e.Mark))
	}
	line("END:VEVENT")
	line("END:VCALENDAR")
	return b.String(), nil
}
