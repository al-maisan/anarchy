// SPDX-License-Identifier: AGPL-3.0-or-later

package coreapp

import (
	"fmt"
	"io"
	"time"

	"github.com/al-maisan/anarchy/internal/mail"
)

// smtpState is "SMTP down" (design 3.14, 3.16), kept in run.json: core is
// a oneshot, so the count and the test mail's back-off must survive runs.
type smtpState struct {
	Fails  int   `json:"fails,omitempty"`   // sends in a row the relay failed (no answer, refused session)
	Down   bool  `json:"down,omitempty"`    // "SMTP down" is on: one test mail per run
	Tries  int   `json:"tries,omitempty"`   // test mails that failed since it went on
	NextMS int64 `json:"next_ms,omitempty"` // no test mail before this
}

func (s smtpState) valid() bool { return s.Fails >= 0 && s.Tries >= 0 && s.NextMS >= 0 }

// watch is the relay's watch of one send phase (booking.Watch).
//
// Counted against the relay, in a row: a send with no answer after the
// body (Unknown) and a refused session (Retry: no connection, TLS, a 4xx
// or 5xx before RCPT TO); after `after` of them, or at once on a 5xx to
// the session itself (not to MAIL FROM: one tenant's sender), "SMTP down"
// goes on. An answer about one mail (a 4xx or 5xx to RCPT TO or to the end
// of DATA) changes nothing, also while it is on: the relay works, and a
// guest's address must neither turn it on nor keep it on. While it is on,
// one test mail goes out per run (the next due mail), after a back-off of
// 1, 2, 4 … at most 30 minutes after each failed one; the rest waits. A
// mail accepted turns it off.
type watch struct {
	st      *smtpState
	after   int
	changed bool
	log     io.Writer
}

// Blocked: "SMTP down" is on and the test mail's back-off runs. Each
// failed test mail (and the switch on) sets the back-off, so at most one
// test mail goes out per run.
func (w *watch) Blocked(now time.Time) bool {
	return w.st.Down && mail.Waiting(now, w.st.NextMS)
}

func (w *watch) Record(out mail.Outcome, err error, now time.Time) {
	if out == mail.Deferred || out == mail.Failed {
		return // a working relay's answer about one mail: guests can cause it
	}
	w.changed = true
	if w.st.Down {
		if out == mail.Accepted {
			*w.st = smtpState{}
			fmt.Fprintf(w.log, "anarchy core: smtp down: over, a mail was accepted\n")
			return
		}
		w.st.Tries++
		w.st.NextMS = now.Add(mail.Backoff(w.st.Tries)).UnixMilli()
		return
	}
	switch out {
	case mail.Accepted:
		w.st.Fails = 0
	case mail.Unknown, mail.Retry:
		w.st.Fails++
		if w.st.Fails >= w.after || mail.RelayRefused(out, err) {
			w.st.Down, w.st.Tries, w.st.NextMS = true, 1, now.Add(mail.Backoff(1)).UnixMilli()
			fmt.Fprintf(w.log, "anarchy core: alert smtp_down: the relay failed %d sends in a row or refused the session; one test mail per run until a mail is accepted\n", w.st.Fails)
		}
	}
}
