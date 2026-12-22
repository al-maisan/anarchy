// SPDX-License-Identifier: AGPL-3.0-or-later

// Package keys derives the per-tenant keys, the link tokens and the video
// room names (design 3.3, 3.12, 3.19). The formats are fixed: links already
// sent and rooms already booked depend on them. Test vectors are in
// testdata/vectors.json.
//
// Encoding of every MAC input (design 3.12): the fields in the order given
// at each function; a variable-length field (a string) is its length as a
// 4-byte big-endian unsigned integer followed by its bytes; a number (the
// generation) is 8 bytes big-endian, without a length.
//
//	tenant key  = HMAC-SHA256(master key of the epoch, "token", name)
//	token MAC   = HMAC-SHA256(tenant key, request ID, purpose)
//	              (reschedule purposes: request ID, purpose, generation)
//	room        = HMAC-SHA256(tenant key, request ID, "video")
//
// The never-mail key has its own form, HMAC(key, purpose || 0x00 || input),
// see nomail.go.
package keys

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// KeySize is the size of a master key and of the never-mail key.
const KeySize = 32

// Purpose says what a token may do.
type Purpose string

// The token purposes. The host purposes are for the links in the tenant's
// notice mail (design 3.19).
const (
	Confirm        Purpose = "confirm"
	Cancel         Purpose = "cancel"
	Reschedule     Purpose = "reschedule"
	HostReschedule Purpose = "host-reschedule"
	HostCancel     Purpose = "host-cancel"
)

// hasGeneration reports whether tokens of p are bound to the generation of
// the booking (only the reschedule links are, design 3.19).
func (p Purpose) hasGeneration() bool { return p == Reschedule || p == HostReschedule }

func (p Purpose) valid() bool {
	switch p {
	case Confirm, Cancel, Reschedule, HostReschedule, HostCancel:
		return true
	}
	return false
}

// field is one MAC input field: a string (length-prefixed) or a number.
type field = any

// Encode encodes fields as described in the package comment.
func Encode(fs ...field) []byte {
	var b []byte
	for _, f := range fs {
		switch v := f.(type) {
		case string:
			b = binary.BigEndian.AppendUint32(b, uint32(len(v)))
			b = append(b, v...)
		case uint64:
			b = binary.BigEndian.AppendUint64(b, v)
		default:
			panic(fmt.Sprintf("keys: field of type %T", f))
		}
	}
	return b
}

func mac(key []byte, fs ...field) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(Encode(fs...))
	return h.Sum(nil)
}

// Masters are the master keys by epoch (design 3.3, 3.13).
type Masters map[int][]byte

var nameRe = regexp.MustCompile(`^[a-z0-9-]{3,30}$`)

// TenantKey derives the key of a tenant under the master key of epoch. An
// unknown epoch (retired, or never made) is an error, so links of that
// epoch no longer verify.
func (m Masters) TenantKey(epoch int, name string) ([]byte, error) {
	k, ok := m[epoch]
	if !ok {
		return nil, fmt.Errorf("no master key of epoch %d", epoch)
	}
	if len(k) != KeySize {
		return nil, errors.New("master key has the wrong size")
	}
	if !nameRe.MatchString(name) {
		return nil, errors.New("not a tenant name")
	}
	return mac(k, "token", name), nil
}

var idRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// NewRequestID returns a new request ID: a random UUID (version 4, 122
// random bits from crypto/rand) in lower case, the form the API checks.
func NewRequestID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// ValidRequestID reports whether id has the form of a request ID.
func ValidRequestID(id string) bool { return idRe.MatchString(id) }

var b64 = base64.RawURLEncoding

// Token returns the link token "<request ID>.<base64url MAC>" for purpose.
// gen is the booking's generation for the reschedule purposes and must be
// 0 for the others.
func Token(tenantKey []byte, id string, p Purpose, gen uint64) (string, error) {
	m, err := tokenMAC(tenantKey, id, p, gen)
	if err != nil {
		return "", err
	}
	return id + "." + b64.EncodeToString(m), nil
}

func tokenMAC(tenantKey []byte, id string, p Purpose, gen uint64) ([]byte, error) {
	switch {
	case !p.valid():
		return nil, fmt.Errorf("unknown purpose %q", p)
	case !ValidRequestID(id):
		return nil, errors.New("not a request ID")
	case !p.hasGeneration() && gen != 0:
		return nil, fmt.Errorf("purpose %s has no generation", p)
	case p.hasGeneration():
		return mac(tenantKey, id, string(p), gen), nil
	}
	return mac(tenantKey, id, string(p)), nil
}

// tokenLen is the length of a token: a request ID, a dot and the 43
// characters of a base64url SHA-256 MAC.
const tokenLen = 36 + 1 + 43

// ParseToken splits a token into its request ID and MAC, checking only the
// form (what the API may check, design 3.4). The ID is needed to find the
// request state, which holds the epoch and the generation to verify with.
func ParseToken(t string) (id string, macBytes []byte, ok bool) {
	if len(t) != tokenLen || t[36] != '.' || !ValidRequestID(t[:36]) {
		return "", nil, false
	}
	m, err := b64.Strict().DecodeString(t[37:])
	if err != nil || len(m) != sha256.Size {
		return "", nil, false
	}
	return t[:36], m, true
}

// Verify reports whether t is a token of purpose p (and generation gen)
// under tenantKey, and returns its request ID. The compare is constant-time.
func Verify(tenantKey []byte, t string, p Purpose, gen uint64) (string, bool) {
	id, got, ok := ParseToken(t)
	if !ok {
		return "", false
	}
	want, err := tokenMAC(tenantKey, id, p, gen)
	if err != nil || !hmac.Equal(got, want) {
		return "", false
	}
	return id, true
}

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// RoomLen is the length of a room name: 26 base32 characters, 130 bits.
const RoomLen = 26

// Room returns the video room name of a request: 26 characters of
// [a-z2-7] (design 3.3). The caller builds the URL from the template once,
// at booking, and stores it.
func Room(tenantKey []byte, id string) (string, error) {
	if !ValidRequestID(id) {
		return "", errors.New("not a request ID")
	}
	return strings.ToLower(b32.EncodeToString(mac(tenantKey, id, "video")))[:RoomLen], nil
}
