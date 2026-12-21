// SPDX-License-Identifier: AGPL-3.0-or-later

package gate

import (
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Every line of a commit or tag object must have one exact form; anything
// else is refused, so no part of an object can carry unchecked text.

var (
	hashRe     = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	personRe   = regexp.MustCompile(`^([^<>\n]+ <[^<>\n]+>) [0-9]+ ([+-][0-9]{4})$`)
	tagNameRe  = regexp.MustCompile(`^[^\x00-\x20\x7f]+$`)
	base64Line = regexp.MustCompile(`^[A-Za-z0-9+/]+={0,2}$`)
	crcLine    = regexp.MustCompile(`^=[A-Za-z0-9+/]{4}$`)
)

const (
	sigBegin = "-----BEGIN PGP SIGNATURE-----"
	sigEnd   = "-----END PGP SIGNATURE-----"
)

// Person is an author, committer or tagger.
type Person struct {
	Ident string // "Name <email>"
	TZ    string // e.g. +0000
}

func parsePerson(v string) (Person, error) {
	m := personRe.FindStringSubmatch(v)
	if m == nil {
		return Person{}, errors.New("malformed person")
	}
	return Person{m[1], m[2]}, nil
}

// Commit is a parsed commit object.
type Commit struct {
	Author, Committer Person
	Signature         string // armored, "" if unsigned
	Message           string
}

// splitObject cuts an object into header lines and the body after the
// first blank line.
func splitObject(raw string) ([]string, string, error) {
	if strings.IndexByte(raw, 0) >= 0 {
		return nil, "", errors.New("NUL byte in object")
	}
	head, body, ok := strings.Cut(raw, "\n\n")
	if !ok {
		return nil, "", errors.New("no blank line after the header")
	}
	return strings.Split(head, "\n"), body, nil
}

// ParseCommit accepts exactly: tree, parent*, author, committer, at most
// one gpgsig (its block goes on in lines starting with a space), a blank
// line, the message. gpgsig-sha256, mergetag, encoding and any other
// header are refused.
func ParseCommit(raw string) (*Commit, error) {
	lines, body, err := splitObject(raw)
	if err != nil {
		return nil, err
	}
	c := &Commit{Message: body}
	i := 0
	next := func(key string) (string, bool) {
		if i < len(lines) && strings.HasPrefix(lines[i], key+" ") {
			i++
			return lines[i-1][len(key)+1:], true
		}
		return "", false
	}
	v, ok := next("tree")
	if !ok || !hashRe.MatchString(v) {
		return nil, errors.New("no valid tree line")
	}
	hlen := len(v)
	for {
		p, ok := next("parent")
		if !ok {
			break
		}
		if len(p) != hlen || !hashRe.MatchString(p) {
			return nil, errors.New("malformed parent line")
		}
	}
	for _, key := range []string{"author", "committer"} {
		v, ok := next(key)
		if !ok {
			return nil, fmt.Errorf("no %s line", key)
		}
		p, err := parsePerson(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		if key == "author" {
			c.Author = p
		} else {
			c.Committer = p
		}
	}
	if v, ok := next("gpgsig"); ok {
		block := []string{v}
		for i < len(lines) && strings.HasPrefix(lines[i], " ") {
			block = append(block, lines[i][1:])
			i++
		}
		c.Signature = strings.Join(block, "\n") + "\n"
	}
	if i != len(lines) {
		return nil, fmt.Errorf("header not allowed: %q", printable(strings.SplitN(lines[i], " ", 2)[0]))
	}
	return c, nil
}

// Tag is a parsed tag object.
type Tag struct {
	Object, Type, Name string
	Tagger             Person
	Signature          string // armored, "" if unsigned
	Message            string
}

// ParseTag accepts exactly: object, type, tag, tagger, a blank line, the
// message, and the signature block from the last BEGIN line (as git and
// gpg read it) to the end.
func ParseTag(raw string) (*Tag, error) {
	lines, body, err := splitObject(raw)
	if err != nil {
		return nil, err
	}
	if len(lines) != 4 {
		return nil, errors.New("tag header must be object, type, tag, tagger")
	}
	t := &Tag{}
	for n, key := range []string{"object", "type", "tag", "tagger"} {
		v, ok := strings.CutPrefix(lines[n], key+" ")
		if !ok {
			return nil, errors.New("tag header must be object, type, tag, tagger")
		}
		switch key {
		case "object":
			if !hashRe.MatchString(v) {
				return nil, errors.New("malformed object line")
			}
			t.Object = v
		case "type":
			if v != "commit" && v != "tag" && v != "tree" && v != "blob" {
				return nil, errors.New("malformed type line")
			}
			t.Type = v
		case "tag":
			if !tagNameRe.MatchString(v) {
				return nil, errors.New("malformed tag line")
			}
			t.Name = v
		case "tagger":
			if t.Tagger, err = parsePerson(v); err != nil {
				return nil, fmt.Errorf("tagger: %w", err)
			}
		}
	}
	t.Message = body
	if i := strings.LastIndex("\n"+body, "\n"+sigBegin+"\n"); i >= 0 {
		t.Message, t.Signature = body[:i], body[i:]
	}
	return t, nil
}

// ParseArmor checks that block is exactly an ASCII-armored signature:
// BEGIN line, a blank line (no armor headers such as Comment:, which are
// not signed), base64 lines (only the last may be padded), an optional
// checksum line that must match, the END line, nothing after it. It
// returns the decoded bytes.
func ParseArmor(block string) ([]byte, error) {
	lines := strings.Split(strings.TrimSuffix(block, "\n"), "\n")
	if len(lines) < 4 || lines[0] != sigBegin || lines[1] != "" || lines[len(lines)-1] != sigEnd {
		return nil, errors.New("signature is not BEGIN, blank line, data, END (armor headers or text after END?)")
	}
	data := lines[2 : len(lines)-1]
	var crc string
	if n := len(data); n > 0 && crcLine.MatchString(data[n-1]) {
		crc, data = data[n-1][1:], data[:n-1]
	}
	if len(data) == 0 {
		return nil, errors.New("signature has no data")
	}
	for i, l := range data {
		if !base64Line.MatchString(l) || len(l) > 76 || (strings.HasSuffix(l, "=") && i != len(data)-1) {
			return nil, errors.New("signature data line malformed")
		}
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(strings.Join(data, ""))
	if err != nil {
		return nil, errors.New("signature data is not valid base64")
	}
	if crc != "" {
		want, err := base64.StdEncoding.Strict().DecodeString(crc)
		if err != nil || len(want) != 3 || crc24(raw) != uint32(want[0])<<16|uint32(want[1])<<8|uint32(want[2]) {
			return nil, errors.New("signature checksum does not match")
		}
	}
	return raw, nil
}

// crc24 is the OpenPGP armor checksum (RFC 4880, 6.1).
func crc24(b []byte) uint32 {
	crc := uint32(0xB704CE)
	for _, x := range b {
		crc ^= uint32(x) << 16
		for i := 0; i < 8; i++ {
			crc <<= 1
			if crc&0x1000000 != 0 {
				crc ^= 0x1864CFB
			}
		}
	}
	return crc & 0xFFFFFF
}
