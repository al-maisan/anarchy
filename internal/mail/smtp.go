// SPDX-License-Identifier: AGPL-3.0-or-later

package mail

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"strconv"
	"time"

	"github.com/al-maisan/anarchy/internal/fields"
)

// Deadlines and caps of one send (design 3.12).
const (
	ConnectTimeout = 5 * time.Second
	SendTimeout    = 10 * time.Second // the whole exchange
	maxReplyBytes  = 64 << 10         // all the relay may say in one session
	maxMessage     = 512 << 10
)

// Outcome of one send (design 3.16).
type Outcome int

const (
	// Accepted: the relay took the mail (it counts against the budgets).
	Accepted Outcome = iota
	// Unknown: the body was sent but no answer came (a time-out or a lost
	// connection). It counts against the budgets and is sent again later:
	// mails are at-least-once.
	Unknown
	// Retry: refused before the body was sent (no connection, TLS failure,
	// a 4xx, a 5xx to the greeting, EHLO, STARTTLS, AUTH, MAIL FROM or
	// DATA). It does not count and is tried again.
	Retry
	// Failed: a 5xx to RCPT TO or to the end of DATA: that mail is refused.
	// It stops and the operator is alerted; for a confirm mail the request
	// ends (design 3.13). A 5xx earlier in the session is Retry.
	Failed
	// Deferred: a 4xx to RCPT TO or to the end of DATA: the relay works but
	// puts off this one mail. Not counted; tried again in the next run, and
	// the other mails go on (a Retry ends the send phase).
	Deferred
)

// Counts reports whether an outcome counts against the mail budgets.
func (o Outcome) Counts() bool { return o == Accepted || o == Unknown }

func (o Outcome) String() string {
	return [...]string{"accepted", "unknown", "retry", "failed", "deferred"}[o]
}

// MaxBackoff is the longest back-off. A back-off that ends later than
// this from now (the clock was set back, design 3.13) ends now.
const MaxBackoff = 30 * time.Minute

// Backoff is the wait before trying a mail again after its n-th unknown
// outcome (n >= 1): 1, 2, 4 … minutes, at most 30 (design 3.16). The test
// mail while "SMTP down" is on backs off the same way.
func Backoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	if n > 6 {
		return MaxBackoff
	}
	return min(time.Duration(1<<(n-1))*time.Minute, MaxBackoff)
}

// Waiting reports whether a back-off that ends at nextMS still runs at
// now: never longer than MaxBackoff from now.
func Waiting(now time.Time, nextMS int64) bool {
	n := now.UnixMilli()
	return n < nextMS && nextMS-n <= MaxBackoff.Milliseconds()
}

// Relay is the configured SMTP relay.
type Relay struct {
	Host     string // name the certificate is checked against
	Port     int
	Implicit bool // TLS from the start; else STARTTLS, which is required
	User     string
	Password string
	HeloName string         // sent in EHLO: the Message-ID domain, never the host name
	RootCAs  *x509.CertPool // nil = the system roots (tests set their own)
	dial     func(ctx context.Context, network, addr string) (net.Conn, error)
}

// capConn ends the session when the relay says more than maxReplyBytes in
// all, so a hostile relay cannot make the client read without end.
type capConn struct {
	net.Conn
	left int
}

func (c *capConn) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, errors.New("smtp: relay reply too large")
	}
	if len(p) > c.left {
		p = p[:c.left]
	}
	n, err := c.Conn.Read(p)
	c.left -= n
	return n, err
}

// Stages of a session, for classify.
const (
	stageSession = iota // greeting, EHLO, STARTTLS, AUTH, MAIL FROM, DATA
	stageRcpt           // RCPT TO: the relay refuses this recipient
	stageBody           // the body was written: the end of DATA decides
)

// classify maps an error to an outcome. Only a 5xx to RCPT TO or to the
// end of DATA refuses that mail (Failed); a 5xx earlier in the session is
// a fault of the relay or of our config, not of the mail: Retry, and the
// "SMTP down" alert fires on it (design 3.13). A 4xx to RCPT TO or to the
// end of DATA puts off that mail only (Deferred); earlier it is Retry. With
// the body written, a lost answer is Unknown.
func classify(err error, stage int) Outcome {
	if tp, ok := errors.AsType[*textproto.Error](err); ok {
		switch {
		case tp.Code >= 500 && stage != stageSession:
			return Failed
		case tp.Code >= 400 && stage != stageSession:
			return Deferred
		case tp.Code >= 400:
			return Retry
		}
	}
	if stage == stageBody {
		return Unknown
	}
	return Retry
}

// errSender marks a refusal of MAIL FROM: one tenant's sender address.
var errSender = errors.New("sender")

// RelayRefused reports whether a send (its outcome and error) was a 5xx
// answer of the relay to the session itself (greeting, EHLO, STARTTLS,
// AUTH, DATA): the relay or the service's config is at fault, and "SMTP
// down" is on at once (design 3.14). A 5xx to MAIL FROM is about one
// tenant's sender, and one to RCPT TO or to the end of DATA (Failed) about
// one mail: neither.
func RelayRefused(out Outcome, err error) bool {
	tp, ok := errors.AsType[*textproto.Error](err)
	return out == Retry && ok && tp.Code >= 500 && !errors.Is(err, errSender)
}

// Send delivers one message to one recipient. TLS 1.2 or newer with a
// verified certificate and host name, always; a relay without STARTTLS
// (in STARTTLS mode) fails the session; no plaintext login. The error is
// for the log and the alert kinds; it never holds the message.
func (r *Relay) Send(ctx context.Context, from, to string, msg []byte) (Outcome, error) {
	if len(msg) > maxMessage {
		return Failed, errors.New("smtp: message too large")
	}
	if fields.Hostname(r.HeloName) != nil || r.Host == "" || r.Port < 1 || r.Port > 65535 {
		return Failed, errors.New("smtp: relay not configured")
	}
	// The envelope addresses go into SMTP commands: checked again here.
	if fields.Address(from) != nil || fields.Address(to) != nil {
		return Failed, errors.New("smtp: bad envelope address")
	}
	tlsConf := &tls.Config{ServerName: r.Host, MinVersion: tls.VersionTLS12, RootCAs: r.RootCAs}
	dial := r.dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: ConnectTimeout}).DialContext
	}
	ctx, cancel := context.WithTimeout(ctx, SendTimeout)
	defer cancel()
	raw, err := dial(ctx, "tcp", net.JoinHostPort(r.Host, strconv.Itoa(r.Port)))
	if err != nil {
		return Retry, fmt.Errorf("smtp: connect: %w", err)
	}
	// Without the deadline a silent relay could hold the session, and with
	// it the run, for ever: the mail waits for the next run.
	deadline, _ := ctx.Deadline()
	if err := raw.SetDeadline(deadline); err != nil {
		_ = raw.Close() // the session never started; err is returned
		return Retry, fmt.Errorf("smtp: deadline: %w", err)
	}
	var conn net.Conn = &capConn{Conn: raw, left: maxReplyBytes}
	if r.Implicit {
		tc := tls.Client(conn, tlsConf)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = raw.Close() // the session failed; err is returned
			return Retry, fmt.Errorf("smtp: tls: %w", err)
		}
		conn = tc
	}
	c, err := smtp.NewClient(conn, r.Host)
	if err != nil {
		_ = raw.Close() // the session failed; err is returned
		return classify(err, stageSession), fmt.Errorf("smtp: greeting: %w", err)
	}
	defer c.Close()
	if err := c.Hello(r.HeloName); err != nil {
		return classify(err, stageSession), fmt.Errorf("smtp: ehlo: %w", err)
	}
	if !r.Implicit {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return Retry, errors.New("smtp: relay offers no STARTTLS; no plaintext fallback")
		}
		if err := c.StartTLS(tlsConf); err != nil {
			return classify(err, stageSession), fmt.Errorf("smtp: starttls: %w", err)
		}
	}
	if st, ok := c.TLSConnectionState(); !ok || st.Version < tls.VersionTLS12 {
		return Retry, errors.New("smtp: no TLS 1.2 session")
	}
	if r.User != "" {
		if err := c.Auth(smtp.PlainAuth("", r.User, r.Password, r.Host)); err != nil {
			return classify(err, stageSession), fmt.Errorf("smtp: auth: %w", err)
		}
	}
	if err := c.Mail(from); err != nil {
		return classify(err, stageSession), fmt.Errorf("smtp: mail from: %w: %w", errSender, err)
	}
	if err := c.Rcpt(to); err != nil {
		return classify(err, stageRcpt), fmt.Errorf("smtp: rcpt to: %w", err)
	}
	w, err := c.Data()
	if err != nil {
		return classify(err, stageSession), fmt.Errorf("smtp: data: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return classify(err, stageBody), fmt.Errorf("smtp: body: %w", err)
	}
	// The relay's answer to the final dot decides; if it never comes, the
	// outcome is unknown (the mail may have been taken).
	if err := w.Close(); err != nil {
		return classify(err, stageBody), fmt.Errorf("smtp: end of data: %w", err)
	}
	_ = c.Quit() // the relay took the mail: a lost goodbye changes nothing
	return Accepted, nil
}
