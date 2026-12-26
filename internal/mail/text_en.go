// SPDX-License-Identifier: AGPL-3.0-or-later

package mail

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// The English mail texts: every string of the mails is here (one file per
// language, design 3.2). The texts are fixed; only the page title, the
// tenant's display name, times and links vary, and in the tenant's notice
// the guest's own data. A guest's name or note never appears in a mail to
// the guest.

// Slot is the booked time as shown in mails.
type Slot struct {
	Start  time.Time
	Length time.Duration
	Zone   *time.Location
}

func (s Slot) String() string {
	t := s.Start.In(s.Zone)
	return fmt.Sprintf("%s, %d minutes (%s)", t.Format("Monday, 2 January 2006, 15:04"), int(s.Length/time.Minute), s.Zone.String())
}

// Text is one rendered mail: subject and text/plain body.
type Text struct{ Subject, Body string }

const replyNote = "To cancel or move this booking, use the links in this mail. Answers through the buttons of your calendar app are not read by the booking system; a plain reply to this mail reaches a person."

// link checks a link core built (https, no space or line break).
func link(u string) (string, error) {
	if !strings.HasPrefix(u, "https://") || strings.ContainsAny(u, " \t\r\n\"<>") || len(u) > 2048 {
		return "", errors.New("mail: bad link")
	}
	return u, nil
}

func links(us ...string) error {
	for _, u := range us {
		if _, err := link(u); err != nil {
			return err
		}
	}
	return nil
}

// ConfirmText is the double opt-in mail to the guest (design 3.5 step 2):
// the slot (from the checked slot), the confirm link and the "never mail
// me again" link; no guest-supplied text.
func ConfirmText(title string, s Slot, confirmURL, noMailURL string, lifetime time.Duration) (Text, error) {
	if err := links(confirmURL, noMailURL); err != nil {
		return Text{}, err
	}
	return Text{
		Subject: "Please confirm your booking: " + title,
		Body: "Someone asked to book this time with your address:\n\n" +
			"  " + title + "\n  " + s.String() + "\n\n" +
			fmt.Sprintf("To confirm, open this link within %d minutes:\n\n  %s\n\n", int(lifetime/time.Minute), confirmURL) +
			"If you did not ask for this, do nothing: without a confirmation nothing is booked.\n\n" +
			"Never mail me again (also no other booking pages of this service):\n  " + noMailURL + "\n",
	}, nil
}

// BookedText is the guest's confirmation (it carries the event).
func BookedText(title, host string, s Slot, cancelURL, rescheduleURL, videoURL string) (Text, error) {
	return guestLinks("Booked: "+title, "Your booking with "+host+" is confirmed:", title, s, cancelURL, rescheduleURL, videoURL)
}

// MovedText is the guest's mail after a move (it carries the event with
// the new SEQUENCE) with the new links; byHost says the tenant moved it.
func MovedText(title, host string, from, to Slot, byHost bool, cancelURL, rescheduleURL, videoURL string) (Text, error) {
	who := "You moved your booking with " + host
	if byHost {
		who = "The host moved your booking with " + host
	}
	return guestLinks("Moved: "+title, who+" from "+from.String()+" to:", title, to, cancelURL, rescheduleURL, videoURL)
}

func guestLinks(subject, head, title string, s Slot, cancelURL, rescheduleURL, videoURL string) (Text, error) {
	video, err := linksPart(cancelURL, rescheduleURL, videoURL)
	if err != nil {
		return Text{}, err
	}
	return Text{
		Subject: subject,
		Body: head + "\n\n  " + title + "\n  " + s.String() + "\n\n" + video +
			"Cancel:\n  " + cancelURL + "\n\nMove to another time:\n  " + rescheduleURL + "\n\n" + replyNote + "\n",
	}, nil
}

// linksPart checks the links of a links mail and gives its video part.
func linksPart(cancelURL, rescheduleURL, videoURL string) (string, error) {
	if err := links(cancelURL, rescheduleURL); err != nil {
		return "", err
	}
	if videoURL == "" {
		return "", nil
	}
	if err := links(videoURL); err != nil {
		return "", err
	}
	return "Video room:\n  " + videoURL + "\n\n", nil
}

// NoticeText is the tenant's notice of a new booking: the guest's name,
// address and note, and the tenant's own cancel and move links.
func NoticeText(title, guestName, guestEmail, note string, s Slot, cancelURL, rescheduleURL, videoURL string) (Text, error) {
	return tenantLinks("New booking: "+title, "A new booking on your page "+title+":", guestName, guestEmail, note, s, cancelURL, rescheduleURL, videoURL)
}

// MovedNoticeText tells the tenant that a booking was moved, from when to
// when, and by whom.
func MovedNoticeText(title, guestName, guestEmail, note string, from, to Slot, byHost bool, cancelURL, rescheduleURL, videoURL string) (Text, error) {
	who := "The guest moved a booking on your page " + title
	if byHost {
		who = "You moved a booking on your page " + title + " (the guest is told)"
	}
	return tenantLinks("Booking moved: "+title, who+" from "+from.String()+" to:", guestName, guestEmail, note, to, cancelURL, rescheduleURL, videoURL)
}

func tenantLinks(subject, head, guestName, guestEmail, note string, s Slot, cancelURL, rescheduleURL, videoURL string) (Text, error) {
	video, err := linksPart(cancelURL, rescheduleURL, videoURL)
	if err != nil {
		return Text{}, err
	}
	n := "(no note)"
	if note != "" {
		n = note
	}
	return Text{
		Subject: subject,
		Body: head + "\n\n  " + s.String() + "\n  Guest: " + guestName + " <" + guestEmail + ">\n  Note: " + n + "\n\n" + video +
			"Cancel (the guest is told):\n  " + cancelURL + "\n\nMove to another time (the guest is told):\n  " + rescheduleURL + "\n\n" + replyNote + "\n",
	}, nil
}

// MoveReason is why a move did not happen (design 3.19).
type MoveReason int

// The move failure mails.
const (
	MoveFailed      MoveReason = iota + 1 // the calendar refused: the original time stands
	MoveReply                             // the event is not at the booked time
	MoveUnconfirmed                       // the calendar could not be reached in time
	MoveLate                              // past the notice for moving
	MoveMax                               // the guest's moves are used up
	MoveOld                               // a link of an older mail
	MoveGone                              // the booking no longer exists
)

var moveTexts = map[MoveReason][2]string{
	MoveFailed:      {"Not moved: ", "The booking could not be moved, so the original time stands. To try the same new time again, please wait 10 minutes. Booked time:"},
	MoveReply:       {"Not moved: ", "The booking could not be moved: its calendar entry is not at the booked time. Please reply to this mail. Booked time:"},
	MoveUnconfirmed: {"Move not confirmed yet: ", "The move could not be confirmed yet: the calendar cannot be reached. The booking is at the time below or at the new time; a mail follows once it is clear. If none comes, please reply to this mail. Booked time:"},
	MoveLate:        {"Too late to move: ", "It is too late to move this booking, so it stands:"},
	MoveMax:         {"Not moved: ", "This booking was moved as often as allowed, so it cannot be moved again. It stands:"},
	MoveOld:         {"Old link: ", "The link you used is from an older mail, so nothing was moved. Please use the links in the latest mail about this booking. It stands:"},
	MoveGone:        {"Booking no longer exists: ", "This booking no longer exists, so it was not moved:"},
}

// MoveText is a move failure mail: fixed text, the booked time and the
// page link.
func MoveText(title string, s Slot, r MoveReason, pageURL string) (Text, error) {
	t, ok := moveTexts[r]
	if !ok {
		return Text{}, errors.New("mail: unknown move reason")
	}
	if err := links(pageURL); err != nil {
		return Text{}, err
	}
	return Text{
		Subject: t[0] + title,
		Body:    t[1] + "\n\n  " + title + "\n  " + s.String() + "\n\nThe booking page:\n  " + pageURL + "\n",
	}, nil
}

// ExpiredText answers a confirm link used after its lifetime.
func ExpiredText(title, pageURL string) (Text, error) {
	if err := links(pageURL); err != nil {
		return Text{}, err
	}
	return Text{
		Subject: "Link expired: " + title,
		Body:    "The link you used has expired, so nothing was booked.\n\nTo book, please choose a time again:\n  " + pageURL + "\n",
	}, nil
}

// TakenText tells the guest that the confirmed time was booked by someone
// else in the meantime (design 3.5 step 3).
func TakenText(title string, s Slot, pageURL string) (Text, error) {
	if err := links(pageURL); err != nil {
		return Text{}, err
	}
	return Text{
		Subject: "No longer available: " + title,
		Body:    "The time you confirmed is no longer available, so nothing was booked:\n\n  " + title + "\n  " + s.String() + "\n\nTo book, please choose another time:\n  " + pageURL + "\n",
	}, nil
}

// FailedText tells the guest that the booking could not be made (the
// calendar could not be written in time, design 3.5 step 3).
func FailedText(title string, s Slot, pageURL string) (Text, error) {
	if err := links(pageURL); err != nil {
		return Text{}, err
	}
	return Text{
		Subject: "Not booked: " + title,
		Body:    "Your booking could not be made, so nothing was booked:\n\n  " + title + "\n  " + s.String() + "\n\nPlease try again later:\n  " + pageURL + "\n",
	}, nil
}

// ReplacedText answers a confirm link of a request that a newer request
// from the same address replaced (design 3.5 step 2).
func ReplacedText(title, pageURL string) (Text, error) {
	if err := links(pageURL); err != nil {
		return Text{}, err
	}
	return Text{
		Subject: "Link replaced: " + title,
		Body:    "The link you used was replaced by a newer request from your address, so nothing was booked with it.\n\nPlease use the link in the newest mail, or choose a time again:\n  " + pageURL + "\n",
	}, nil
}

// CancelText tells the guest that the booking is cancelled (it carries
// the event with METHOD:CANCEL); byHost says the tenant cancelled it.
func CancelText(title, host string, s Slot, byHost bool, pageURL string) (Text, error) {
	if err := links(pageURL); err != nil {
		return Text{}, err
	}
	who := "You cancelled your booking with " + host + ":"
	if byHost {
		who = "The host cancelled your booking with " + host + ":"
	}
	return Text{
		Subject: "Cancelled: " + title,
		Body:    who + "\n\n  " + title + "\n  " + s.String() + "\n\nTo book another time:\n  " + pageURL + "\n",
	}, nil
}

// CancelNoticeText tells the tenant that a booking was cancelled, and by
// whom.
func CancelNoticeText(title, guestName, guestEmail string, s Slot, byHost bool) (Text, error) {
	who := "The guest cancelled a booking on your page " + title + ":"
	if byHost {
		who = "You cancelled a booking on your page " + title + " (the guest is told):"
	}
	return Text{
		Subject: "Booking cancelled: " + title,
		Body:    who + "\n\n  " + s.String() + "\n  Guest: " + guestName + " <" + guestEmail + ">\n",
	}, nil
}

// GoneNoticeText tells the tenant that a booking's event is gone from the
// bookings collection, so the booking was cancelled and the guest was not
// told (design 3.5 step 1).
func GoneNoticeText(title, guestName, guestEmail string, s Slot) (Text, error) {
	return Text{
		Subject: "Booking removed: " + title,
		Body: "The event of this booking on your page " + title + " was removed from the calendar, so the booking is cancelled:\n\n  " +
			s.String() + "\n  Guest: " + guestName + " <" + guestEmail + ">\n\nThe guest was not told. To tell them, write to them yourself.\n",
	}, nil
}

// CancelFailedText tells whoever cancelled that the cancel could not be
// made in time (design 3.12): the booking stands, the link still works.
func CancelFailedText(title string, s Slot, cancelURL string) (Text, error) {
	if err := links(cancelURL); err != nil {
		return Text{}, err
	}
	return Text{
		Subject: "Not cancelled: " + title,
		Body: "The booking could not be cancelled, so it still stands:\n\n  " + title + "\n  " + s.String() +
			"\n\nPlease try again, or reply to this mail:\n  " + cancelURL + "\n",
	}, nil
}

// EventText is the summary and description of a booking event (design 3.5
// step 4): the summary is the page title only, the guest's data is in the
// description (the iCalendar writer escapes it).
func EventText(title, guestName, guestEmail, note string) (summary, description string) {
	n := "(no note)"
	if note != "" {
		n = note
	}
	return title, "Guest: " + guestName + " <" + guestEmail + ">\nNote: " + n + "\n\n" + replyNote
}
