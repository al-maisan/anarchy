// SPDX-License-Identifier: AGPL-3.0-or-later

// Package syncapi is the only hand-over between anarchy-core and
// anarchy-api (design 3.9): core pulls inbox entries and pushes public data;
// the api never opens a connection. Every call is authenticated with an
// HMAC over the request and a strictly increasing counter.
//
// Authentication: each call carries X-Sync-Counter (decimal, >= 1),
// X-Sync-Time (core's clock, decimal milliseconds) and X-Sync-MAC =
// base64url(HMAC-SHA256(sync_key, keys.Encode(method, request URI,
// counter, time, body))). The api checks the MAC first (constant-time),
// then that the counter is higher than the last one it accepted; it never
// compares times with its own clock.
package syncapi

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"unicode/utf8"

	"github.com/al-maisan/anarchy/internal/fields"
	"github.com/al-maisan/anarchy/internal/keys"
	"github.com/al-maisan/anarchy/internal/request"
)

// Format is the version of the sync format.
const Format = "1"

// Header names of the authentication.
const (
	HeaderCounter = "X-Sync-Counter"
	HeaderTime    = "X-Sync-Time"
	HeaderMAC     = "X-Sync-MAC"
)

// Size caps (design 3.4, 3.9; known IDs per the decision on #9).
const (
	MaxEntry      = 18 << 10  // one inbox entry
	MaxEntries    = 100       // entries per pull
	MaxPublic     = 64 << 10  // a tenant's public data (slots and public config)
	MaxLimits     = 4 << 10   // a tenant's api limits
	MaxKnownIDs   = 2000      // known request IDs per tenant (= the largest state quota)
	MaxTenants    = 100       // tenants per instance
	maxAckHashes  = 1000      // hashes per ack
	maxBodyTenant = 160 << 10 // PUT /sync/public with one tenant's data
	maxBodySmall  = 64 << 10  // other request bodies
	maxInbox      = MaxEntries*(MaxEntry*2+16) + 1024
	maxSmallResp  = 16 << 10
)

var b64 = base64.RawURLEncoding

// Sign returns the MAC header value of a sync call.
func Sign(key []byte, method, requestURI string, counter, timeMS uint64, body []byte) string {
	h := hmac.New(sha256.New, key)
	h.Write(keys.Encode(method, requestURI, counter, timeMS, string(body)))
	return b64.EncodeToString(h.Sum(nil))
}

func verify(key []byte, method, requestURI string, counter, timeMS uint64, body []byte, mac string) bool {
	got, err := b64.Strict().DecodeString(mac)
	if err != nil || len(got) != sha256.Size {
		return false
	}
	want, _ := b64.Strict().DecodeString(Sign(key, method, requestURI, counter, timeMS, body)) // Sign's own output always decodes
	return hmac.Equal(got, want)
}

var decimalRe = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)

// parseDecimal reads a positive decimal without sign or leading zeros.
func parseDecimal(s string) (uint64, bool) {
	if !decimalRe.MatchString(s) {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil
}

// Hash is the identity of an inbox entry: the SHA-256 of its bytes. Core
// never uses a name chosen by the api (design 3.9).
func Hash(entry []byte) string {
	h := sha256.Sum256(entry)
	return hex.EncodeToString(h[:])
}

var hashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Entry types.
const (
	TypeBook       = "book"
	TypeConfirm    = "confirm"
	TypeCancel     = "cancel"
	TypeReschedule = "reschedule"
	TypeNoMail     = "nomail"
)

// Entry is one inbox entry: what a guest sent, after the api's checks. Core
// checks it again with the same rules; it trusts nothing in it.
type Entry struct {
	Type, Tenant, Nonce         string
	ID, Slot, Name, Email, Note string // book (Slot also for reschedule)
	Token                       string // confirm, cancel, reschedule, nomail
}

var (
	tenantRe = regexp.MustCompile(`^[a-z0-9-]{3,30}$`)
	nonceRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
)

// NewNonce returns a random per-submission nonce (design 3.12): 16 bytes
// from crypto/rand, base64url.
func NewNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return b64.EncodeToString(b[:]), nil
}

// fieldsOf lists the payload fields of each entry type.
var fieldsOf = map[string][]string{
	TypeBook:       {"id", "slot", "name", "email", "note"},
	TypeConfirm:    {"token"},
	TypeCancel:     {"token"},
	TypeReschedule: {"token", "slot"},
	TypeNoMail:     {"token"},
}

// Marshal encodes an entry (the api side). Only the fields of its type are
// written.
func (e *Entry) Marshal() ([]byte, error) {
	f, ok := fieldsOf[e.Type]
	if !ok {
		return nil, errors.New("unknown entry type")
	}
	all := map[string]string{"id": e.ID, "slot": e.Slot, "name": e.Name, "email": e.Email, "note": e.Note, "token": e.Token}
	m := map[string]string{"v": Format, "type": e.Type, "tenant": e.Tenant, "nonce": e.Nonce}
	for _, k := range f {
		m[k] = all[k]
	}
	b, err := json.Marshal(m)
	if err == nil && len(b) > MaxEntry {
		err = errors.New("entry too large")
	}
	return b, err
}

// ErrUnknownFormat: the entry is well-formed JSON of another format
// version (`v`). Core logs it apart from a malformed entry (design 3.5).
var ErrUnknownFormat = errors.New("unknown entry format")

// ParseEntry decodes and checks an entry (the core side): strict JSON (see
// request.Strict), a known format and type, a tenant name, a nonce, and the
// fields of its type under the field rules of design 3.7 and 3.12.
func ParseEntry(b []byte) (*Entry, error) {
	if len(b) > MaxEntry {
		return nil, errors.New("entry too large")
	}
	m, err := request.Strict(b, []string{"v", "type", "tenant", "nonce"}, []string{"id", "slot", "name", "email", "note", "token"})
	if err != nil {
		return nil, err
	}
	if m["v"] != Format {
		return nil, ErrUnknownFormat
	}
	want, ok := fieldsOf[m["type"]]
	if !ok {
		return nil, errors.New("unknown entry type")
	}
	if len(m) != 4+len(want) {
		return nil, errors.New("entry fields do not fit its type")
	}
	for _, k := range want {
		if _, ok := m[k]; !ok {
			return nil, fmt.Errorf("entry has no %s", k)
		}
	}
	e := &Entry{Type: m["type"], Tenant: m["tenant"], Nonce: m["nonce"]}
	if !tenantRe.MatchString(e.Tenant) {
		return nil, errors.New("entry: not a tenant name")
	}
	if !nonceRe.MatchString(e.Nonce) {
		return nil, errors.New("entry: malformed nonce")
	}
	switch e.Type {
	case TypeBook:
		if e.ID, err = request.ID(m["id"]); err == nil {
			if e.Slot, err = request.Slot(m["slot"]); err == nil {
				if e.Name, err = request.Name(m["name"]); err == nil {
					if e.Email, err = request.Email(m["email"]); err == nil {
						e.Note, err = request.Note(m["note"])
					}
				}
			}
		}
	case TypeNoMail:
		e.Token = m["token"]
		if !keys.NoMailTokenForm(e.Token) {
			err = errors.New("entry: malformed token")
		}
	default:
		e.Token = m["token"]
		if _, _, ok := keys.ParseToken(e.Token); !ok {
			err = errors.New("entry: malformed token")
		} else if e.Type == TypeReschedule {
			e.Slot, err = request.Slot(m["slot"])
		}
	}
	if err != nil {
		return nil, err
	}
	return e, nil
}

// InboxResponse is the answer of GET /sync/inbox. Each entry is a string
// that holds the entry's JSON, so core hashes exactly the bytes it got.
type InboxResponse struct {
	V       string   `json:"v"`
	Entries []string `json:"entries"`
}

// Ack is the body of POST /sync/ack.
type Ack struct {
	V      string   `json:"v"`
	Hashes []string `json:"hashes"`
}

// TenantState is one tenant in the summary push.
type TenantState struct {
	Name        string   `json:"name"`
	Paused      []string `json:"paused"`
	GeneratedAt int64    `json:"generated_at"` // core's clock, ms
}

// Public is the body of PUT /sync/public: either the summary sent on
// every run (Kind "summary": the tenant set, pause flags, core's time, the
// public host the api answers for) or
// one tenant's data (Kind "tenant": slots and public config as a bounded
// JSON object, the api-only Limits, the known request IDs).
type Public struct {
	V        string          `json:"v"`
	Kind     string          `json:"kind"`
	CoreTime int64           `json:"core_time,omitempty"`
	Host     string          `json:"host,omitempty"`
	Tenants  []TenantState   `json:"tenants,omitempty"`
	Name     string          `json:"name,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	Limits   json.RawMessage `json:"limits,omitempty"`
	KnownIDs []string        `json:"known_ids,omitempty"`
}

// Rate limits of the public POST routes, per minute (design 3.18, 3.20).
const (
	// GlobalRate is each route's rate for all tenants together, fixed; a
	// tenant's rate for a route is at most this.
	GlobalRate = 100
	// TenantRateSum caps the sum of a tenant's five rates: the solved
	// challenges one tenant's share of the proof-of-work replay cache holds
	// per minute (200 per 5 min), so a busy page gets 429 before that share
	// is full and the page answers 503.
	TenantRateSum = 40
)

// Rates are a tenant's rate limits per POST route, per minute.
type Rates struct {
	Book       int `json:"book"`
	Confirm    int `json:"confirm"`
	Cancel     int `json:"cancel"`
	Reschedule int `json:"reschedule"`
	NoMail     int `json:"nomail"`
}

// Of is the rate of a route (an entry type); 0 for any other name.
func (r Rates) Of(route string) int {
	switch route {
	case TypeBook:
		return r.Book
	case TypeConfirm:
		return r.Confirm
	case TypeCancel:
		return r.Cancel
	case TypeReschedule:
		return r.Reschedule
	case TypeNoMail:
		return r.NoMail
	}
	return 0
}

// Check: each rate 1..GlobalRate, their sum at most TenantRateSum.
func (r Rates) Check() error {
	sum := 0
	for _, n := range []int{r.Book, r.Confirm, r.Cancel, r.Reschedule, r.NoMail} {
		if n < 1 || n > GlobalRate {
			return fmt.Errorf("a rate must be 1..%d per minute", GlobalRate)
		}
		sum += n
	}
	if sum > TenantRateSum {
		return fmt.Errorf("the five rates add up to %d per minute; at most %d", sum, TenantRateSum)
	}
	return nil
}

// headerNameRe is a client IP header name: token characters only.
var headerNameRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// CheckProxy: the client IP header is set exactly when trusted_proxy is
// on, and is a header name.
func CheckProxy(trusted bool, header string) error {
	if trusted != (header != "") {
		return errors.New("client_ip_header: set it exactly when trusted_proxy is true")
	}
	if header != "" && !headerNameRe.MatchString(header) {
		return errors.New("client_ip_header: not a header name")
	}
	return nil
}

// Limits is the api-only part of a tenant's data push (design 3.12); the
// api never serves it.
type Limits struct {
	Rates          Rates  `json:"rates"`
	TrustedProxy   bool   `json:"trusted_proxy"`
	ClientIPHeader string `json:"client_ip_header"`
}

// ParseLimits decodes and checks a tenant's limits: strict JSON, every
// field present, the rules of Rates.Check and CheckProxy.
func ParseLimits(b []byte) (*Limits, error) {
	if len(b) > MaxLimits {
		return nil, errors.New("limits too large")
	}
	var raw struct {
		Rates          *Rates  `json:"rates"`
		TrustedProxy   *bool   `json:"trusted_proxy"`
		ClientIPHeader *string `json:"client_ip_header"`
	}
	if err := decodeStrict(b, &raw); err != nil {
		return nil, fmt.Errorf("limits: %w", err)
	}
	if raw.Rates == nil || raw.TrustedProxy == nil || raw.ClientIPHeader == nil {
		return nil, errors.New("limits: a field is missing")
	}
	l := &Limits{Rates: *raw.Rates, TrustedProxy: *raw.TrustedProxy, ClientIPHeader: *raw.ClientIPHeader}
	if err := l.Rates.Check(); err != nil {
		return nil, fmt.Errorf("limits: %w", err)
	}
	if err := CheckProxy(l.TrustedProxy, l.ClientIPHeader); err != nil {
		return nil, fmt.Errorf("limits: %w", err)
	}
	return l, nil
}

var pauseRe = regexp.MustCompile(`^[a-z_]{1,32}$`)

// movesOn are the pause reasons under which the api still serves slots
// (with new bookings off) and core still applies reschedule entries
// (design 3.18). Every other reason, also one added later, stops both.
var movesOn = map[string]bool{"manual": true, "confirm_budget": true, "bookings_cap": true, "quota": true, "mail_global_confirm": true}

// Moves reports whether a page paused for these reasons still serves its
// slots and takes moves (an empty list: not paused).
func Moves(paused []string) bool {
	for _, r := range paused {
		if !movesOn[r] {
			return false
		}
	}
	return true
}

// check validates a public push (both sides check it).
func (p *Public) check() error {
	if p.V != Format {
		return errors.New("unknown format")
	}
	switch p.Kind {
	case "summary":
		if p.CoreTime <= 0 || p.Name != "" || p.Data != nil || p.Limits != nil || p.KnownIDs != nil {
			return errors.New("summary: wrong fields")
		}
		if fields.Hostname(p.Host) != nil {
			return errors.New("summary: bad host")
		}
		if len(p.Tenants) > MaxTenants {
			return errors.New("summary: too many tenants")
		}
		seen := map[string]bool{}
		for _, t := range p.Tenants {
			if !tenantRe.MatchString(t.Name) || seen[t.Name] || t.GeneratedAt < 0 || len(t.Paused) > 16 {
				return errors.New("summary: bad tenant")
			}
			seen[t.Name] = true
			for _, r := range t.Paused {
				if !pauseRe.MatchString(r) {
					return errors.New("summary: bad pause reason")
				}
			}
		}
	case "tenant":
		if p.CoreTime != 0 || p.Tenants != nil || p.Host != "" || !tenantRe.MatchString(p.Name) {
			return errors.New("tenant: wrong fields")
		}
		if !jsonObject(p.Data, MaxPublic) {
			return errors.New("tenant: data not a bounded JSON object")
		}
		if _, err := ParseLimits(p.Limits); err != nil {
			return fmt.Errorf("tenant: %w", err)
		}
		if len(p.KnownIDs) > MaxKnownIDs {
			return errors.New("tenant: too many known IDs")
		}
		for _, id := range p.KnownIDs {
			if !keys.ValidRequestID(id) {
				return errors.New("tenant: bad known ID")
			}
		}
	default:
		return errors.New("unknown kind")
	}
	return nil
}

func jsonObject(b json.RawMessage, max int) bool {
	return len(b) >= 2 && len(b) <= max && b[0] == '{' && json.Valid(b)
}

// SummaryReply is the answer to a summary push: the tenants whose data
// the api does not hold (after an api restart: all), so core pushes their
// data in the same run (design 3.9).
type SummaryReply struct {
	V      string   `json:"v"`
	NoData []string `json:"no_data"`
}

// Version is the answer of GET /sync/version.
type Version struct {
	V       string `json:"v"`
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

// Status is the answer of GET /sync/status: the api's own claims, shown by
// core and used for nothing else (design 3.14).
type Status struct {
	V          string `json:"v"`
	Version    string `json:"version"`
	Commit     string `json:"commit"`
	UptimeS    int64  `json:"uptime_s"`
	Backlog    int    `json:"backlog"`
	BacklogCap int    `json:"backlog_cap"`
	// Rejections counts the public API's refused requests per kind since
	// its start (design 3.15); keys only from RejectKinds.
	Rejections map[string]uint64 `json:"rejections"`
}

// RejectKinds are the kinds of refused public requests (design 3.15).
var RejectKinds = []string{"smuggling", "host", "method", "path", "query", "header", "content_type", "length", "size", "json", "field", "proof", "rate", "in_flight", "panic", "name"}

// decodeStrict decodes exactly one JSON value into v: valid UTF-8, unknown
// fields refused, no trailing data.
func decodeStrict(b []byte, v any) error {
	if !utf8.Valid(b) {
		return errors.New("not valid UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return errors.New("malformed JSON")
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}
