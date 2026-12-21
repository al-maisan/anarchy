// SPDX-License-Identifier: AGPL-3.0-or-later

package gate

import (
	"errors"
	"fmt"
)

// CheckSignaturePacket accepts exactly one OpenPGP v4 signature packet
// (RFC 4880, 5.2.3) of type binary document, with every byte accounted for:
// subpackets only creation time (2), expiry (3), issuer key ID (16) and
// issuer fingerprint (33), each at most once and of its exact size, then the
// hash prefix and the algorithm's MPIs. Other subpackets carry text inside
// the signed data, where no scan sees it: notations, policy URL, signer's
// user ID, an embedded key block. The critical bit is ignored for the type.
func CheckSignaturePacket(b []byte) error {
	body, rest, err := packet(b)
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return errors.New("signature: more than one packet")
	}
	r := reader{b: body}
	if r.u8() != 4 {
		return errors.New("signature: not a v4 signature")
	}
	if r.u8() != 0x00 {
		return errors.New("signature: not a binary document signature")
	}
	algo := r.u8()
	r.u8() // hash algorithm
	seen := map[byte]bool{}
	for area := 0; area < 2; area++ {
		sub := reader{b: r.n(int(r.u16()))}
		for sub.err == nil && len(sub.b) > 0 {
			l := sub.subLen()
			if l < 1 {
				return errors.New("signature: empty subpacket")
			}
			d := sub.n(l)
			if sub.err != nil {
				break
			}
			t := d[0] & 0x7f
			want, ok := map[byte]int{2: 4, 3: 4, 16: 8, 33: 21}[t]
			if !ok {
				return fmt.Errorf("signature: subpacket %d not allowed (notation, policy URL, user ID, key block, ...)", t)
			}
			if len(d)-1 != want || seen[t] || (t == 33 && d[1] != 4) {
				return fmt.Errorf("signature: subpacket %d malformed or repeated", t)
			}
			seen[t] = true
		}
		if sub.err != nil {
			return sub.err
		}
	}
	if !seen[2] {
		return errors.New("signature: no creation time")
	}
	r.n(2) // hash prefix
	mpis := map[byte]int{1: 1, 3: 1, 17: 2, 19: 2, 22: 2}[algo]
	if mpis == 0 {
		return fmt.Errorf("signature: public-key algorithm %d not allowed", algo)
	}
	for i := 0; i < mpis; i++ {
		bits := int(r.u16())
		r.n((bits + 7) / 8)
	}
	if r.err != nil {
		return r.err
	}
	if len(r.b) != 0 {
		return errors.New("signature: trailing bytes in the packet")
	}
	return nil
}

// packet splits off the first packet; it must be a signature packet (tag 2)
// with a definite length.
func packet(b []byte) (body, rest []byte, err error) {
	r := reader{b: b}
	h := r.u8()
	if h&0x80 == 0 {
		return nil, nil, errors.New("signature: not an OpenPGP packet")
	}
	var tag byte
	var l int
	if h&0x40 != 0 { // new format
		tag = h & 0x3f
		o := int(r.u8())
		switch {
		case o < 192:
			l = o
		case o < 224:
			l = (o-192)<<8 + int(r.u8()) + 192
		case o == 255:
			l = int(r.u32())
		default:
			return nil, nil, errors.New("signature: partial packet lengths not allowed")
		}
	} else { // old format
		tag = (h >> 2) & 0x0f
		switch h & 3 {
		case 0:
			l = int(r.u8())
		case 1:
			l = int(r.u16())
		case 2:
			l = int(r.u32())
		default:
			return nil, nil, errors.New("signature: indeterminate packet length")
		}
	}
	if tag != 2 {
		return nil, nil, fmt.Errorf("signature: packet type %d, want a signature", tag)
	}
	body = r.n(l)
	if r.err != nil {
		return nil, nil, r.err
	}
	return body, r.b, nil
}

// reader reads big-endian fields; after the first short read every result
// is zero and err is set.
type reader struct {
	b   []byte
	err error
}

func (r *reader) n(k int) []byte {
	if r.err != nil || k < 0 || k > len(r.b) {
		if r.err == nil {
			r.err = errors.New("signature: truncated packet")
		}
		r.b = nil
		return nil
	}
	out := r.b[:k]
	r.b = r.b[k:]
	return out
}

func (r *reader) u8() byte {
	if b := r.n(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *reader) u16() uint16 {
	if b := r.n(2); b != nil {
		return uint16(b[0])<<8 | uint16(b[1])
	}
	return 0
}

func (r *reader) u32() uint32 {
	if b := r.n(4); b != nil {
		return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	}
	return 0
}

// subLen reads a subpacket length (RFC 4880, 5.2.3.1).
func (r *reader) subLen() int {
	o := int(r.u8())
	switch {
	case o < 192:
		return o
	case o < 255:
		return (o-192)<<8 + int(r.u8()) + 192
	default:
		return int(r.u32())
	}
}
