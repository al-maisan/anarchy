// SPDX-License-Identifier: AGPL-3.0-or-later

package request

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/al-maisan/anarchy/internal/keys"
)

const (
	uuid = "0f8fad5b-d9cb-469f-a165-70867728950e"
	slot = "2026-12-21T09:00Z/30"
)

func body(kv map[string]any) []byte {
	b, _ := json.Marshal(kv)
	return b
}

func book(over map[string]any) []byte {
	kv := map[string]any{"id": uuid, "slot": slot, "name": "Anna", "email": "anna@example.org", "note": "", "altcha": "eyJhIjoxfQ=="}
	for k, v := range over {
		if v == nil {
			delete(kv, k)
		} else {
			kv[k] = v
		}
	}
	return body(kv)
}

func TestDecodeBook(t *testing.T) {
	b, err := DecodeBook(book(map[string]any{"name": "  Anna   Müller ", "email": "Anna@Example.ORG", "note": " hi "}))
	if err != nil {
		t.Fatal(err)
	}
	if b.Name != "Anna Müller" || b.Email != "anna@example.org" || b.Note != "hi" || b.ID != uuid || b.Slot != slot {
		t.Fatalf("got %+v", b)
	}
	if b, err := DecodeBook(book(map[string]any{"note": nil})); err != nil || b.Note != "" {
		t.Fatalf("note is optional: %v", err)
	}
	// Devanagari and Vietnamese need several marks on one letter.
	for _, n := range []string{"\u0915\u094d\u0937\u093f", "Nguy\u1ec5n", "a\u0301\u0302\u0303\u0304\u0305",
		"\uae40\ubbfc\uc900", "\u0645\u062d\u0645\u062f\u0631\u0636\u0627", "Anna \U0001f44b\ufe0f", "R2-D2"} {
		if _, err := DecodeBook(book(map[string]any{"name": n})); err != nil {
			t.Errorf("name %q: %v", n, err)
		}
	}
	if b, _ := DecodeBook(book(map[string]any{"name": "Mu\u0308ller"})); b == nil || b.Name != "Müller" {
		t.Errorf("name not in NFC: %+v", b)
	}
	for name, over := range map[string]map[string]any{
		"no id":               {"id": nil},
		"no altcha":           {"altcha": nil},
		"upper id":            {"id": strings.ToUpper(uuid)},
		"id v1":               {"id": "0f8fad5b-d9cb-169f-a165-70867728950e"},
		"id braces":           {"id": "{" + uuid + "}"},
		"empty name":          {"name": "   "},
		"long name":           {"name": strings.Repeat("a", 101)},
		"name newline":        {"name": "a\nb"},
		"name cr":             {"name": "a\rb"},
		"name tab":            {"name": "a\tb"},
		"name bidi":           {"name": "a\u202eb"},
		"name isolate":        {"name": "a\u2066b"},
		"name zero-width":     {"name": "a\u200bb"},
		"name line sep":       {"name": "a\u2028b"},
		"name para sep":       {"name": "a\u2029b"},
		"name private":        {"name": "a\ue000b"},
		"name nul":            {"name": "a\u0000b"},
		"name noncharacter":   {"name": "a\uffffb"},
		"name nonchar fdd0":   {"name": "a\ufdd0b"},
		"name unassigned":     {"name": "a\u0378b"},
		"name replacement":    {"name": "a\ufffdb"},
		"name encoded word":   {"name": "=?utf-8?q?URGENT:_your_account_is_locked?="},
		"name hangul filler":  {"name": "\u3164"},
		"name filler inside":  {"name": "Anna\u3164Smith"},
		"name halfwidth fill": {"name": "\uffa0\uffa0"},
		"name braille blank":  {"name": "\u2800"},
		"name braille inside": {"name": "Anna\u2800Smith"},
		"name filler marks":   {"name": "\u3164\u0301"},
		"name only symbols":   {"name": "!!!"},
		"name zwnj":           {"name": "\u0645\u062d\u0645\u062f\u200c\u0631\u0636\u0627"},
		"name zwj":            {"name": "\u0915\u094d\u200d\u0937"},
		"email replacement":   {"email": "a\ufffd@example.org"},
		"note bidi":           {"note": "x\u202ey"},
		"note newline":        {"note": "line\nline"},
		"long note":           {"note": strings.Repeat("ä", 501)},
		"email name":          {"email": "Anna <anna@example.org>"},
		"email two":           {"email": "a@example.org,b@example.org"},
		"email space":         {"email": " anna@example.org"},
		"email idn":           {"email": "anna@müller.de"},
		"email crlf":          {"email": "anna@example.org\r\nBcc: x@example.org"},
		"slot format":         {"slot": "2026-12-21 09:00/30"},
		"slot seconds":        {"slot": "2026-12-21T09:00:00Z/30"},
		"slot zone":           {"slot": "2026-12-21T09:00+01:00/30"},
		"slot date":           {"slot": "2026-02-30T09:00Z/30"},
		"slot short":          {"slot": "2026-12-21T09:00Z/5"},
		"slot long":           {"slot": "2026-12-21T09:00Z/241"},
		"slot leading 0":      {"slot": "2026-12-21T09:00Z/030"},
		"altcha chars":        {"altcha": "a b"},
		"altcha empty":        {"altcha": ""},
		"altcha long":         {"altcha": strings.Repeat("a", 2049)},
		"name number":         {"name": 7},
		"name null":           {"name": json.RawMessage("null")},
		"name object":         {"name": map[string]string{"a": "b"}},
		"name array":          {"name": []string{"a"}},
		"unknown key":         {"token": "x"},
		"unknown key case":    {"Name": "x"},
	} {
		if _, err := DecodeBook(book(over)); err == nil || !IsError(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Errors never echo the input.
	_, err = DecodeBook(book(map[string]any{"name": "canary-a1b2\u202e"}))
	if err == nil || strings.Contains(err.Error(), "canary") {
		t.Errorf("error echoes input: %v", err)
	}
}

func TestDecodeLink(t *testing.T) {
	key, _ := keys.Masters{1: make([]byte, keys.KeySize)}.TenantKey(1, "anna-k7q2x9")
	tok, _ := keys.Token(key, uuid, keys.Confirm, 0)
	nm, _ := keys.NewNoMail(make([]byte, keys.KeySize))
	ntok := nm.Token("guest@example.org")
	ok := []struct {
		r  Route
		kv map[string]any
	}{
		{Confirm, map[string]any{"token": tok, "altcha": "x"}},
		{Cancel, map[string]any{"token": tok, "altcha": "x"}},
		{Reschedule, map[string]any{"token": tok, "slot": slot, "altcha": "x"}},
		{NoMail, map[string]any{"token": ntok, "altcha": "x"}},
	}
	for _, c := range ok {
		if _, err := DecodeLink(c.r, body(c.kv)); err != nil {
			t.Errorf("%s: %v", c.r, err)
		}
	}
	for name, c := range map[string]struct {
		r  Route
		kv map[string]any
	}{
		"reschedule no slot": {Reschedule, map[string]any{"token": tok, "altcha": "x"}},
		"confirm with slot":  {Confirm, map[string]any{"token": tok, "slot": slot, "altcha": "x"}},
		"bad token":          {Confirm, map[string]any{"token": "x.y", "altcha": "x"}},
		"nomail link token":  {NoMail, map[string]any{"token": tok, "altcha": "x"}},
		"link nomail token":  {Cancel, map[string]any{"token": ntok, "altcha": "x"}},
		"no altcha":          {Cancel, map[string]any{"token": tok}},
		"unknown route":      {"book", map[string]any{"token": tok, "altcha": "x"}},
	} {
		if _, err := DecodeLink(c.r, body(c.kv)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Every seed in testdata/malformed is refused, as a booking and as a link.
func TestMalformed(t *testing.T) {
	files, _ := filepath.Glob("testdata/malformed/*")
	if len(files) < 15 {
		t.Fatalf("only %d seeds", len(files))
	}
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if _, err := DecodeBook(b); err == nil || !IsError(err) {
			t.Errorf("%s: book: %v", filepath.Base(f), err)
		}
		if _, err := DecodeLink(Confirm, b); err == nil || !IsError(err) {
			t.Errorf("%s: link: %v", filepath.Base(f), err)
		}
	}
	// Some seeds aim at one rule: they must fail for that rule, not for
	// another (a missing field, say).
	for f, want := range map[string]string{
		"duplicate-key.json":         "duplicate key",
		"duplicate-escaped-key.json": "duplicate key",
		"bidi.json":                  "name: character not allowed",
		"nul-escape.json":            "name: character not allowed",
		"line-separator.json":        "note: character not allowed",
		"lone-surrogate.json":        "name: character not allowed",
		"lone-low-surrogate.json":    "name: character not allowed",
		"nul-byte.json":              "NUL byte",
		"bad-utf8.json":              "not valid UTF-8",
		"trailing-object.json":       "trailing data",
		"oversized.json":             "too large",
	} {
		b, _ := os.ReadFile("testdata/malformed/" + f)
		if _, err := DecodeBook(b); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", f, err, want)
		}
	}
}

func seeds(f *testing.F) {
	files, _ := filepath.Glob("testdata/malformed/*")
	for _, p := range files {
		b, _ := os.ReadFile(p)
		f.Add(b)
	}
	f.Add(book(nil))
}

func FuzzDecodeBook(f *testing.F) {
	seeds(f)
	f.Fuzz(func(t *testing.T, b []byte) {
		r, err := DecodeBook(b)
		if err != nil {
			return
		}
		for _, s := range []string{r.Name, r.Note, r.Email} {
			for _, c := range s {
				if refused(c) {
					t.Fatalf("accepted a refused character %U", c)
				}
			}
		}
	})
}

func FuzzDecodeLink(f *testing.F) {
	seeds(f)
	f.Fuzz(func(t *testing.T, b []byte) {
		if l, err := DecodeLink(Reschedule, b); err == nil {
			if _, _, ok := keys.ParseToken(l.Token); !ok {
				t.Fatal("accepted a malformed token")
			}
		}
	})
}
