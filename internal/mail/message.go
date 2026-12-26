// SPDX-License-Identifier: AGPL-3.0-or-later

// Package mail writes anarchy's mails (design 3.12: multipart/alternative,
// a text/plain part of fixed strings and, for invites, a text/calendar part)
// and sends them to the relay over verified TLS. It decides nothing about
// when to send; that is the send phase of a core run.
package mail

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"mime/quotedprintable"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/al-maisan/anarchy/internal/fields"
)

// Message is one mail before it is written.
type Message struct {
	FromName, From string // display name (the tenant) and the sender address
	To             string
	ReplyTo        string // "" = none
	Subject        string
	Text           string // the text/plain part
	Calendar       string // a VCALENDAR with METHOD, or "" for a plain mail
	Method         string // REQUEST or CANCEL when Calendar is set
	IDDomain       string // the configured Message-ID domain, never the host name
	Date           time.Time
}

// encodeWord encodes a header text as RFC 2047 B encoded-words, always (also
// plain ASCII): then "=?" or any other text in it can never be read as an
// encoded-word or a header of its own. Words hold whole UTF-8 characters
// and stay within 75 characters; they are joined by folding.
func encodeWord(s string) string {
	const prefix, suffix = "=?utf-8?b?", "?="
	max := (75 - len(prefix) - len(suffix)) / 4 * 3 // bytes per word
	var words []string
	for len(s) > 0 {
		cut := len(s)
		if cut > max {
			cut = max
			for cut > 0 && (s[cut]&0xC0) == 0x80 {
				cut--
			}
			if cut == 0 { // no character start found (invalid UTF-8): move on anyway
				cut = max
			}
		}
		words = append(words, prefix+base64.StdEncoding.EncodeToString([]byte(s[:cut]))+suffix)
		s = s[cut:]
	}
	if len(words) == 0 {
		return prefix + suffix
	}
	return strings.Join(words, "\r\n ")
}

// address writes "encoded name <addr>" after checking addr.
func address(name, addr string) (string, error) {
	if err := fields.Address(addr); err != nil {
		return "", err
	}
	if name == "" {
		return "<" + addr + ">", nil
	}
	return encodeWord(name) + " <" + addr + ">", nil
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// MessageID makes a Message-ID with the configured domain only: a library
// default once put the host name there, and the relay copied it into
// another header (design 3.12).
func MessageID(domain string) (string, error) {
	if err := fields.Hostname(domain); err != nil {
		return "", fmt.Errorf("message-id domain: %w", err)
	}
	t, err := randomToken(16)
	if err != nil {
		return "", err
	}
	return "<" + t + "@" + domain + ">", nil
}

// Bytes writes the mail. Every header value comes from a checked address,
// a generated value or an encoded-word, so no input can add a header.
func (m *Message) Bytes() ([]byte, string, error) {
	for _, s := range []string{m.FromName, m.Subject, m.Text, m.Calendar} {
		if !utf8.ValidString(s) {
			return nil, "", errors.New("mail: text is not valid UTF-8")
		}
	}
	from, err := address(m.FromName, m.From)
	if err != nil {
		return nil, "", fmt.Errorf("from: %w", err)
	}
	to, err := address("", m.To)
	if err != nil {
		return nil, "", fmt.Errorf("to: %w", err)
	}
	id, err := MessageID(m.IDDomain)
	if err != nil {
		return nil, "", err
	}
	boundary, err := randomToken(16)
	if err != nil {
		return nil, "", err
	}
	if (m.Calendar != "") != (m.Method == "REQUEST" || m.Method == "CANCEL") {
		return nil, "", errors.New("calendar part and method do not fit")
	}
	var b bytes.Buffer
	h := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	h("From", from)
	h("To", to)
	if m.ReplyTo != "" {
		rt, err := address("", m.ReplyTo)
		if err != nil {
			return nil, "", fmt.Errorf("reply-to: %w", err)
		}
		h("Reply-To", rt)
	}
	h("Subject", encodeWord(m.Subject))
	h("Date", m.Date.UTC().Format(time.RFC1123Z))
	h("Message-ID", id)
	h("MIME-Version", "1.0")
	h("Auto-Submitted", "auto-generated")
	h("Content-Type", `multipart/alternative; boundary="`+boundary+`"`)
	b.WriteString("\r\n")

	b.WriteString("--" + boundary + "\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
	qp := quotedprintable.NewWriter(&b)
	if _, err := qp.Write([]byte(strings.ReplaceAll(strings.ReplaceAll(m.Text, "\r\n", "\n"), "\n", "\r\n"))); err != nil {
		return nil, "", fmt.Errorf("text: %w", err)
	}
	if err := qp.Close(); err != nil {
		return nil, "", fmt.Errorf("text: %w", err)
	}
	b.WriteString("\r\n")
	if m.Calendar != "" {
		b.WriteString("--" + boundary + "\r\n")
		b.WriteString("Content-Type: text/calendar; charset=utf-8; method=" + m.Method + "\r\nContent-Transfer-Encoding: base64\r\n\r\n")
		enc := base64.StdEncoding.EncodeToString([]byte(m.Calendar))
		for len(enc) > 76 {
			b.WriteString(enc[:76] + "\r\n")
			enc = enc[76:]
		}
		b.WriteString(enc + "\r\n")
	}
	b.WriteString("--" + boundary + "--\r\n")
	return b.Bytes(), id, nil
}
