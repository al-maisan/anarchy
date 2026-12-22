// SPDX-License-Identifier: AGPL-3.0-or-later

package keys

import (
	"crypto/hmac"
	"errors"
	"strconv"
	"strings"
	"time"
)

// MarkFields are what core's mark on a booking event covers (design 3.21):
// with the mark, `anarchy rebuild` takes only events core wrote itself, and
// a tenant's login cannot forge or change one that it accepts.
type MarkFields struct {
	ID              string
	Email           string // the guest's address: bare (no "mailto:"), byte for byte as in the request state
	Start, End      time.Time
	Sequence        uint64
	Generation      uint64
	RescheduleCount uint64
	Name            string // the guest's name
	VideoURL        string // "" when the tenant has no video rooms
	Organizer       string // the stored ORGANIZER address, bare and as stored, like Email
	Note            string // as kept in the request state (before iCalendar escaping)
}

func (f MarkFields) mac(tenantKey []byte) ([]byte, error) {
	if !ValidRequestID(f.ID) {
		return nil, errors.New("mark: not a request ID")
	}
	t := func(x time.Time) string { return x.UTC().Format("20060102T150405Z") }
	return mac(tenantKey, "event", f.ID, f.Email, t(f.Start), t(f.End),
		f.Sequence, f.Generation, f.RescheduleCount, f.Name, f.VideoURL, f.Organizer, f.Note), nil
}

// Mark returns "<epoch>.<base64url MAC>" for an event, made with the tenant
// key of that epoch: MAC = HMAC-SHA256(tenant key, enc("event", ID, email,
// start, end, sequence, generation, reschedule count, name, video URL,
// organizer, note)), with enc of the package comment and times written as
// UTC "20060102T150405Z".
func Mark(tenantKey []byte, epoch int, f MarkFields) (string, error) {
	if epoch < 1 {
		return "", errors.New("mark: bad epoch")
	}
	m, err := f.mac(tenantKey)
	if err != nil {
		return "", err
	}
	return strconv.Itoa(epoch) + "." + b64.EncodeToString(m), nil
}

// MarkEpoch reads the epoch of a mark, so the caller can find that epoch's
// tenant key; it checks the form only.
func MarkEpoch(mark string) (int, bool) {
	e, m, ok := strings.Cut(mark, ".")
	n, err := strconv.Atoi(e)
	if !ok || err != nil || n < 1 || strconv.Itoa(n) != e || !macRe.MatchString(m) {
		return 0, false
	}
	return n, true
}

// VerifyMark reports whether mark fits the fields under the tenant key of
// its epoch (constant-time compare).
func VerifyMark(tenantKey []byte, mark string, f MarkFields) bool {
	if _, ok := MarkEpoch(mark); !ok {
		return false
	}
	got, err := b64.Strict().DecodeString(mark[strings.IndexByte(mark, '.')+1:])
	if err != nil {
		return false
	}
	want, err := f.mac(tenantKey)
	return err == nil && hmac.Equal(got, want)
}
