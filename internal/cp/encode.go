package cp

import (
	"sync"
	"unicode/utf8"
)

// utf8Flag is the collation flag of the _UTF8 collations, whose varchar data
// is UTF-8 rather than a code page.
const utf8Flag = 1 << 26

// IsUTF8 reports whether the collation stores varchar data as UTF-8.
func (c Collation) IsUTF8() bool {
	return c.LcidAndFlags&utf8Flag != 0
}

// encoders holds the reverse of each code page's map, built on first use.
var encoders sync.Map // *charsetMap -> map[rune]uint16

// reverse maps each character the code page holds to its code: one byte below
// 0x100, else a double byte character as lead<<8 | trail. When several codes
// decode to one character the single byte, then the lowest code, wins.
func (cm *charsetMap) reverse() map[rune]uint16 {
	if m, ok := encoders.Load(cm); ok {
		return m.(map[rune]uint16)
	}
	m := make(map[rune]uint16, 256+len(cm.db))
	for b, r := range cm.sb {
		if r < 0 || r == utf8.RuneError {
			continue
		}
		if _, dup := m[r]; !dup {
			m[r] = uint16(b)
		}
	}
	for code, r := range cm.db {
		if r == utf8.RuneError {
			continue
		}
		if prev, dup := m[r]; !dup || prev > 0xff && uint16(code) < prev { //nolint:gosec // double byte codes fit 16 bits
			m[r] = uint16(code) //nolint:gosec // double byte codes fit 16 bits
		}
	}
	got, _ := encoders.LoadOrStore(cm, m)
	return got.(map[rune]uint16)
}

// UTF8ToCharset appends s to dst in the collation's encoding: unchanged for a
// _UTF8 collation, else in its code page. ok is false when s is not valid
// UTF-8 or holds a character the code page cannot represent, which a server
// conversion would silently replace with '?'.
func UTF8ToCharset(dst []byte, col Collation, s string) (out []byte, ok bool) {
	if col.IsUTF8() {
		return append(dst, s...), utf8.ValidString(s)
	}
	i := 0
	for i < len(s) && s[i] < utf8.RuneSelf {
		i++
	}
	dst = append(dst, s[:i]...)
	if i == len(s) {
		return dst, true
	}
	cm := collation2charset(col)
	if cm == nil {
		// A Unicode-only collation has no code page for anything past ASCII.
		return dst, false
	}
	rev := cm.reverse()
	for _, r := range s[i:] {
		if r < utf8.RuneSelf {
			dst = append(dst, byte(r))
			continue
		}
		if r == utf8.RuneError {
			// Invalid UTF-8, or a literal U+FFFD no code page holds.
			return dst, false
		}
		code, found := rev[r]
		if !found {
			return dst, false
		}
		if code > 0xff {
			dst = append(dst, byte(code>>8), byte(code))
		} else {
			dst = append(dst, byte(code))
		}
	}
	return dst, true
}
