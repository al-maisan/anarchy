// SPDX-License-Identifier: AGPL-3.0-or-later

package syncapi

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/al-maisan/anarchy/internal/buildinfo"
	"github.com/al-maisan/anarchy/internal/keys"
)

// BacklogPerTenant is how many inbox entries the api keeps per tenant
// until core pulls and acknowledges them (design 3.18), for book entries
// and, separately, for the link entries (confirm, cancel, reschedule,
// nomail): link posts that need no booking (a made-up nomail token, a
// known ID with a wrong MAC) cannot crowd out bookings (design 3.4).
const BacklogPerTenant = 20

// Store is anarchy-api's in-memory state that the sync API reads and
// writes. Everything is capped; nothing is kept across a restart.
type Store struct {
	mu       sync.Mutex
	tenants  map[string]*tenantBox
	order    []string // tenant names, for the round-robin pull
	next     int
	coreTime int64  // core's clock at the last summary, ms
	host     string // the public host of the last summary
	rejects  map[string]uint64
	pushedAt time.Time // when that summary was accepted (monotonic)
	pulledAt time.Time // when core last pulled the inbox (monotonic)
}

type tenantBox struct {
	state  TenantState
	inbox  []stored
	public *Public               // the tenant's data push, nil until one came
	known  map[[16]byte]struct{} // its KnownIDs as a set, 16 bytes each (design 3.4: memory)
}

type stored struct {
	hash  string
	bytes []byte
	book  bool
}

// NewStore returns an empty store: no tenants until core's first summary.
func NewStore() *Store { return &Store{tenants: map[string]*tenantBox{}} }

// Errors of Add.
var (
	ErrUnknownTenant = errors.New("unknown tenant")
	ErrBacklogFull   = errors.New("backlog full")
)

// Add queues an inbox entry for its tenant (called by the public API after
// its checks). The entry is encoded here, so the stored bytes are always
// valid JSON and UTF-8 and core's hash of them equals the api's. The same
// bytes twice are kept once.
func (s *Store) Add(e *Entry) error {
	entry, err := e.Marshal()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tenants[e.Tenant]
	if !ok {
		return ErrUnknownTenant
	}
	h, book, same := Hash(entry), e.Type == TypeBook, 0
	for _, e := range t.inbox {
		if e.hash == h {
			return nil
		}
		if e.book == book {
			same++
		}
	}
	if same >= BacklogPerTenant {
		return ErrBacklogFull
	}
	t.inbox = append(t.inbox, stored{h, append([]byte(nil), entry...), book})
	return nil
}

// take returns up to max entries, round-robin over the tenants with a
// rotating start. They stay until acknowledged.
func (s *Store) take(max int, at time.Time) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pulledAt = at
	var out []string
	n := len(s.order)
	for round := 0; len(out) < max; round++ {
		added := false
		for i := 0; i < n && len(out) < max; i++ {
			t := s.tenants[s.order[(s.next+i)%n]]
			if round < len(t.inbox) {
				out = append(out, string(t.inbox[round].bytes))
				added = true
			}
		}
		if !added {
			break
		}
	}
	if n > 0 {
		s.next = (s.next + 1) % n
	}
	return out
}

// ack deletes the entries with these hashes; unknown hashes are ignored, so
// a repeated ack changes nothing.
func (s *Store) ack(hashes []string) {
	del := map[string]bool{}
	for _, h := range hashes {
		del[h] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tenants {
		kept := t.inbox[:0]
		for _, e := range t.inbox {
			if !del[e.hash] {
				kept = append(kept, e)
			}
		}
		t.inbox = kept
	}
}

// setSummary replaces the tenant set and their states at once; a tenant
// that left is dropped with its inbox and data. It returns the tenants
// that have no data yet (all of them after an api restart), in order.
func (s *Store) setSummary(p *Public, at time.Time) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	tenants := map[string]*tenantBox{}
	order := make([]string, 0, len(p.Tenants))
	for _, st := range p.Tenants {
		t := s.tenants[st.Name]
		if t == nil {
			t = &tenantBox{}
		}
		t.state = st
		tenants[st.Name] = t
		order = append(order, st.Name)
	}
	// The round-robin start keeps moving across summaries (one comes every
	// run), so a tenant late in the order is not starved.
	s.tenants, s.order = tenants, order
	if len(order) > 0 {
		s.next %= len(order)
	} else {
		s.next = 0
	}
	s.coreTime, s.host, s.pushedAt = p.CoreTime, p.Host, at
	noData := []string{}
	for _, n := range order {
		if tenants[n].public == nil {
			noData = append(noData, n)
		}
	}
	return noData
}

// setTenant replaces one tenant's data at once.
func (s *Store) setTenant(p *Public) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tenants[p.Name]
	if !ok {
		return ErrUnknownTenant
	}
	t.known = make(map[[16]byte]struct{}, len(p.KnownIDs))
	for _, id := range p.KnownIDs {
		if k, ok := idKey(id); ok {
			t.known[k] = struct{}{}
		}
	}
	p.KnownIDs = nil // held once, in the set
	t.public = p
	return nil
}

// Known reports whether id is one of the tenant's known request IDs (those
// that may still get a confirm or cancel, design 3.13).
func (s *Store) Known(tenant, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tenants[tenant]
	if !ok {
		return false
	}
	k, ok := idKey(id)
	if !ok {
		return false
	}
	_, ok = t.known[k]
	return ok
}

// idKey is a request ID's 16 bytes; false when it is not a request ID.
func idKey(id string) ([16]byte, bool) {
	var k [16]byte
	if !keys.ValidRequestID(id) {
		return k, false
	}
	_, err := hex.Decode(k[:], []byte(strings.ReplaceAll(id, "-", "")))
	return k, err == nil
}

// SincePull is the time since core last pulled the inbox; ok is false
// before the first pull (design 3.9, back-pressure).
func (s *Store) SincePull(now time.Time) (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pulledAt.IsZero() {
		return 0, false
	}
	return now.Sub(s.pulledAt), true
}

// Ready reports whether core's first summary has arrived (until then every
// public route answers 503, design 3.4).
// Host is the public host of core's last summary; ok is false before
// the first one.
func (s *Store) Host() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.host, !s.pushedAt.IsZero()
}

// Reject counts one refused public request of a kind in RejectKinds;
// other kinds are ignored, so the map stays bounded.
func (s *Store) Reject(kind string) {
	if !slices.Contains(RejectKinds, kind) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rejects == nil {
		s.rejects = map[string]uint64{}
	}
	s.rejects[kind]++
}

// Rejections returns a copy of the counters.
func (s *Store) Rejections() map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := make(map[string]uint64, len(s.rejects))
	for k, v := range s.rejects {
		m[k] = v
	}
	return m
}

func (s *Store) Ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.pushedAt.IsZero()
}

// Tenant returns a tenant's state and its last data push (nil if none).
func (s *Store) Tenant(name string) (TenantState, *Public, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tenants[name]
	if !ok {
		return TenantState{}, nil, false
	}
	return t.state, t.public, true
}

// CoreNow is "now" by core's clock: the last summary's core time plus the
// monotonic time since it was accepted (design 3.9: the api's wall clock
// is used for nothing). The second value is the age of that summary; ok is
// false before the first summary.
func (s *Store) CoreNow(now time.Time) (coreMS int64, age time.Duration, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pushedAt.IsZero() {
		return 0, 0, false
	}
	age = now.Sub(s.pushedAt)
	return s.coreTime + age.Milliseconds(), age, true
}

func (s *Store) backlog() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, t := range s.tenants {
		n += len(t.inbox)
	}
	return n
}

// Server is the sync API of anarchy-api.
type Server struct {
	key     []byte
	store   *Store
	build   buildinfo.Info
	started time.Time
	mu      sync.Mutex
	last    uint64 // the last accepted counter; 0 after a start
}

// NewServer checks the key size.
func NewServer(key []byte, store *Store, build buildinfo.Info) (*Server, error) {
	if len(key) != 32 {
		return nil, errors.New("sync key has the wrong size")
	}
	return &Server{key: append([]byte(nil), key...), store: store, build: build, started: time.Now()}, nil
}

var maxQueryRe = regexp.MustCompile(`^max=([1-9][0-9]?|100)$`)

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v) // the caller is gone: it asks again, nothing is dropped before its ack
}

func fail(w http.ResponseWriter, code int, e string) { reply(w, code, map[string]string{"error": e}) }

// ServeHTTP routes and authenticates a sync call. Only five calls exist;
// everything else is refused before the MAC is even looked at.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route := r.Method + " " + r.URL.Path
	limit := int64(0)
	switch route {
	case "GET /sync/inbox", "GET /sync/status", "GET /sync/version":
	case "POST /sync/ack":
		limit = maxBodySmall
	case "PUT /sync/public":
		limit = maxBodyTenant
	default:
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	// The request line must be the plain path (and query): no escapes, so
	// the signed URI and the route are the same text.
	if want := r.URL.Path; r.RequestURI != want && r.RequestURI != want+"?"+r.URL.RawQuery {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	if (route == "GET /sync/inbox") != (r.URL.RawQuery != "") {
		fail(w, http.StatusBadRequest, "bad_request")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		fail(w, http.StatusRequestEntityTooLarge, "too_large")
		return
	}
	counter, ok1 := parseDecimal(r.Header.Get(HeaderCounter))
	timeMS, ok2 := parseDecimal(r.Header.Get(HeaderTime))
	if !ok1 || !ok2 || !verify(s.key, r.Method, r.RequestURI, counter, timeMS, body, r.Header.Get(HeaderMAC)) {
		fail(w, http.StatusUnauthorized, "auth")
		return
	}
	s.mu.Lock()
	if counter <= s.last {
		s.mu.Unlock()
		// A replay, or core's counter fell below the api's floor (design
		// 3.13): a distinct status, so core alerts "restart anarchy-api".
		fail(w, http.StatusConflict, "counter")
		return
	}
	s.last = counter
	s.mu.Unlock()

	switch route {
	case "GET /sync/inbox":
		m := maxQueryRe.FindStringSubmatch(r.URL.RawQuery)
		if m == nil {
			fail(w, http.StatusBadRequest, "bad_request")
			return
		}
		max, _ := strconv.Atoi(m[1]) // maxQueryRe: 1..100
		reply(w, http.StatusOK, InboxResponse{V: Format, Entries: append([]string{}, s.store.take(max, time.Now())...)})
	case "POST /sync/ack":
		var a Ack
		if decodeStrict(body, &a) != nil || a.V != Format || len(a.Hashes) > maxAckHashes {
			fail(w, http.StatusBadRequest, "bad_request")
			return
		}
		for _, h := range a.Hashes {
			if !hashRe.MatchString(h) {
				fail(w, http.StatusBadRequest, "bad_request")
				return
			}
		}
		s.store.ack(a.Hashes)
		reply(w, http.StatusOK, map[string]string{"v": Format})
	case "PUT /sync/public":
		var p Public
		if decodeStrict(body, &p) != nil || p.check() != nil {
			fail(w, http.StatusBadRequest, "bad_request")
			return
		}
		if p.Kind == "summary" {
			reply(w, http.StatusOK, SummaryReply{V: Format, NoData: s.store.setSummary(&p, time.Now())})
			return
		} else if s.store.setTenant(&p) != nil {
			fail(w, http.StatusNotFound, "unknown_tenant")
			return
		}
		reply(w, http.StatusOK, map[string]string{"v": Format})
	case "GET /sync/status":
		reply(w, http.StatusOK, Status{V: Format, Version: s.build.Version, Commit: s.build.Commit,
			UptimeS: int64(time.Since(s.started).Seconds()), Backlog: s.store.backlog(), BacklogCap: 2 * BacklogPerTenant * MaxTenants,
			Rejections: s.store.Rejections()})
	case "GET /sync/version":
		reply(w, http.StatusOK, Version{V: Format, Version: s.build.Version, Commit: s.build.Commit})
	}
}
