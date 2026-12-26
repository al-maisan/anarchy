// SPDX-License-Identifier: AGPL-3.0-or-later

package caldav

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrNotExpanded: the server did not expand recurrences (an RRULE or RDATE
// is left, or a time is not in UTC). Core then offers no slots for the
// tenant and pauses it with reason no_expand (design 3.5 step 1).
var ErrNotExpanded = errors.New("calendar answer is not expanded")

// Caps of one calendar object (design 3.12).
const (
	// One daily event over a 365-day horizon expands to 367 instances;
	// with two alarms each that is about 400 KB.
	maxObject  = 1 << 20
	maxLine    = 8 << 10
	maxVEvents = 2000 // per object: the busy-calendar guideline (3.17)
	maxNesting = 8
)

// Event is one event instance as needed for busy times. An all-day event
// has AllDay set and its dates in StartDate/EndDate (end exclusive, local
// dates of the tenant); others have UTC Start and End.
type Event struct {
	UID                    string
	Start, End             time.Time
	AllDay                 bool
	StartDate, EndDate     time.Time // midnight UTC of the dates, for AllDay
	Transparent, Cancelled bool
}

// unfold splits an iCalendar text into logical lines (RFC 5545 3.1).
func unfold(s string) ([]string, error) {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l == "" {
			continue
		}
		if l[0] == ' ' || l[0] == '\t' {
			if len(out) == 0 {
				return nil, errors.New("ical: continuation without a line")
			}
			out[len(out)-1] += l[1:]
		} else {
			out = append(out, l)
		}
		if len(out[len(out)-1]) > maxLine {
			return nil, errors.New("ical: line too long")
		}
	}
	return out, nil
}

// property is one content line: NAME;PARAM=VALUE:value.
type property struct {
	name   string
	params map[string]string
	value  string
}

func parseLine(l string) (property, error) {
	p := property{params: map[string]string{}}
	i := strings.IndexAny(l, ";:")
	if i <= 0 {
		return p, errors.New("ical: malformed line")
	}
	p.name = strings.ToUpper(l[:i])
	rest := l[i:]
	for rest != "" && rest[0] == ';' {
		rest = rest[1:]
		eq := strings.IndexByte(rest, '=')
		if eq <= 0 {
			return p, errors.New("ical: malformed parameter")
		}
		key := strings.ToUpper(rest[:eq])
		rest = rest[eq+1:]
		var val string
		if strings.HasPrefix(rest, `"`) {
			end := strings.IndexByte(rest[1:], '"')
			if end < 0 {
				return p, errors.New("ical: unterminated quote")
			}
			val, rest = rest[1:end+1], rest[end+2:]
		} else {
			end := strings.IndexAny(rest, ";:")
			if end < 0 {
				return p, errors.New("ical: malformed parameter")
			}
			val, rest = rest[:end], rest[end:]
		}
		p.params[key] = val
	}
	if !strings.HasPrefix(rest, ":") {
		return p, errors.New("ical: no value")
	}
	p.value = rest[1:]
	return p, nil
}

var (
	utcRe  = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z$`)
	dateRe = regexp.MustCompile(`^[0-9]{8}$`)
	durRe  = regexp.MustCompile(`^P(?:([0-9]{1,4})W|([0-9]{1,4})D)?(?:T(?:([0-9]{1,4})H)?(?:([0-9]{1,5})M)?(?:([0-9]{1,6})S)?)?$`)
)

// when is a DTSTART or DTEND: a UTC date-time or a date. A TZID or a
// floating time means the server did not expand into UTC.
func when(p property) (t time.Time, date bool, err error) {
	if _, ok := p.params["TZID"]; ok {
		return t, false, ErrNotExpanded
	}
	v := p.value
	switch {
	case p.params["VALUE"] == "DATE" || dateRe.MatchString(v):
		t, err = time.Parse("20060102", v)
		return t, true, err
	case utcRe.MatchString(v):
		t, err = time.Parse("20060102T150405Z", v)
		return t, false, err
	}
	return t, false, ErrNotExpanded
}

func duration(v string) (time.Duration, error) {
	m := durRe.FindStringSubmatch(v)
	if m == nil || v == "P" || v == "PT" {
		return 0, errors.New("ical: unsupported duration")
	}
	units := []time.Duration{7 * 24 * time.Hour, 24 * time.Hour, time.Hour, time.Minute, time.Second}
	var d time.Duration
	for i, u := range units {
		if m[i+1] != "" {
			n, _ := strconv.Atoi(m[i+1]) // durRe: at most 6 digits
			d += time.Duration(n) * u
		}
	}
	return d, nil
}

// ParseCalendar reads the VEVENTs of one calendar object. Anything that
// shows a recurrence left unexpanded is ErrNotExpanded.
func ParseCalendar(data string) ([]Event, error) {
	if len(data) > maxObject {
		return nil, errors.New("ical: object too large")
	}
	lines, err := unfold(data)
	if err != nil {
		return nil, err
	}
	var events []Event
	var stack []string
	var cur map[string]property
	vevents := 0
	for _, l := range lines {
		p, err := parseLine(l)
		if err != nil {
			return nil, err
		}
		switch p.name {
		case "BEGIN":
			if len(stack) >= maxNesting {
				return nil, errors.New("ical: components nested too deep")
			}
			stack = append(stack, strings.ToUpper(p.value))
			if stack[len(stack)-1] == "VEVENT" {
				if vevents++; vevents > maxVEvents {
					return nil, errors.New("ical: too many events in one object")
				}
				cur = map[string]property{}
			}
			continue
		case "END":
			if len(stack) == 0 || stack[len(stack)-1] != strings.ToUpper(p.value) {
				return nil, errors.New("ical: unbalanced END")
			}
			if stack[len(stack)-1] == "VEVENT" {
				e, err := event(cur)
				if err != nil {
					return nil, err
				}
				events = append(events, e)
				cur = nil
			}
			stack = stack[:len(stack)-1]
			continue
		}
		if cur != nil && len(stack) > 0 && stack[len(stack)-1] == "VEVENT" {
			if p.name == "RRULE" || p.name == "RDATE" {
				return nil, ErrNotExpanded
			}
			cur[p.name] = p
		}
	}
	if len(stack) != 0 {
		return nil, errors.New("ical: unterminated component")
	}
	return events, nil
}

func event(props map[string]property) (Event, error) {
	var e Event
	ds, ok := props["DTSTART"]
	if !ok {
		return e, errors.New("ical: event without DTSTART")
	}
	start, date, err := when(ds)
	if err != nil {
		return e, err
	}
	var end time.Time
	if de, ok := props["DTEND"]; ok {
		var d2 bool
		if end, d2, err = when(de); err != nil {
			return e, err
		}
		if d2 != date {
			return e, errors.New("ical: DTSTART and DTEND of different types")
		}
	} else if du, ok := props["DURATION"]; ok {
		d, err := duration(du.value)
		if err != nil {
			return e, err
		}
		end = start.Add(d)
	} else if date {
		end = start.AddDate(0, 0, 1) // a date alone: that one day
	} else {
		end = start // a date-time alone: an instant (RFC 5545 3.6.1)
	}
	if date && !end.After(start) {
		end = start.AddDate(0, 0, 1) // an all-day event never blocks less than its day
	}
	if end.Before(start) {
		return e, errors.New("ical: event ends before it starts")
	}
	e.UID = props["UID"].value
	e.Transparent = strings.EqualFold(props["TRANSP"].value, "TRANSPARENT")
	e.Cancelled = strings.EqualFold(props["STATUS"].value, "CANCELLED")
	if date {
		e.AllDay, e.StartDate, e.EndDate = true, start, end
	} else {
		e.Start, e.End = start, end
	}
	return e, nil
}
