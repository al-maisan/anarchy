// SPDX-License-Identifier: AGPL-3.0-or-later

package keys

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"

	"github.com/al-maisan/anarchy/internal/fields"
)

// NoMail holds the never-mail key: a credential of its own, not derived
// from the master keys and not rotated with them (design 3.3, 3.13). It has
// four uses, each HMAC-SHA256(key, purpose || 0x00 || input) with its own
// purpose string, so the four never give the same value for one input.
type NoMail struct{ key []byte }

// The four purposes of the never-mail key.
const (
	purposeToken     = "nomail-token"
	purposeList      = "nomail-list"
	purposeLabel     = "label"
	purposeAddrCount = "addr-count"
)

// NewNoMail checks the key size.
func NewNoMail(key []byte) (*NoMail, error) {
	if len(key) != KeySize {
		return nil, errors.New("never-mail key has the wrong size")
	}
	return &NoMail{key: append([]byte(nil), key...)}, nil
}

func (n *NoMail) sum(purpose, input string) []byte {
	h := hmac.New(sha256.New, n.key)
	h.Write([]byte(purpose))
	h.Write([]byte{0})
	h.Write([]byte(input))
	return h.Sum(nil)
}

// ListHash is the entry of addr on the "never mail me again" list. The
// address is normalised here (fields.AddressKey), so every spelling of it
// gives the same entry: entries are kept for ever.
func (n *NoMail) ListHash(addr string) string {
	return hex.EncodeToString(n.sum(purposeList, fields.AddressKey(addr)))
}

// Token is the "never mail me again" link token of addr: "<list hash>.<MAC>"
// (design 3.18). It holds no request ID, so it works after the request is
// gone; core adds the verified list hash to the list without knowing addr.
func (n *NoMail) Token(addr string) string {
	h := n.ListHash(addr)
	return h + "." + b64.EncodeToString(n.sum(purposeToken, h))
}

// NoMailTokenForm reports whether t has the form of a never-mail token:
// 64 lower-case hex digits, a dot, 43 base64url characters. It checks no
// MAC (anarchy-api has no key), only the form (design 3.4).
func NoMailTokenForm(t string) bool {
	h, m, ok := strings.Cut(t, ".")
	if !ok || len(h) != 2*sha256.Size || strings.ToLower(h) != h {
		return false
	}
	if _, err := hex.DecodeString(h); err != nil {
		return false
	}
	// Exactly 43 base64url characters: the decoder skips CR and LF even in
	// strict mode, so without this a token could be spelt many ways.
	if !macRe.MatchString(m) {
		return false
	}
	b, err := b64.Strict().DecodeString(m)
	return err == nil && len(b) == sha256.Size
}

var macRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// VerifyToken returns the list hash of a valid never-mail token.
func (n *NoMail) VerifyToken(t string) (string, bool) {
	if !NoMailTokenForm(t) {
		return "", false
	}
	h, m, _ := strings.Cut(t, ".")
	got, _ := b64.Strict().DecodeString(m) // NoMailTokenForm decoded it already
	if !hmac.Equal(got, n.sum(purposeToken, h)) {
		return "", false
	}
	return h, true
}

// Label is the opaque name of a tenant in the status file, alerts and the
// summary: "t-" and 8 hex digits (design 3.14).
func (n *NoMail) Label(tenant string) string {
	return "t-" + hex.EncodeToString(n.sum(purposeLabel, tenant))[:8]
}

// AddrCountKey is the key of addr in the service-wide per-address counter
// (design 3.18); the address is normalised like for ListHash.
func (n *NoMail) AddrCountKey(addr string) string {
	return hex.EncodeToString(n.sum(purposeAddrCount, fields.AddressKey(addr)))
}
