package mssql

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/golang-sql/sqlexp"
	"github.com/microsoft/go-mssqldb/aecmk"
	"github.com/microsoft/go-mssqldb/internal/cp"
	"github.com/microsoft/go-mssqldb/internal/github.com/swisscom/mssql-always-encrypted/pkg/algorithms"
	"github.com/microsoft/go-mssqldb/internal/github.com/swisscom/mssql-always-encrypted/pkg/encryption"
	"github.com/microsoft/go-mssqldb/internal/github.com/swisscom/mssql-always-encrypted/pkg/keys"
	"github.com/microsoft/go-mssqldb/msdsn"
)

// rawBuf wraps a token stream in a final read buffer, as the type reader tests do.
func rawBuf(stream []byte) *tdsBuffer {
	return &tdsBuffer{packetSize: len(stream), rbuf: stream, rsize: len(stream), final: true}
}

func le16(v uint16) []byte { return binary.LittleEndian.AppendUint16(nil, v) }
func le32(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }
func le64(v uint64) []byte { return binary.LittleEndian.AppendUint64(nil, v) }

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// readRawValue reads one value with the reader a column of type ti gets.
func readRawValue(r *tdsBuffer, ti *typeInfo, row *RawRow) bool {
	return rawValueReaderFor(ti)(r, ti, row)
}

func utf16le(s string) []byte {
	var out []byte
	for _, u := range utf16.Encode([]rune(s)) {
		out = binary.LittleEndian.AppendUint16(out, u)
	}
	return out
}

func TestReadRawValue(t *testing.T) {
	tests := []struct {
		name     string
		ti       typeInfo
		stream   []byte
		wantNull bool
		want     []byte
	}{
		{"null type", typeInfo{TypeId: typeNull}, nil, true, nil},
		{"int4", typeInfo{TypeId: typeInt4, Size: 4}, le32(42), false, le32(42)},
		{"int8", typeInfo{TypeId: typeInt8, Size: 8}, le64(7), false, le64(7)},
		{"intn value", typeInfo{TypeId: typeIntN, Size: 4}, cat([]byte{4}, le32(9)), false, le32(9)},
		{"intn null", typeInfo{TypeId: typeIntN, Size: 4}, []byte{0}, true, nil},
		{"decimaln", typeInfo{TypeId: typeDecimalN, Size: 9, Prec: 15, Scale: 2}, cat([]byte{9, 1}, le64(12345)), false, cat([]byte{1}, le64(12345))},
		{"daten", typeInfo{TypeId: typeDateN, Size: 3}, []byte{3, 0x01, 0x02, 0x03}, false, []byte{0x01, 0x02, 0x03}},
		{"datetime2n", typeInfo{TypeId: typeDateTime2N, Size: 8, Scale: 7}, cat([]byte{8}, le64(1)), false, le64(1)},
		{"guid", typeInfo{TypeId: typeGuid, Size: 16}, cat([]byte{16}, bytes.Repeat([]byte{0xab}, 16)), false, bytes.Repeat([]byte{0xab}, 16)},
		{"bigvarchar", typeInfo{TypeId: typeBigVarChar, Size: 10}, cat(le16(3), []byte("abc")), false, []byte("abc")},
		{"bigvarchar empty", typeInfo{TypeId: typeBigVarChar, Size: 10}, le16(0), false, []byte{}},
		{"bigvarchar null", typeInfo{TypeId: typeBigVarChar, Size: 10}, le16(0xffff), true, nil},
		{"nvarchar", typeInfo{TypeId: typeNVarChar, Size: 20}, cat(le16(4), utf16le("hé")), false, utf16le("hé")},
		{"plp known", typeInfo{TypeId: typeBigVarBin, Size: 0xffff}, cat(le64(5), le32(2), []byte("ab"), le32(3), []byte("cde"), le32(0)), false, []byte("abcde")},
		{"plp unknown", typeInfo{TypeId: typeNVarChar, Size: 0xffff}, cat(le64(_UNKNOWN_PLP_LEN), le32(2), utf16le("x"), le32(0)), false, utf16le("x")},
		{"plp null", typeInfo{TypeId: typeXml}, le64(_PLP_NULL), true, nil},
		{"plp empty", typeInfo{TypeId: typeUdt, Size: 892}, cat(le64(0), le32(0)), false, []byte{}},
		{"text", typeInfo{TypeId: typeText}, cat([]byte{2, 0xee, 0xee}, le64(99), le32(2), []byte("hi")), false, []byte("hi")},
		{"text null pointer", typeInfo{TypeId: typeImage}, []byte{0}, true, nil},
		{"text null length", typeInfo{TypeId: typeNText}, cat([]byte{1, 0xee}, le64(0), le32(0xffffffff)), true, nil},
		{"variant", typeInfo{TypeId: typeVariant}, cat(le32(6), []byte{typeInt4, 0}, le32(5)), false, cat([]byte{typeInt4, 0}, le32(5))},
		{"variant null", typeInfo{TypeId: typeVariant}, le32(0), true, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var row RawRow
			row.reset(1, false)
			r := rawBuf(tt.stream)
			null := readRawValue(r, &tt.ti, &row)
			row.end(0, null)
			v, ok := row.Value(0)
			if ok == tt.wantNull {
				t.Fatalf("null = %v, want %v", !ok, tt.wantNull)
			}
			if ok && !bytes.Equal(v, tt.want) {
				t.Fatalf("value = %x, want %x", v, tt.want)
			}
			if r.rpos != len(tt.stream) {
				t.Fatalf("consumed %d of %d bytes", r.rpos, len(tt.stream))
			}
		})
	}
}

// TestReadRawValueMatchesReader checks that the raw bytes are the input the
// driver's own readers decode, so a consumer decoding them sees what Scan sees.
func TestReadRawValueMatchesReader(t *testing.T) {
	tests := []struct {
		name   string
		ti     typeInfo
		stream []byte
	}{
		{"decimaln", typeInfo{TypeId: typeDecimalN, Size: 17, Prec: 38, Scale: 10}, cat([]byte{17, 0}, le64(0x0123456789abcdef), le64(0x0fedcba9))},
		{"varchar", typeInfo{TypeId: typeBigVarChar, Size: 20, Collation: cp.Collation{LcidAndFlags: 0x0409, SortId: 52}}, cat(le16(5), []byte("caf\xe9!"))},
		{"nvarchar", typeInfo{TypeId: typeNVarChar, Size: 40}, cat(le16(10), utf16le("日本語 x"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ti := tt.ti
			ti.Buffer = make([]byte, ti.Size)
			switch ti.TypeId {
			case typeDecimalN:
				ti.Reader = readByteLenTypeWithEncoding
			default:
				ti.Reader = readShortLenType
			}
			want := ti.Reader(&ti, rawBuf(tt.stream), nil, defaultEncoding())

			var row RawRow
			row.reset(1, false)
			row.end(0, readRawValue(rawBuf(tt.stream), &tt.ti, &row))
			v, _ := row.Value(0)
			col := RawColumn{Type: TDSType(ti.TypeId), ti: ti}
			var got interface{}
			switch ti.TypeId {
			case typeDecimalN:
				got = decodeDecimal(ti.Prec, ti.Scale, v)
			default:
				s, err := col.DecodeString(v)
				if err != nil {
					t.Fatal(err)
				}
				got = s
			}
			if !equalValue(got, want) {
				t.Fatalf("raw decodes to %v, reader returned %v", got, want)
			}
		})
	}
}

func equalValue(a, b interface{}) bool {
	if ab, ok := a.([]byte); ok {
		bb, ok := b.([]byte)
		return ok && bytes.Equal(ab, bb)
	}
	return a == b
}

func defaultEncoding() msdsn.EncodeParameters { return msdsn.EncodeParameters{} }

func TestReadRawValueMalformed(t *testing.T) {
	tests := []struct {
		name   string
		ti     typeInfo
		stream []byte
		want   string
	}{
		{"bytelen over declared", typeInfo{TypeId: typeIntN, Size: 4}, cat([]byte{8}, le64(1)), "Invalid length 8"},
		{"shortlen over declared", typeInfo{TypeId: typeBigVarChar, Size: 2}, cat(le16(3), []byte("abc")), "Invalid length 3"},
		{"plp over max", typeInfo{TypeId: typeBigVarBin, Size: 0xffff}, le64(_MAX_PLP_LEN + 1), "exceeds the maximum LOB size"},
		{"plp chunks over max", typeInfo{TypeId: typeBigVarBin, Size: 0xffff}, cat(le64(_UNKNOWN_PLP_LEN), le32(0xffffffff)), "exceeds the maximum LOB size"},
		{"plp truncated", typeInfo{TypeId: typeBigVarBin, Size: 0xffff}, cat(le64(4), le32(4), []byte("ab")), "Unexpected end of stream"},
		{"plp short of advertised", typeInfo{TypeId: typeBigVarBin, Size: 0xffff}, cat(le64(4), le32(2), []byte("ab"), le32(0)), "ended after 2 bytes"},
		{"plp over advertised", typeInfo{TypeId: typeBigVarBin, Size: 0xffff}, cat(le64(1), le32(2), []byte("ab"), le32(0)), "exceed the advertised length"},
		{"text negative", typeInfo{TypeId: typeText}, cat([]byte{1, 0}, le64(0), le32(0xfffffffe)), "Invalid text/image length"},
		{"variant short", typeInfo{TypeId: typeVariant}, le32(1), "Invalid sql_variant length"},
		{"variant long", typeInfo{TypeId: typeVariant}, le32(maxVariantLen + 1), "Invalid sql_variant length"},
		{"unknown type", typeInfo{TypeId: typeTvp}, nil, "Invalid typeid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				p := recover()
				if p == nil {
					t.Fatal("no panic for malformed stream")
				}
				if !strings.Contains(fmtPanic(p), tt.want) {
					t.Fatalf("panic %v, want it to mention %q", p, tt.want)
				}
			}()
			var row RawRow
			row.reset(1, false)
			readRawValue(rawBuf(tt.stream), &tt.ti, &row)
		})
	}
}

func fmtPanic(p interface{}) string {
	if err, ok := p.(error); ok {
		return err.Error()
	}
	return ""
}

// recordingHandler keeps copies of what a RawRowHandler receives.
type recordingHandler struct {
	cols      []RawColumn
	rows      [][]interface{} // []byte copies, or nil for NULL
	failCols  error
	failRow   int // fail on this row number (1-based); 0 never
	panicRow  int
	rowsCalls int
}

func (h *recordingHandler) Columns(cols []RawColumn) error {
	h.cols = append([]RawColumn(nil), cols...)
	return h.failCols
}

func (h *recordingHandler) Row(row *RawRow) error {
	h.rowsCalls++
	if h.rowsCalls == h.panicRow {
		panic("boom")
	}
	if h.rowsCalls == h.failRow {
		return errors.New("stop")
	}
	vals := make([]interface{}, row.Len())
	for i := range vals {
		if v, ok := row.Value(i); ok {
			vals[i] = append([]byte(nil), v...)
		}
	}
	h.rows = append(h.rows, vals)
	return nil
}

// rawResponse builds a reply packet: two columns (int NOT NULL, varchar(10)
// NULL), one ROW, one NBCROW with the varchar NULL, and a final DONE.
func rawResponse() []byte {
	colName := func(s string) []byte { return cat([]byte{byte(len(s))}, utf16le(s)) }
	meta := cat(
		[]byte{byte(tokenColMetadata)}, le16(2),
		le32(0), le16(0), []byte{typeInt4}, colName("id"),
		le32(0), le16(colFlagNullable), []byte{typeBigVarChar}, le16(10), le32(0x0409), []byte{52}, colName("name"),
	)
	row := cat([]byte{byte(tokenRow)}, le32(1), le16(3), []byte("abc"))
	nbc := cat([]byte{byte(tokenNbcRow), 0x02}, le32(2))
	done := cat([]byte{byte(tokenDone)}, le16(doneCount), le16(0), le64(2))
	stream := cat(meta, row, nbc, done)

	packet := make([]byte, 8, 8+len(stream))
	packet[0] = byte(packReply)
	packet[1] = 0x01
	binary.BigEndian.PutUint16(packet[2:], uint16(8+len(stream)))
	packet[6] = 1
	return append(packet, stream...)
}

func runRaw(t *testing.T, h RawRowHandler) []tokenStruct {
	t.Helper()
	sess := &tdsSession{buf: newTdsBuffer(defaultPacketSize, closableBuffer{bytes.NewBuffer(rawResponse())})}
	ch := make(chan tokenStruct, 16)
	processSingleResponse(context.Background(), sess, ch, outputs{raw: &rawReader{handler: h}})
	var toks []tokenStruct
	for tok := range ch {
		toks = append(toks, tok)
	}
	return toks
}

func TestProcessSingleResponseRawRows(t *testing.T) {
	h := &recordingHandler{}
	toks := runRaw(t, h)

	if len(h.cols) != 2 {
		t.Fatalf("columns = %d, want 2", len(h.cols))
	}
	id, name := h.cols[0], h.cols[1]
	if id.Name != "id" || id.Type != TDSInt4 || id.Size != 4 || id.Nullable {
		t.Fatalf("id column = %+v", id)
	}
	if name.Name != "name" || name.Type != TDSBigVarChar || name.Size != 10 || !name.Nullable ||
		name.Collation != (Collation{LcidAndFlags: 0x0409, SortID: 52}) {
		t.Fatalf("name column = %+v", name)
	}
	want := [][]interface{}{{le32(1), []byte("abc")}, {le32(2), nil}}
	if len(h.rows) != len(want) {
		t.Fatalf("rows = %d, want %d", len(h.rows), len(want))
	}
	for i := range want {
		for c := range want[i] {
			if !equalValue(h.rows[i][c], want[i][c]) && !(h.rows[i][c] == nil && want[i][c] == nil) {
				t.Fatalf("row %d col %d = %v, want %v", i, c, h.rows[i][c], want[i][c])
			}
		}
	}
	// The channel carries the columns and DONE, but no rows.
	for _, tok := range toks {
		switch tok.(type) {
		case []interface{}:
			t.Fatal("a row was sent on the token channel")
		case error:
			t.Fatalf("unexpected error token %v", tok)
		}
	}
	if _, ok := toks[0].([]columnStruct); !ok {
		t.Fatalf("first token %T, want the columns", toks[0])
	}
}

func TestProcessSingleResponseRawRowsHandlerFailure(t *testing.T) {
	tests := []struct {
		name  string
		h     *recordingHandler
		want  string
		calls int // Row calls expected
	}{
		{"row error", &recordingHandler{failRow: 1}, "stop", 1},
		{"row panic", &recordingHandler{panicRow: 1}, "panic: boom", 1},
		{"columns error", &recordingHandler{failCols: errors.New("no")}, "no", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toks := runRaw(t, tt.h)
			var errs []error
			sawDone := false
			for i, tok := range toks {
				switch tok := tok.(type) {
				case error:
					errs = append(errs, tok)
					if i == 0 {
						t.Fatal("error sent before the columns")
					}
				case doneStruct:
					sawDone = true
				}
			}
			if len(errs) != 1 {
				t.Fatalf("error tokens = %v, want exactly one", errs)
			}
			var he *RawRowsHandlerError
			if !errors.As(errs[0], &he) || !strings.Contains(errs[0].Error(), tt.want) {
				t.Fatalf("error = %v, want a handler error mentioning %q", errs[0], tt.want)
			}
			if !sawDone {
				t.Fatal("stream not read through to DONE after the handler failed")
			}
			if tt.h.rowsCalls != tt.calls {
				t.Fatalf("handler called for %d rows, want %d", tt.h.rowsCalls, tt.calls)
			}
		})
	}
}

func TestCheckNamedValueRawRows(t *testing.T) {
	c := &Conn{}
	if err := c.CheckNamedValue(&driver.NamedValue{Value: RawRows{}}); err == nil || err == driver.ErrRemoveArgument {
		t.Fatalf("RawRows without a handler: err = %v, want an error", err)
	}
	// As database/sql does: RawRows first, removed, and the next argument
	// checked in its slot.
	h := &recordingHandler{}
	args := make([]driver.NamedValue, 2)
	args[0] = driver.NamedValue{Ordinal: 1, Value: RawRows{Handler: h}}
	if err := c.CheckNamedValue(&args[0]); err != driver.ErrRemoveArgument {
		t.Fatalf("err = %v, want driver.ErrRemoveArgument", err)
	}
	if c.outs.raw != nil {
		t.Fatal("handler installed before the request started")
	}
	args = args[:1]
	args[0] = driver.NamedValue{Ordinal: 1, Value: int64(5)}
	if err := c.CheckNamedValue(&args[0]); err != nil {
		t.Fatal(err)
	}
	c.takeOptions(args)
	if c.outs.raw == nil || c.outs.raw.handler != h {
		t.Fatal("handler not installed for its request")
	}
}

// TestRawRowsNotLeakedByFailedValidation checks that a RawRows option whose
// request failed argument validation, and so never started, does not reach the
// connection's next request.
func TestRawRowsNotLeakedByFailedValidation(t *testing.T) {
	c := &Conn{}
	failed := []driver.NamedValue{{Ordinal: 1, Value: RawRows{Handler: &recordingHandler{}}}}
	if err := c.CheckNamedValue(&failed[0]); err != driver.ErrRemoveArgument {
		t.Fatal(err)
	}
	// database/sql stops here when a later argument fails conversion.
	for _, next := range [][]driver.NamedValue{nil, make([]driver.NamedValue, 1)} {
		c.takeOptions(next)
		if c.outs.raw != nil {
			t.Fatal("handler from a failed request installed for the next one")
		}
	}

	// Likewise a ReturnMessage: a later query with RawRows alone must not
	// see it and fail as if both were given.
	msg := []driver.NamedValue{{Ordinal: 1, Value: &sqlexp.ReturnMessage{}}}
	if err := c.CheckNamedValue(&msg[0]); err != driver.ErrRemoveArgument {
		t.Fatal(err)
	}
	next := make([]driver.NamedValue, 1)
	next[0] = driver.NamedValue{Ordinal: 1, Value: RawRows{Handler: &recordingHandler{}}}
	if err := c.CheckNamedValue(&next[0]); err != driver.ErrRemoveArgument {
		t.Fatal(err)
	}
	c.takeOptions(next[:0])
	if c.outs.msgq != nil || c.outs.raw == nil {
		t.Fatalf("outputs after a failed ReturnMessage request: msgq %v, raw %v", c.outs.msgq, c.outs.raw)
	}
}

func TestExecRejectsRawRows(t *testing.T) {
	c := &Conn{connectionGood: true}
	c.outs.raw = &rawReader{handler: &recordingHandler{}}
	s := &Stmt{c: c}
	if _, err := s.exec(context.Background(), nil); err != ErrRawRowsExec {
		t.Fatalf("err = %v, want ErrRawRowsExec", err)
	}
}

func TestQueryRejectsRawRowsWithReturnMessage(t *testing.T) {
	c := &Conn{connectionGood: true}
	c.outs.raw = &rawReader{handler: &recordingHandler{}}
	c.outs.msgq = &sqlexp.ReturnMessage{}
	s := &Stmt{c: c}
	if _, err := s.queryContext(context.Background(), nil); err != ErrRawRowsReturnMessage {
		t.Fatalf("err = %v, want ErrRawRowsReturnMessage", err)
	}
}

func TestRawColumnDecodeString(t *testing.T) {
	varchar := RawColumn{Name: "v", Type: TDSBigVarChar, ti: typeInfo{Collation: cp.Collation{LcidAndFlags: 0x0409, SortId: 52}}}
	if s, err := varchar.DecodeString([]byte("caf\xe9")); err != nil || s != "café" {
		t.Fatalf("varchar = %q, %v", s, err)
	}
	nvarchar := RawColumn{Name: "n", Type: TDSNVarChar}
	if s, err := nvarchar.DecodeString(utf16le("日本")); err != nil || s != "日本" {
		t.Fatalf("nvarchar = %q, %v", s, err)
	}
	utf8col := RawColumn{Name: "u", Type: TDSBigVarChar, ti: typeInfo{Collation: cp.Collation{LcidAndFlags: 0x0409 | 1<<26, SortId: 0}}}
	if s, err := utf8col.DecodeString([]byte("caf\xc3\xa9")); err != nil || s != "café" {
		t.Fatalf("_UTF8 varchar = %q, %v", s, err)
	}
	bounded := RawColumn{Name: "b", Type: TDSBigVarChar, ti: typeInfo{TypeId: typeBigVarChar, Size: 2, Collation: cp1252}}
	if _, err := bounded.DecodeString([]byte("abc")); err == nil {
		t.Fatal("varchar(2) decoded a 3-byte value")
	}
	if s, err := bounded.DecodeString([]byte("a")); err != nil || s != "a" {
		t.Fatalf("varchar(2) = %q, %v", s, err)
	}
	if _, err := (&RawColumn{Name: "i", Type: TDSInt4}).DecodeString(nil); err == nil {
		t.Fatal("decoding an int column as a string succeeded")
	}
}

func TestRawRowsHandlerErrorUnwraps(t *testing.T) {
	cause := errors.New("cause")
	err := error(&RawRowsHandlerError{Err: cause})
	if !errors.Is(err, cause) {
		t.Fatal("handler error does not unwrap to its cause")
	}
	var he *RawRowsHandlerError
	if !errors.As(fmt.Errorf("wrapped: %w", err), &he) || he.Err != cause {
		t.Fatal("handler error not found with errors.As")
	}
}

func TestRawColumnsDescribeLargeTypes(t *testing.T) {
	h := &recordingHandler{}
	rr := &rawReader{handler: h}
	cols := []columnStruct{
		{ColName: "doc", ti: typeInfo{TypeId: typeNVarChar, Size: 0xffff}},
		{ColName: "node", ti: typeInfo{TypeId: typeUdt, Size: 892, UdtInfo: udtInfo{TypeName: "hierarchyid"}}},
	}
	if err := rr.columns(cols, defaultEncoding()); err != nil {
		t.Fatal(err)
	}
	if h.cols[0].Size != -1 {
		t.Fatalf("nvarchar(max) size = %d, want -1", h.cols[0].Size)
	}
	if h.cols[1].Size != -1 || h.cols[1].UDTTypeName != "hierarchyid" {
		t.Fatalf("udt column = %+v", h.cols[1])
	}
	// A failed handler is not called again.
	rr.failed = true
	h.cols = nil
	if err := rr.columns(cols, defaultEncoding()); err != nil || h.cols != nil {
		t.Fatalf("failed handler called again: err %v, cols %v", err, h.cols)
	}
}

// aeKeyProvider returns a fixed column encryption key.
type aeKeyProvider struct{ cek []byte }

func (p aeKeyProvider) DecryptColumnEncryptionKey(context.Context, string, string, []byte) ([]byte, error) {
	return p.cek, nil
}
func (aeKeyProvider) EncryptColumnEncryptionKey(context.Context, string, string, []byte) ([]byte, error) {
	return nil, nil
}
func (aeKeyProvider) SignColumnMasterKeyMetadata(context.Context, string, bool) ([]byte, error) {
	return nil, nil
}
func (aeKeyProvider) VerifyColumnMasterKeyMetadata(context.Context, string, bool) (*bool, error) {
	return nil, nil
}
func (aeKeyProvider) KeyLifetime() *time.Duration { return nil }

// TestRawRowsAlwaysEncrypted checks that an encrypted column's value reaches
// the handler as plaintext and its NULL as NULL, and that a value that fails
// to decrypt ends the response.
func TestRawRowsAlwaysEncrypted(t *testing.T) {
	cek := bytes.Repeat([]byte{7}, 32)
	alg := algorithms.NewAeadAes256CbcHmac256Algorithm(keys.NewAeadAes256CbcHmac256(cek), encryption.Deterministic, 1)
	ciphertext, err := alg.Encrypt(le32(42))
	if err != nil {
		t.Fatal(err)
	}
	newSession := func() *tdsSession {
		return &tdsSession{aeSettings: &alwaysEncryptedSettings{keyProviders: aecmk.ColumnEncryptionKeyProviderMap{
			"TEST": aecmk.NewCekProvider(aeKeyProvider{cek}),
		}}}
	}
	cols := []columnStruct{{
		ColName: "secret",
		Flags:   colFlagEncrypted,
		ti:      typeInfo{TypeId: typeBigVarBin, Size: 8000, Reader: readShortLenType, Buffer: make([]byte, 8000)},
		cryptoMeta: &cryptoMetadata{
			entry:    &cekTableEntry{cekValues: []encryptionKeyInfo{{encryptedKey: []byte("k"), keyPath: "p", keyStoreName: "TEST", cekVersion: 1}}},
			encType:  encryption.Deterministic.Value,
			typeInfo: typeInfo{TypeId: typeIntN, Size: 4},
		},
	}}

	h := &recordingHandler{}
	rr := &rawReader{handler: h}
	if err := rr.columns(cols, defaultEncoding()); err != nil {
		t.Fatal(err)
	}
	if c := h.cols[0]; !c.Encrypted || c.Type != TDSIntN || c.Size != 4 {
		t.Fatalf("encrypted column = %+v, want the plaintext int type", c)
	}
	sess := newSession()
	sess.buf = rawBuf(cat(le16(uint16(len(ciphertext))), ciphertext, le16(0xffff)))
	ch := make(chan tokenStruct, 2)
	for range 2 {
		if !rr.deliver(context.Background(), sess, cols, false, ch) || len(ch) != 0 {
			t.Fatal("deliver failed for a valid encrypted value")
		}
	}
	if len(h.rows) != 2 || !bytes.Equal(h.rows[0][0].([]byte), le32(42)) || h.rows[1][0] != nil {
		t.Fatalf("rows = %v, want plaintext 42 then NULL", h.rows)
	}

	// After the handler fails, an encrypted value is skipped by its framing:
	// not decrypted, so even corrupted ciphertext reports no error.
	rr.failed = true
	junk := bytes.Repeat([]byte{0xee}, len(ciphertext))
	sess = newSession()
	sess.buf = rawBuf(cat(le16(uint16(len(junk))), junk))
	if !rr.deliver(context.Background(), sess, cols, false, ch) || len(ch) != 0 || sess.buf.rpos != sess.buf.rsize {
		t.Fatal("discarded encrypted value not skipped cleanly")
	}
	if len(rr.row.buf) != 0 || len(h.rows) != 2 {
		t.Fatal("discarded encrypted value kept or delivered")
	}
	rr.failed = false

	// A corrupted value fails decryption and ends the response.
	bad := append([]byte(nil), ciphertext...)
	bad[len(bad)-1] ^= 0xff
	sess = newSession()
	sess.buf = rawBuf(cat(le16(uint16(len(bad))), bad))
	if rr.deliver(context.Background(), sess, cols, false, ch) {
		t.Fatal("deliver continued after a decryption failure")
	}
	select {
	case tok := <-ch:
		if err, ok := tok.(error); !ok || err == nil {
			t.Fatalf("token %v sent for the decryption failure, want an error", tok)
		}
	default:
		t.Fatal("no error sent for the decryption failure")
	}
}

// TestRawRowsQuery runs RawRows queries against a server: typed values, a
// (max) value larger than a packet, rows the server sends as NBCROW, a
// handler failure that cancels the query, and the connection afterwards.
func TestRawRowsQuery(t *testing.T) {
	checkConnStr(t)
	db, _ := open(t)
	defer db.Close()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	long := strings.Repeat("x", 20000)
	query := `SELECT CAST(42 AS int) AS i, CAST(-12.34 AS decimal(15,2)) AS d,
		CAST('2020-01-02' AS date) AS dt, CAST(N'héllo' AS nvarchar(10)) AS n,
		CAST(REPLICATE(CAST('x' AS varchar(max)), 20000) AS varchar(max)) AS big,
		CAST(NULL AS int) AS n1, CAST(NULL AS int) AS n2, CAST(NULL AS int) AS n3,
		CAST(NULL AS int) AS n4, CAST(NULL AS int) AS n5, CAST(NULL AS int) AS n6`

	h := &recordingHandler{}
	rows, err := conn.QueryContext(ctx, query, RawRows{Handler: h})
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		t.Fatal("Rows.Next returned a row in RawRows mode")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if len(h.rows) != 1 || len(h.cols) != 11 {
		t.Fatalf("got %d rows of %d columns, want 1 of 11", len(h.rows), len(h.cols))
	}
	row := h.rows[0]
	if !bytes.Equal(row[0].([]byte), le32(42)) {
		t.Fatalf("int = %x", row[0])
	}
	if got, err := h.cols[0].DecodeInt64(row[0].([]byte)); err != nil || got != 42 {
		t.Fatalf("int = %d, %v", got, err)
	}
	if got, err := h.cols[1].DecodeDecimal(row[1].([]byte)); err != nil || string(got) != "-12.34" {
		t.Fatalf("decimal = %s, %v", got, err)
	}
	if got, err := h.cols[2].DecodeTime(row[2].([]byte)); err != nil || !got.Equal(time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("date = %v, %v", got, err)
	}
	if s, err := h.cols[3].DecodeString(row[3].([]byte)); err != nil || s != "héllo" {
		t.Fatalf("nvarchar = %q, %v", s, err)
	}
	if h.cols[4].Size != -1 || string(row[4].([]byte)) != long {
		t.Fatalf("varchar(max): size %d, %d bytes", h.cols[4].Size, len(row[4].([]byte)))
	}
	for c := 5; c < 11; c++ {
		if row[c] != nil {
			t.Fatalf("column %d = %v, want NULL", c, row[c])
		}
	}

	// A handler failure ends the query early and leaves the connection usable.
	failing := &recordingHandler{failRow: 10}
	rows, err = conn.QueryContext(ctx, "SELECT TOP 100000 a.object_id FROM sys.all_objects a CROSS JOIN sys.all_objects b", RawRows{Handler: failing})
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
	}
	var he *RawRowsHandlerError
	if err := rows.Err(); !errors.As(err, &he) {
		t.Fatalf("rows.Err() = %v, want the handler error", err)
	}
	_ = rows.Close()
	if failing.rowsCalls != 10 {
		t.Fatalf("handler called %d times, want 10", failing.rowsCalls)
	}
	var one int
	if err := conn.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("connection after a failed handler: %v", err)
	}

	// Exec does not accept RawRows.
	if _, err := conn.ExecContext(ctx, "SELECT 1", RawRows{Handler: h}); !errors.Is(err, ErrRawRowsExec) {
		t.Fatalf("Exec err = %v, want ErrRawRowsExec", err)
	}
}

// replyPackets splits a token stream into reply packets, the last one final.
func replyPackets(chunks ...[]byte) []byte {
	var out []byte
	for i, c := range chunks {
		hdr := make([]byte, 8)
		hdr[0] = byte(packReply)
		if i == len(chunks)-1 {
			hdr[1] = 0x01
		}
		binary.BigEndian.PutUint16(hdr[2:], uint16(8+len(c)))
		hdr[6] = byte(i + 1)
		out = append(append(out, hdr...), c...)
	}
	return out
}

func multiPacketBuf(t *testing.T, chunks ...[]byte) *tdsBuffer {
	t.Helper()
	r := newTdsBuffer(defaultPacketSize, closableBuffer{bytes.NewBuffer(replyPackets(chunks...))})
	if _, err := r.BeginRead(); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRawRowReadAcrossPackets(t *testing.T) {
	ti := typeInfo{TypeId: typeBigVarChar, Size: 10}
	chunks := [][]byte{cat(le16(6), []byte("abc")), cat([]byte("def"), le16(2), []byte("xy"))}

	var row RawRow
	row.reset(2, false)
	r := multiPacketBuf(t, chunks...)
	row.end(0, readRawShortLen(r, &ti, &row))
	row.end(1, readRawShortLen(r, &ti, &row))
	for i, want := range []string{"abcdef", "xy"} {
		if v, ok := row.Value(i); !ok || string(v) != want {
			t.Fatalf("value %d = %q, want %q", i, v, want)
		}
	}

	// An append to one value cannot overwrite the next.
	v0, _ := row.Value(0)
	_ = append(v0, '!')
	if v, _ := row.Value(1); string(v) != "xy" {
		t.Fatalf("append to value 0 changed value 1 to %q", v)
	}

	// A discarded row skips the same bytes without keeping them.
	row.reset(2, true)
	r = multiPacketBuf(t, chunks...)
	readRawShortLen(r, &ti, &row)
	readRawShortLen(r, &ti, &row)
	if len(row.buf) != 0 {
		t.Fatalf("discarded row kept %d bytes", len(row.buf))
	}
	if r.rpos != r.rsize || !r.final {
		t.Fatal("discarded row did not consume the stream")
	}
}

// TestRawRowReadGrowsWithPackets checks that a value spanning packets does not
// allocate its advertised length before the bytes arrive.
func TestRawRowReadGrowsWithPackets(t *testing.T) {
	const advertised = 1 << 30
	ti := typeInfo{TypeId: typeBigVarBin, Size: 0xffff}
	r := multiPacketBuf(t, cat(le64(_UNKNOWN_PLP_LEN), le32(advertised), []byte("ab")), []byte("cd"))
	var row RawRow
	row.reset(1, false)
	func() {
		defer func() {
			if p := recover(); p == nil || !strings.Contains(fmtPanic(p), "Unexpected end of stream") {
				t.Fatalf("panic %v, want an end-of-stream error", p)
			}
		}()
		readRawValue(r, &ti, &row)
	}()
	if cap(row.buf) >= advertised {
		t.Fatalf("row grew to %d bytes for a 4-byte stream", cap(row.buf))
	}
}

// TestRawRowEmptyValue checks that an empty non-NULL value is an empty slice,
// not nil, even as a row's first value.
func TestRawRowEmptyValue(t *testing.T) {
	ti := typeInfo{TypeId: typeBigVarBin, Size: 10}
	var row RawRow
	row.reset(1, false)
	row.end(0, readRawValue(rawBuf(le16(0)), &ti, &row))
	v, ok := row.Value(0)
	if !ok || v == nil {
		t.Fatalf("Value = %#v, %v; want a non-nil empty slice", v, ok)
	}
	got, err := (&RawColumn{Type: TDSBigVarBin}).DecodeValue(v)
	if b, _ := got.([]byte); err != nil || b == nil {
		t.Fatalf("DecodeValue = %#v, %v; want a non-nil empty slice", got, err)
	}
}

func TestSkipRawTruncated(t *testing.T) {
	defer func() {
		if p := recover(); p == nil || !strings.Contains(fmtPanic(p), "Unexpected end of stream") {
			t.Fatalf("panic %v, want an end-of-stream error", p)
		}
	}()
	skipRaw(rawBuf([]byte("ab")), 3)
}

// TestRawReaderSkipsAfterFailure checks that rows after a handler failure are
// consumed without being kept, decrypted or handed to the handler.
func TestRawReaderSkipsAfterFailure(t *testing.T) {
	cols := []columnStruct{
		{ColName: "v", ti: typeInfo{TypeId: typeBigVarChar, Size: 10}},
		{ColName: "secret", Flags: colFlagEncrypted, ti: typeInfo{TypeId: typeBigVarBin, Size: 100, Reader: readShortLenType, Buffer: make([]byte, 100)},
			cryptoMeta: &cryptoMetadata{typeInfo: typeInfo{TypeId: typeIntN, Size: 4}}},
	}
	h := &recordingHandler{}
	rr := &rawReader{handler: h}
	if err := rr.columns(cols, defaultEncoding()); err != nil {
		t.Fatal(err)
	}
	rr.failed = true
	// The ciphertext is garbage and no key provider is set up, so decrypting
	// it would fail.
	stream := cat(le16(3), []byte("abc"), le16(4), []byte("junk"))
	sess := &tdsSession{buf: rawBuf(stream)}
	ch := make(chan tokenStruct, 1)
	if !rr.deliver(context.Background(), sess, cols, false, ch) {
		t.Fatal("deliver stopped on a skipped row")
	}
	if len(ch) != 0 || h.rowsCalls != 0 || len(rr.row.buf) != 0 {
		t.Fatalf("skipped row: %d tokens, %d handler calls, %d bytes kept", len(ch), h.rowsCalls, len(rr.row.buf))
	}
	if sess.buf.rpos != len(stream) {
		t.Fatalf("consumed %d of %d bytes", sess.buf.rpos, len(stream))
	}
}

func TestRawColumnDecode(t *testing.T) {
	col := func(typ TDSType, size int, prec, scale uint8) *RawColumn {
		return &RawColumn{Name: "c", Type: typ, Size: size, Precision: prec, Scale: scale, ti: typeInfo{TypeId: uint8(typ), Size: size, Prec: prec, Scale: scale}}
	}
	day2 := time.Date(1, 1, 2, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		col  *RawColumn
		v    []byte
		want driver.Value
	}{
		{"tinyint", col(TDSInt1, 0, 0, 0), []byte{200}, int64(200)},
		{"smallint", col(TDSInt2, 0, 0, 0), le16(0xfffe), int64(-2)},
		{"intn", col(TDSIntN, 4, 0, 0), le32(0xfffffffb), int64(-5)},
		{"bigint", col(TDSInt8, 0, 0, 0), le64(1 << 40), int64(1 << 40)},
		{"real", col(TDSFlt4, 0, 0, 0), le32(math.Float32bits(1.5)), float64(1.5)},
		{"float", col(TDSFltN, 8, 0, 0), le64(math.Float64bits(-2.25)), float64(-2.25)},
		{"bit", col(TDSBitN, 0, 0, 0), []byte{1}, true},
		{"decimal", col(TDSDecimalN, 9, 15, 2), cat([]byte{0}, le32(1234)), []byte("-12.34")},
		{"money", col(TDSMoney, 0, 0, 0), cat(le32(0), le32(123400)), decodeMoney(cat(le32(0), le32(123400)))},
		{"smallmoney", col(TDSMoneyN, 4, 0, 0), le32(5), decodeMoney4(le32(5))},
		{"date", col(TDSDateN, 3, 0, 0), []byte{1, 0, 0}, day2},
		{"datetime2", col(TDSDateTime2N, 8, 0, 7), cat([]byte{0, 0, 0, 0, 0}, []byte{1, 0, 0}), day2},
		{"datetime", col(TDSDateTime, 0, 0, 0), cat(le32(1), le32(0)), decodeDateTime(cat(le32(1), le32(0)), time.UTC)},
		{"datetimeoffset", col(TDSDateTimeOffsetN, 8, 0, 0), cat([]byte{0, 0, 0}, []byte{1, 0, 0}, le16(60)),
			decodeDateTimeOffset(0, cat([]byte{0, 0, 0}, []byte{1, 0, 0}, le16(60)))},
		{"nvarchar", col(TDSNVarChar, 0, 0, 0), utf16le("hé"), "hé"},
		{"guid", col(TDSGuid, 0, 0, 0), bytes.Repeat([]byte{9}, 16), bytes.Repeat([]byte{9}, 16)},
		{"varbinary", col(TDSBigVarBin, 0, 0, 0), []byte{1, 2}, []byte{1, 2}},
		{"variant int", col(TDSVariant, 0, 0, 0), cat([]byte{typeInt4, 0}, le32(5)), int64(5)},
		{"null type", col(TDSNull, 0, 0, 0), nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.col.DecodeValue(tt.v)
			if err != nil {
				t.Fatal(err)
			}
			if gt, ok := got.(time.Time); ok {
				if !gt.Equal(tt.want.(time.Time)) {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
				return
			}
			if !equalValue(got, tt.want) {
				t.Fatalf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestRawColumnDecodeErrors(t *testing.T) {
	tests := []struct {
		name string
		f    func() error
	}{
		{"int of varchar", func() error { _, err := (&RawColumn{Type: TDSBigVarChar}).DecodeInt64([]byte("1")); return err }},
		{"int bad length", func() error { _, err := (&RawColumn{Type: TDSIntN}).DecodeInt64([]byte{1, 2, 3}); return err }},
		{"float bad length", func() error { _, err := (&RawColumn{Type: TDSFltN}).DecodeFloat64([]byte{1}); return err }},
		{"bool of int", func() error { _, err := (&RawColumn{Type: TDSInt4}).DecodeBool([]byte{1}); return err }},
		{"decimal empty", func() error { _, err := (&RawColumn{Type: TDSDecimalN}).DecodeDecimal(nil); return err }},
		{"decimal ragged", func() error { _, err := (&RawColumn{Type: TDSDecimalN}).DecodeDecimal([]byte{1, 2}); return err }},
		{"money bad length", func() error { _, err := (&RawColumn{Type: TDSMoneyN}).DecodeDecimal([]byte{1}); return err }},
		{"time of int", func() error { _, err := (&RawColumn{Type: TDSInt4}).DecodeTime(le32(1)); return err }},
		{"date bad length", func() error { _, err := (&RawColumn{Type: TDSDateN}).DecodeTime([]byte{1, 2}); return err }},
		{"guid bad length", func() error { _, err := (&RawColumn{Type: TDSGuid}).DecodeValue([]byte{1}); return err }},
		{"variant truncated", func() error {
			_, err := (&RawColumn{Type: TDSVariant}).DecodeValue([]byte{typeInt4, 0})
			return err
		}},
		{"variant trailing bytes", func() error {
			_, err := (&RawColumn{Type: TDSVariant}).DecodeValue(cat([]byte{typeInt4, 0}, le32(5), []byte{0}))
			return err
		}},
		{"variant bad type", func() error { _, err := (&RawColumn{Type: TDSVariant}).DecodeValue([]byte{0xff, 0, 1}); return err }},
		{"unknown type", func() error { _, err := (&RawColumn{Type: 0xff}).DecodeValue(nil); return err }},
		{"int4 one byte", func() error { _, err := (&RawColumn{Type: TDSInt4}).DecodeInt64([]byte{1}); return err }},
		{"intn wider than declared", func() error {
			_, err := (&RawColumn{Type: TDSIntN, ti: typeInfo{Size: 4}}).DecodeInt64(le64(1))
			return err
		}},
		{"float8 four bytes", func() error { _, err := (&RawColumn{Type: TDSFlt8}).DecodeFloat64(le32(1)); return err }},
		{"decimal sign only", func() error { _, err := (&RawColumn{Type: TDSDecimalN}).DecodeDecimal([]byte{1}); return err }},
		{"money four bytes", func() error { _, err := (&RawColumn{Type: TDSMoney}).DecodeDecimal(le32(1)); return err }},
		{"time scale mismatch", func() error {
			_, err := (&RawColumn{Type: TDSTimeN, Scale: 7}).DecodeTime([]byte{1, 2, 3})
			return err
		}},
		{"datetime2 scale mismatch", func() error {
			_, err := (&RawColumn{Type: TDSDateTime2N, Scale: 0}).DecodeTime(make([]byte, 8))
			return err
		}},
		{"datetimeoffset scale mismatch", func() error {
			_, err := (&RawColumn{Type: TDSDateTimeOffsetN, Scale: 7}).DecodeTime(make([]byte, 8))
			return err
		}},
		{"datetime four bytes", func() error { _, err := (&RawColumn{Type: TDSDateTime}).DecodeTime(le32(1)); return err }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.f(); err == nil {
				t.Fatal("no error")
			}
		})
	}
}
