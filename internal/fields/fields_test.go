// SPDX-License-Identifier: AGPL-3.0-or-later

package fields

import (
	"strings"
	"testing"
)

func TestText(t *testing.T) {
	for in, ok := range map[string]bool{
		"Anna's page":           true,
		"Ärztin Müller":         true,
		"":                      false,
		" lead":                 false,
		"trail ":                false,
		"a\nb":                  false,
		"a\rb":                  false,
		"a\u202eb":              false,
		"a\u200bb":              false,
		"a\x00b":                false,
		"\xff":                  false,
		"a\uffffb":              false,
		"=?utf-8?q?x?=":         false,
		"a=b?c":                 true,
		"a\ufffdb":              false,
		"a\u0378b":              false,
		"a\u2028b":              false,
		"a\ue000b":              false,
		"emoji \U0001f600":      true,
		"Gr\u00fc\u00dfe":       true,
		strings.Repeat("x", 60): true,
		strings.Repeat("x", 61): false,
		strings.Repeat("ä", 60): true,
	} {
		if err := Text(in, 60); (err == nil) != ok {
			t.Errorf("Text(%q) = %v, want ok=%v", in, err, ok)
		}
	}
}

func TestAddress(t *testing.T) {
	for in, ok := range map[string]bool{
		"anna@example.org":                  true,
		"a.b+tag@mail.example.org":          true,
		"":                                  false,
		"Anna <anna@example.org>":           false,
		"<anna@example.org>":                false,
		"anna@example.org ":                 false,
		"anna@example.org\n":                false,
		`"a b"@example.org`:                 false,
		"a;b@example.org":                   false,
		"a:b@example.org":                   false,
		`a\b@example.org`:                   false,
		"anna":                              false,
		"a@b@example.org":                   false,
		"anna@example.org,b@example.org":    false,
		"victim@m\u00fcller.de":             false,
		"victim@xn--mller-kva.de":           true,
		"m\u00fcller@example.org":           true,
		strings.Repeat("a", 250) + "@x.org": false,
	} {
		if err := Address(in); (err == nil) != ok {
			t.Errorf("Address(%q) = %v, want ok=%v", in, err, ok)
		}
	}
}

// The domain of an address is a host name (#76); each refusal names its
// rule.
func TestAddressDomain(t *testing.T) {
	for in, want := range map[string]string{
		"a@localhost":    "domain: not a full host name",
		"a@[127.0.0.1]":  "domain: not a lower-case host name",
		"a@1.2.3.4":      "domain: last label is all digits (an IP address?)",
		"a@ex!ample.org": "domain: not a lower-case host name",
		"a@-x-.example":  "domain: not a lower-case host name",
		"a@x_y.example":  "domain: not a lower-case host name",
		"a@example.123":  "domain: last label is all digits (an IP address?)",
	} {
		if err := Address(in); err == nil || err.Error() != want {
			t.Errorf("Address(%q) = %v, want %q", in, err, want)
		}
	}
	for _, ok := range []string{"a@Example.ORG", "a@mail.example.org", "a@x1.example", "a@example.c0m", "a@123.example.org"} {
		if err := Address(ok); err != nil {
			t.Errorf("Address(%q) = %v", ok, err)
		}
	}
}

func TestPrintableASCII(t *testing.T) {
	for in, ok := range map[string]bool{"": true, "https://a.example/x?y=1&z=~": true, "a b": false, "a\x7f": false,
		"a\x00": false, "\u00e4": false, "a\u2028": false, "\xff": false, "!~": true} {
		if PrintableASCII(in) != ok {
			t.Errorf("PrintableASCII(%q) != %v", in, ok)
		}
	}
}

func TestHostname(t *testing.T) {
	for in, ok := range map[string]bool{
		"example.org":      true,
		"meet.example.org": true,
		"a-b.example.org":  true,
		"localhost":        false,
		"Example.org":      false,
		"-a.example.org":   false,
		"a..example.org":   false,
		"a_b.example.org":  false,
		"example.org.":     false,
		"1.2.3.4":          false,
		"a.123":            false,
		"123.example.org":  true,
		"":                 false,
	} {
		if err := Hostname(in); (err == nil) != ok {
			t.Errorf("Hostname(%q) = %v, want ok=%v", in, err, ok)
		}
	}
}

func TestAddressKey(t *testing.T) {
	for in, want := range map[string]string{
		"guest@example.org":        "guest@example.org",
		"Guest+Promo@Example.ORG":  "guest@example.org",
		"guest+a+b@example.org":    "guest@example.org",
		"first.last@example.org":   "first.last@example.org",
		"First.Last+x@gmail.com":   "firstlast@gmail.com",
		"f.i.r.s.t@googlemail.com": "first@gmail.com",
		"m\u00fcller@example.org":  "m\u00fcller@example.org",
		"mu\u0308ller@example.org": "m\u00fcller@example.org",
		"M\u00dcLLER@example.org":  "m\u00fcller@example.org",
	} {
		if got := AddressKey(in); got != want {
			t.Errorf("AddressKey(%q) = %q, want %q", in, got, want)
		}
	}
}
