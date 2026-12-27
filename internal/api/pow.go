// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	altcha "github.com/altcha-org/altcha-lib-go/v2"
)

// Proof of work with ALTCHA (design 3.4, 3.12): PBKDF2/SHA-256 challenges
// signed with a key made new at every start. The signed data holds the
// tenant, the route and the issue time on this process's monotonic clock,
// so a challenge is refused on another page or route, after challengeTTL,
// and after a restart. A solved challenge is remembered until it expires;
// when the replay cache is full, new solutions are refused (fail closed).
// A wrong solution does not take a place in that cache (else free junk
// posts could fill it); its challenge is kept in a separate set, so a
// second try costs no second key derivation.

const (
	challengeTTL  = 5 * time.Minute
	powAlgorithm  = "PBKDF2/SHA-256"
	powCost       = 5000  // PBKDF2 iterations per try
	prefixNormal  = "00"  // about 256 tries in the browser
	prefixHard    = "000" // about 4,096 tries, when a tenant's rate is high
	replayPerTen  = 200   // solved challenges kept per tenant
	replayTotal   = 20000 // and in all
	failedTotal   = 20000 // challenges of ours with a wrong solution, remembered (in all)
	maxPayloadB64 = 2048
)

// Errors of verify; the handler maps them to answers.
var (
	errPoW         = errors.New("proof of work not valid")
	errReplayFull  = errors.New("replay cache full")
	errReplayed    = errors.New("challenge already used")
	errWrongTarget = errors.New("challenge of another tenant or route")
)

type pow struct {
	key     string // HMAC key of the challenges, hex
	started time.Time
	now     func() time.Time
	mu      sync.Mutex
	used    map[string]usedEntry // challenge signature → when it expires (solved, or being checked)
	perTen  map[string]int
	failed  map[string]time.Duration // signature of ours with a wrong solution → when it expires
	derive  altcha.DeriveKeyFunc     // PBKDF2; a field so tests can count derivations
}

type usedEntry struct {
	tenant  string
	expires time.Duration // on the monotonic clock since start
}

func newPoW(now func() time.Time) (*pow, error) {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	return &pow{key: hex.EncodeToString(k), started: now(), now: now, used: map[string]usedEntry{}, perTen: map[string]int{}, failed: map[string]time.Duration{}, derive: altcha.DeriveKeyPBKDF2()}, nil
}

func (p *pow) elapsed() time.Duration { return p.now().Sub(p.started) }

// challenge makes a challenge for one tenant and route.
func (p *pow) challenge(tenant, route string, hard bool) (altcha.Challenge, error) {
	prefix := prefixNormal
	if hard {
		prefix = prefixHard
	}
	return altcha.CreateChallenge(altcha.CreateChallengeOptions{
		Algorithm:           powAlgorithm,
		DeriveKey:           altcha.DeriveKeyPBKDF2(),
		HMACSignatureSecret: p.key,
		Cost:                powCost,
		KeyLength:           32,
		KeyPrefix:           prefix,
		Data:                map[string]interface{}{"tenant": tenant, "route": route, "issued_ms": p.elapsed().Milliseconds()},
	})
}

// solved is a challenge verify marked as used.
type solved struct {
	sig string
	at  time.Duration
}

// unsolve takes back a solved challenge that a later check refused (the
// page's rate, design 3.4): it leaves the replay cache and goes to the
// failed set, so it takes no place there and a retry with it costs no
// second derivation; the guest solves a new one.
func (p *pow) unsolve(s solved) { p.release(s.sig, s.at, true) }

// verify checks a payload (base64 of the widget's JSON) for tenant and
// route and marks its challenge as used.
func (p *pow) verify(b64, tenant, route string) (solved, error) {
	if len(b64) > maxPayloadB64 {
		return solved{}, errPoW
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return solved{}, errPoW
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var pl altcha.Payload
	if d.Decode(&pl) != nil || d.More() {
		return solved{}, errPoW
	}
	c := pl.Challenge
	// Only our own parameters: no other algorithm, cost or prefix.
	if c.Parameters.Algorithm != powAlgorithm || c.Parameters.Cost != powCost ||
		(c.Parameters.KeyPrefix != prefixNormal && c.Parameters.KeyPrefix != prefixHard) || c.Parameters.ExpiresAt != 0 {
		return solved{}, errPoW
	}
	// Cheap checks first, on the data as sent (the signature is checked
	// below; a forged value only makes us refuse sooner).
	t, _ := c.Parameters.Data["tenant"].(string)
	r, _ := c.Parameters.Data["route"].(string)
	issued, ok := c.Parameters.Data["issued_ms"].(float64)
	if t != tenant || r != route {
		return solved{}, errWrongTarget
	}
	now := p.elapsed()
	at := time.Duration(issued) * time.Millisecond
	if !ok || at > now || now-at > challengeTTL {
		return solved{}, errPoW
	}
	// One key derivation at most per challenge (reserve).
	if err := p.reserve(c.Signature, tenant, at, now); err != nil {
		return solved{}, err
	}

	res, err := altcha.VerifySolution(altcha.VerifySolutionOptions{
		Challenge:           c,
		Solution:            pl.Solution,
		DeriveKey:           p.derive,
		HMACSignatureSecret: p.key,
	})
	if err == nil && res.Verified {
		return solved{c.Signature, at}, nil
	}
	// Not solved: drop the reservation; a challenge of ours is failed.
	p.release(c.Signature, at, res.InvalidSignature != nil && !*res.InvalidSignature)
	return solved{}, errPoW
}

// reserve takes the challenge's place in the replay cache before the key
// derivation: a replay, a second try on a challenge that failed, or one
// being checked right now, is refused without any derivation. A full cache
// refuses (fail closed).
func (p *pow) reserve(sig, tenant string, at, now time.Duration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sweep(now)
	if _, bad := p.failed[sig]; bad {
		return errPoW
	}
	if _, seen := p.used[sig]; seen {
		return errReplayed
	}
	if len(p.used) >= replayTotal || p.perTen[tenant] >= replayPerTen {
		return errReplayFull
	}
	p.used[sig] = usedEntry{tenant, at + challengeTTL}
	p.perTen[tenant]++
	return nil
}

// release drops the reservation of a challenge that was not solved, so it
// never holds a place in the replay cache. A challenge of ours (ours is
// true: valid signature) goes to the failed set: one try per challenge. A
// forged signature is not kept (forging is free, so it could fill the set).
// A full set keeps nothing more: a retry then costs one more derivation.
func (p *pow) release(sig string, at time.Duration, ours bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.used[sig]; ok {
		delete(p.used, sig)
		p.perTen[e.tenant]--
	}
	if ours && len(p.failed) < failedTotal {
		p.failed[sig] = at + challengeTTL
	}
}

// sweep drops used challenges that have expired anyway; nothing is evicted
// before that (fail closed). Caller holds mu.
func (p *pow) sweep(now time.Duration) {
	for sig, e := range p.used {
		if e.expires < now {
			delete(p.used, sig)
			p.perTen[e.tenant]--
		}
	}
	for sig, exp := range p.failed {
		if exp < now {
			delete(p.failed, sig)
		}
	}
}
