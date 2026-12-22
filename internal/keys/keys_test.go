// SPDX-License-Identifier: AGPL-3.0-or-later

package keys

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"regexp"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/vectors.json")

func k(c byte) []byte { return bytes.Repeat([]byte{c}, KeySize) }

const id = "0f8fad5b-d9cb-469f-a165-70867728950e"

// vectors are fixed inputs and outputs: a change of any format breaks this
// test, since sent links and booked rooms depend on the formats.
type vectors struct {
	Master       string            `json:"master_key_hex"`
	NoMailKey    string            `json:"nomail_key_hex"`
	Tenant       string            `json:"tenant"`
	RequestID    string            `json:"request_id"`
	Encoding     string            `json:"encoding_hex"` // Encode("token", "anna", uint64(1))
	TenantKey    string            `json:"tenant_derived_hex"`
	Tokens       map[string]string `json:"tokens"` // purpose[@generation] → token
	Room         string            `json:"room"`
	NoMailList   string            `json:"nomail_list"`
	NoMailToken  string            `json:"nomail_link"`
	Label        string            `json:"label"`
	AddrCountKey string            `json:"addr_counter"`
	// The same address, spelt otherwise: the same list entry and counter.
	OtherSpelling string `json:"other_spelling"`
	Mark          string `json:"mark"` // core's mark of markFields() under the tenant key
}

func compute(t *testing.T) vectors {
	m := Masters{1: k(0x11)}
	tk, err := m.TenantKey(1, "anna-k7q2x9")
	if err != nil {
		t.Fatal(err)
	}
	n, err := NewNoMail(k(0x22))
	if err != nil {
		t.Fatal(err)
	}
	v := vectors{
		Master: hex.EncodeToString(k(0x11)), NoMailKey: hex.EncodeToString(k(0x22)),
		Tenant: "anna-k7q2x9", RequestID: id,
		Encoding:  hex.EncodeToString(Encode("token", "anna", uint64(1))),
		TenantKey: hex.EncodeToString(tk), Tokens: map[string]string{},
	}
	for _, c := range []struct {
		p   Purpose
		gen uint64
		key string
	}{{Confirm, 0, "confirm"}, {Cancel, 0, "cancel"}, {HostCancel, 0, "host-cancel"},
		{Reschedule, 0, "reschedule@0"}, {Reschedule, 1, "reschedule@1"}, {HostReschedule, 2, "host-reschedule@2"}} {
		if v.Tokens[c.key], err = Token(tk, id, c.p, c.gen); err != nil {
			t.Fatal(err)
		}
	}
	if v.Room, err = Room(tk, id); err != nil {
		t.Fatal(err)
	}
	v.NoMailList, v.NoMailToken = n.ListHash("guest@example.org"), n.Token("guest@example.org")
	v.Label, v.AddrCountKey = n.Label("anna-k7q2x9"), n.AddrCountKey("guest@example.org")
	v.OtherSpelling = "Guest+Promo@Example.ORG"
	if v.Mark, err = Mark(tk, 1, markFields()); err != nil {
		t.Fatal(err)
	}
	if n.ListHash(v.OtherSpelling) != v.NoMailList || n.AddrCountKey(v.OtherSpelling) != v.AddrCountKey {
		t.Error("another spelling of the address gives another entry")
	}
	return v
}

func TestVectors(t *testing.T) {
	got := compute(t)
	const path = "testdata/vectors.json"
	if *update {
		b, _ := json.MarshalIndent(got, "", "  ")
		if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var want vectors
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if !bytes.Equal(g, w) {
		t.Fatalf("a format changed:\n got %s\nwant %s", g, w)
	}
	// The encoding by hand: 4-byte lengths, then 8 bytes for the number.
	if want.Encoding != "00000005"+hex.EncodeToString([]byte("token"))+"00000004"+hex.EncodeToString([]byte("anna"))+"0000000000000001" {
		t.Errorf("encoding vector: %s", want.Encoding)
	}
}

func TestTokens(t *testing.T) {
	m := Masters{1: k(1), 2: k(2)}
	a1, _ := m.TenantKey(1, "anna-k7q2x9")
	a2, _ := m.TenantKey(2, "anna-k7q2x9")
	b1, _ := m.TenantKey(1, "bob-a1b2c3")
	tok, err := Token(a1, id, Confirm, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := Verify(a1, tok, Confirm, 0); !ok || got != id {
		t.Fatal("own token does not verify")
	}
	for name, ok := range map[string]bool{
		"other tenant":  verifies(b1, tok, Confirm, 0),
		"other epoch":   verifies(a2, tok, Confirm, 0),
		"other purpose": verifies(a1, tok, Cancel, 0),
		"host purpose":  verifies(a1, tok, HostCancel, 0),
	} {
		if ok {
			t.Errorf("%s: verifies", name)
		}
	}
	r1, _ := Token(a1, id, Reschedule, 1)
	if !verifies(a1, r1, Reschedule, 1) || verifies(a1, r1, Reschedule, 2) || verifies(a1, r1, HostReschedule, 1) {
		t.Error("reschedule token not bound to generation and purpose")
	}
	if _, err := Token(a1, id, Confirm, 1); err == nil {
		t.Error("generation accepted for confirm")
	}
	if _, err := Token(a1, id, "video", 0); err == nil {
		t.Error("unknown purpose accepted")
	}
	if _, err := Token(a1, "not-an-id", Confirm, 0); err == nil {
		t.Error("bad request ID accepted")
	}
	if _, err := m.TenantKey(3, "anna-k7q2x9"); err == nil {
		t.Error("unknown epoch gave a key")
	}
	if _, err := (Masters{1: []byte("short")}).TenantKey(1, "anna-k7q2x9"); err == nil {
		t.Error("short master key gave a key")
	}
	if _, err := m.TenantKey(1, "Anna"); err == nil {
		t.Error("bad tenant name gave a key")
	}
	for name, bad := range map[string]string{
		"empty":         "",
		"no dot":        strings.Replace(tok, ".", "x", 1),
		"upper id":      strings.ToUpper(tok[:36]) + tok[36:],
		"padded":        tok + "=",
		"short mac":     tok[:len(tok)-1],
		"long mac":      tok + "A",
		"std base64":    strings.Replace(strings.Replace(tok, "-", "+", -1), "_", "/", -1),
		"changed mac":   tok[:40] + flip(tok[40]) + tok[41:],
		"two dots":      tok[:36] + ".." + tok[38:],
		"id not v4":     strings.Replace(tok, "-469f-", "-169f-", 1),
		"non-canonical": nonCanonical(tok),
	} {
		if bad == tok {
			continue
		}
		if _, ok := Verify(a1, bad, Confirm, 0); ok {
			t.Errorf("%s: verifies", name)
		}
	}
}

func flip(c byte) string {
	if c == 'A' {
		return "B"
	}
	return "A"
}

// nonCanonical sets the unused low bits of the last base64url character:
// the same MAC bytes, but not the canonical text.
func nonCanonical(tok string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	i := strings.IndexByte(alphabet, tok[len(tok)-1])
	return tok[:len(tok)-1] + string(alphabet[i|1])
}

func verifies(key []byte, tok string, p Purpose, gen uint64) bool {
	_, ok := Verify(key, tok, p, gen)
	return ok
}

func TestRoom(t *testing.T) {
	m := Masters{1: k(1)}
	a, _ := m.TenantKey(1, "anna-k7q2x9")
	b, _ := m.TenantKey(1, "bob-a1b2c3")
	re := regexp.MustCompile(`^[a-z2-7]{26}$`)
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		rid, err := NewRequestID()
		if err != nil || !ValidRequestID(rid) {
			t.Fatalf("NewRequestID: %q %v", rid, err)
		}
		ra, _ := Room(a, rid)
		rb, _ := Room(b, rid)
		if !re.MatchString(ra) || ra == rb || seen[ra] {
			t.Fatalf("room %q (other tenant %q)", ra, rb)
		}
		seen[ra] = true
	}
	if _, err := Room(a, "x"); err == nil {
		t.Error("bad request ID accepted")
	}
}

func TestNoMail(t *testing.T) {
	n, _ := NewNoMail(k(9))
	in := "guest@example.org"
	vals := map[string]bool{
		hex.EncodeToString(n.sum(purposeToken, in)): true, n.ListHash(in): true,
		hex.EncodeToString(n.sum(purposeLabel, in)): true, n.AddrCountKey(in): true,
	}
	if len(vals) != 4 {
		t.Error("the four purposes do not give four different values")
	}
	tok := n.Token(in)
	if h, ok := n.VerifyToken(tok); !ok || h != n.ListHash(in) {
		t.Fatal("own token does not verify")
	}
	other, _ := NewNoMail(k(8))
	if _, ok := other.VerifyToken(tok); ok {
		t.Error("token verifies under another key")
	}
	forged := n.ListHash("other@example.org") + tok[64:]
	for name, bad := range map[string]string{
		"other hash": forged, "upper hash": strings.ToUpper(tok[:64]) + tok[64:],
		"no dot": strings.Replace(tok, ".", "", 1), "short hash": tok[2:], "padded": tok + "=",
		"cr in mac": tok[:70] + "\r" + tok[70:], "lf in mac": tok[:70] + "\n" + tok[70:], "crlf at end": tok + "\r\n",
	} {
		if _, ok := n.VerifyToken(bad); ok {
			t.Errorf("%s: verifies", name)
		}
	}
	if l := n.Label("anna-k7q2x9"); !regexp.MustCompile(`^t-[0-9a-f]{8}$`).MatchString(l) {
		t.Errorf("label %q", l)
	}
	if _, err := NewNoMail([]byte("short")); err == nil {
		t.Error("short key accepted")
	}
}

func FuzzVerify(f *testing.F) {
	key, _ := Masters{1: k(1)}.TenantKey(1, "anna-k7q2x9")
	tok, _ := Token(key, id, Confirm, 0)
	f.Add(tok)
	f.Fuzz(func(t *testing.T, s string) {
		if got, ok := Verify(key, s, Confirm, 0); ok && s != tok {
			t.Fatalf("%q verifies (id %s)", s, got)
		}
	})
}

func FuzzNoMailVerify(f *testing.F) {
	n, _ := NewNoMail(k(9))
	tok := n.Token("guest@example.org")
	f.Add(tok)
	f.Fuzz(func(t *testing.T, s string) {
		if _, ok := n.VerifyToken(s); ok && s != tok {
			t.Fatalf("%q verifies", s)
		}
	})
}
