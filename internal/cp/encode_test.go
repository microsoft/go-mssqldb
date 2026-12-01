package cp

import (
	"testing"
)

func TestUTF8ToCharsetRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name string
		col  Collation
		s    string
	}{
		{"cp1252", Collation{SortId: 52}, "héllo € ÿ"},
		{"cp1253", Collation{LcidAndFlags: 0x0408}, "αβγ Ω"},
		{"cp1251", Collation{LcidAndFlags: 0x0419}, "привет"},
		{"cp932", Collation{LcidAndFlags: 0x0411}, "日本語ｱ abc"},
		{"cp936", Collation{LcidAndFlags: 0x0804}, "中文"},
		{"ascii", Collation{SortId: 52}, "plain ascii"},
		{"empty", Collation{SortId: 52}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, ok := UTF8ToCharset(nil, tc.col, tc.s)
			if !ok {
				t.Fatalf("UTF8ToCharset(%q) not representable", tc.s)
			}
			if got := CharsetToUTF8(tc.col, b); got != tc.s {
				t.Fatalf("round trip %q -> % x -> %q", tc.s, b, got)
			}
		})
	}
}

func TestUTF8ToCharsetRejects(t *testing.T) {
	for _, tc := range []struct {
		name string
		col  Collation
		s    string
	}{
		{"cjk in cp1252", Collation{SortId: 52}, "a日"},
		{"emoji in cp1252", Collation{SortId: 52}, "😀"},
		{"invalid utf8", Collation{SortId: 52}, "a\xffb"},
		{"replacement char", Collation{SortId: 52}, "�"},
		{"unicode-only lcid", Collation{LcidAndFlags: 0x0439}, "é"},
		{"invalid utf8 under utf8 collation", Collation{LcidAndFlags: utf8Flag | 0x0409}, "a\xff"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if b, ok := UTF8ToCharset(nil, tc.col, tc.s); ok {
				t.Fatalf("UTF8ToCharset(%q) = % x, want not representable", tc.s, b)
			}
		})
	}
}

func TestUTF8ToCharsetUTF8Collation(t *testing.T) {
	col := Collation{LcidAndFlags: utf8Flag | 0x0409}
	b, ok := UTF8ToCharset([]byte("x"), col, "héllo😀")
	if !ok || string(b) != "xhéllo😀" {
		t.Fatalf("got %q %v", b, ok)
	}
}

// Every code page maps ASCII to itself, which the encoder's fast path and
// CharsetToUTF8's rely on.
func TestCodePagesKeepASCII(t *testing.T) {
	for _, cm := range []*charsetMap{getcp437(), getcp850(), getcp874(), getcp932(), getcp936(), getcp949(), getcp950(),
		getcp1250(), getcp1251(), getcp1252(), getcp1253(), getcp1254(), getcp1255(), getcp1256(), getcp1257(), getcp1258()} {
		for b := range 0x80 {
			if cm.sb[b] != rune(b) {
				t.Fatalf("byte %#x maps to %#x", b, cm.sb[b])
			}
		}
	}
}
