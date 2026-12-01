package mssql

import (
	"context"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/microsoft/go-mssqldb/internal/cp"
	"github.com/microsoft/go-mssqldb/msdsn"
)

// RawRows, passed as a query argument, makes the driver hand every result row
// to Handler as undecoded TDS values instead of returning it through Rows.Next.
// It is removed from the query's parameters, like ReturnStatus.
//
// Consumers that convert rows into their own representation, such as columnar
// buffers, use it to skip the per-value conversion to driver.Value: no boxing,
// no intermediate strings, decimals or time.Time values, and no row slice per
// row. The connection, TLS, authentication, parameters, cancellation, errors
// and Always Encrypted decryption behave exactly as for any other query.
//
//	rows, err := db.QueryContext(ctx, "SELECT a FROM t; SELECT b FROM u", mssql.RawRows{Handler: h})
//	if err != nil {
//		return err
//	}
//	defer rows.Close()
//	for {
//		for rows.Next() {
//			// Rows are delivered to h; Next only reports the end of a result set.
//		}
//		if !rows.NextResultSet() {
//			break
//		}
//	}
//	if err := rows.Err(); err != nil { // includes an error h returned
//		return err
//	}
//	// h has received every result set.
//
// Rows.Next returns false at the end of each result set, so a query that
// returns several must advance through them with Rows.NextResultSet, as for
// any other query; closing Rows earlier cancels the result sets not yet
// delivered. Rows.Columns and Rows.ColumnTypes still describe each result set.
// Rows.Next returns no rows, so Rows.Scan is not used.
//
// RawRows applies only to queries: Exec returns ErrRawRowsExec. It cannot be
// combined with sqlexp.ReturnMessage; such a query returns
// ErrRawRowsReturnMessage.
type RawRows struct {
	Handler RawRowHandler
}

// RawRowHandler receives a RawRows query's result sets.
//
// Both methods run on the driver's response reader goroutine, one call at a
// time and in stream order. That goroutine reads the response independently of
// the caller: it may call the handler as soon as the query is sent, before
// QueryContext returns, and keeps calling it while the caller runs other code.
// The caller may read state the handler writes for a result set once
// Rows.Next has returned false at its end: the handler's calls for that result
// set have then finished, but the next result set's calls may already be
// running. All calls have finished once Rows.NextResultSet has returned false
// or Rows.Close has returned. A handler must not use the same connection.
//
// An error returned by either method, or a panic, ends handler calls for the
// query and is reported by Rows.Next (and Rows.Err) as a
// *RawRowsHandlerError; Rows.Close then cancels the rest of the query. The
// connection remains usable.
type RawRowHandler interface {
	// Columns is called once per result set, before its first row.
	Columns(cols []RawColumn) error
	// Row is called once per row. The row and every slice it returns are
	// valid only until Row returns.
	Row(row *RawRow) error
}

// ErrRawRowsExec is returned by Exec when its arguments include RawRows.
var ErrRawRowsExec = errors.New("mssql: RawRows applies only to queries, not Exec")

// ErrRawRowsReturnMessage is returned by a query whose arguments include both
// RawRows and sqlexp.ReturnMessage.
var ErrRawRowsReturnMessage = errors.New("mssql: RawRows cannot be combined with sqlexp.ReturnMessage")

// RawRowsHandlerError reports that a RawRowHandler returned an error or
// panicked. Use errors.As to tell it from a server or connection error, and
// errors.Is or Unwrap to reach the handler's own error.
type RawRowsHandlerError struct {
	// Err is the handler's error, or for a panic, an error describing it.
	Err error
}

func (e *RawRowsHandlerError) Error() string { return "mssql: raw rows handler: " + e.Err.Error() }
func (e *RawRowsHandlerError) Unwrap() error { return e.Err }

// TDSType is a TDS data type identifier, as defined by MS-TDS section 2.2.5.4.
type TDSType uint8

// TDS data types a result column can carry.
const (
	TDSNull            TDSType = typeNull
	TDSInt1            TDSType = typeInt1
	TDSBit             TDSType = typeBit
	TDSInt2            TDSType = typeInt2
	TDSInt4            TDSType = typeInt4
	TDSDateTim4        TDSType = typeDateTim4
	TDSFlt4            TDSType = typeFlt4
	TDSMoney           TDSType = typeMoney
	TDSDateTime        TDSType = typeDateTime
	TDSFlt8            TDSType = typeFlt8
	TDSMoney4          TDSType = typeMoney4
	TDSInt8            TDSType = typeInt8
	TDSGuid            TDSType = typeGuid
	TDSIntN            TDSType = typeIntN
	TDSDecimal         TDSType = typeDecimal
	TDSNumeric         TDSType = typeNumeric
	TDSBitN            TDSType = typeBitN
	TDSDecimalN        TDSType = typeDecimalN
	TDSNumericN        TDSType = typeNumericN
	TDSFltN            TDSType = typeFltN
	TDSMoneyN          TDSType = typeMoneyN
	TDSDateTimeN       TDSType = typeDateTimeN
	TDSDateN           TDSType = typeDateN
	TDSTimeN           TDSType = typeTimeN
	TDSDateTime2N      TDSType = typeDateTime2N
	TDSDateTimeOffsetN TDSType = typeDateTimeOffsetN
	TDSChar            TDSType = typeChar
	TDSVarChar         TDSType = typeVarChar
	TDSBinary          TDSType = typeBinary
	TDSVarBinary       TDSType = typeVarBinary
	TDSBigVarBin       TDSType = typeBigVarBin
	TDSBigVarChar      TDSType = typeBigVarChar
	TDSBigBinary       TDSType = typeBigBinary
	TDSBigChar         TDSType = typeBigChar
	TDSNVarChar        TDSType = typeNVarChar
	TDSNChar           TDSType = typeNChar
	TDSXml             TDSType = typeXml
	TDSUdt             TDSType = typeUdt
	TDSText            TDSType = typeText
	TDSImage           TDSType = typeImage
	TDSNText           TDSType = typeNText
	TDSVariant         TDSType = typeVariant
)

// Collation is a character column's collation as sent by the server
// (MS-TDS section 2.2.5.1.2).
type Collation struct {
	// LcidAndFlags holds the locale ID (bits 0-19), the comparison flags
	// (bits 20-27) and the collation version (bits 28-31).
	LcidAndFlags uint32
	SortID       uint8
}

// RawColumn describes one column of a RawRows result set. For an Always
// Encrypted column the fields describe the decrypted value.
//
// The Decode methods convert a value of the column to the Go value Rows.Scan
// would receive. Each accepts only the types it names and returns an error for
// any other type or a value of the wrong length.
type RawColumn struct {
	Name string
	Type TDSType
	// Size is the fixed or declared maximum length in bytes, or -1 for a value
	// sent in chunks: the (max) types, xml and CLR types.
	Size      int
	Precision uint8
	Scale     uint8
	Nullable  bool
	Encrypted bool
	// Collation is set for varchar, char, text and their Unicode forms. The
	// legacy TDSChar and TDSVarChar types, which current servers do not send,
	// carry none.
	Collation Collation
	// UDTTypeName is the CLR type name of a TDSUdt column, such as hierarchyid.
	UDTTypeName string

	ti  typeInfo
	enc msdsn.EncodeParameters
}

func (c *RawColumn) typeErr(want string) error {
	return fmt.Errorf("mssql: column %q of type %#x is not %s", c.Name, uint8(c.Type), want)
}

func (c *RawColumn) lenErr(v []byte) error {
	return fmt.Errorf("mssql: invalid %d-byte value for column %q of type %#x", len(v), c.Name, uint8(c.Type))
}

// DecodeString decodes a character value to UTF-8: by the column's collation
// code page for non-Unicode types, unchanged for a _UTF8 collation, and from
// UCS-2 for Unicode types and xml.
func (c *RawColumn) DecodeString(v []byte) (string, error) {
	// A bounded column's value fits its declared length; (max) columns are
	// bounded only by the LOB limit.
	if c.ti.Size > 0 && !isPLP(&c.ti) && len(v) > c.ti.Size {
		switch c.Type {
		case TDSChar, TDSVarChar, TDSBigChar, TDSBigVarChar, TDSText, TDSNChar, TDSNVarChar, TDSNText:
			return "", c.lenErr(v)
		}
	}
	switch c.Type {
	case TDSChar, TDSVarChar, TDSBigChar, TDSBigVarChar, TDSText:
		return cp.CharsetToUTF8(c.ti.Collation, v), nil
	case TDSNChar, TDSNVarChar, TDSNText, TDSXml:
		return ucs22str(v)
	}
	return "", c.typeErr("a character type")
}

// width returns the value length a fixed-length type, or a nullable type of
// fixed declared size, must have.
func (c *RawColumn) width() int {
	switch c.Type {
	case TDSInt1, TDSBit:
		return 1
	case TDSInt2:
		return 2
	case TDSInt4, TDSFlt4, TDSMoney4, TDSDateTim4:
		return 4
	case TDSInt8, TDSFlt8, TDSMoney, TDSDateTime:
		return 8
	}
	return c.ti.Size
}

// DecodeInt64 decodes a tinyint, smallint, int or bigint value.
func (c *RawColumn) DecodeInt64(v []byte) (int64, error) {
	switch c.Type {
	case TDSInt1, TDSInt2, TDSInt4, TDSInt8, TDSIntN:
	default:
		return 0, c.typeErr("an integer type")
	}
	if len(v) != c.width() {
		return 0, c.lenErr(v)
	}
	switch len(v) {
	case 1:
		return int64(v[0]), nil
	case 2:
		return int64(int16(binary.LittleEndian.Uint16(v))), nil
	case 4:
		return int64(int32(binary.LittleEndian.Uint32(v))), nil
	case 8:
		return int64(binary.LittleEndian.Uint64(v)), nil
	}
	return 0, c.lenErr(v)
}

// DecodeFloat64 decodes a real or float value.
func (c *RawColumn) DecodeFloat64(v []byte) (float64, error) {
	switch c.Type {
	case TDSFlt4, TDSFlt8, TDSFltN:
	default:
		return 0, c.typeErr("a floating-point type")
	}
	if len(v) != c.width() {
		return 0, c.lenErr(v)
	}
	switch len(v) {
	case 4:
		return float64(math.Float32frombits(binary.LittleEndian.Uint32(v))), nil
	case 8:
		return math.Float64frombits(binary.LittleEndian.Uint64(v)), nil
	}
	return 0, c.lenErr(v)
}

// DecodeBool decodes a bit value.
func (c *RawColumn) DecodeBool(v []byte) (bool, error) {
	if c.Type != TDSBit && c.Type != TDSBitN {
		return false, c.typeErr("bit")
	}
	if len(v) != 1 {
		return false, c.lenErr(v)
	}
	return v[0] != 0, nil
}

// DecodeDecimal decodes a decimal, numeric, money or smallmoney value to its
// exact decimal text, such as "-12.34", as Rows.Scan receives it.
func (c *RawColumn) DecodeDecimal(v []byte) ([]byte, error) {
	switch c.Type {
	case TDSDecimal, TDSNumeric, TDSDecimalN, TDSNumericN:
		// A sign byte and a 4, 8, 12 or 16 byte magnitude, which may be
		// shorter than the precision's.
		if len(v) < 5 || (len(v)-1)%4 != 0 || len(v) > 17 {
			return nil, c.lenErr(v)
		}
		return decodeDecimal(c.Precision, c.Scale, v), nil
	case TDSMoney, TDSMoney4, TDSMoneyN:
		if len(v) != c.width() {
			return nil, c.lenErr(v)
		}
		switch len(v) {
		case 4:
			return decodeMoney4(v), nil
		case 8:
			return decodeMoney(v), nil
		}
		return nil, c.lenErr(v)
	}
	return nil, c.typeErr("a decimal or money type")
}

// DecodeTime decodes a date, time, smalldatetime, datetime, datetime2 or
// datetimeoffset value, in the connection's time zone except for
// datetimeoffset, which carries its own.
func (c *RawColumn) DecodeTime(v []byte) (time.Time, error) {
	loc := c.enc.GetTimezone()
	n := len(v)
	switch c.Type {
	case TDSDateN:
		if n == 3 {
			return decodeDate(v, loc), nil
		}
	case TDSTimeN:
		if c.Scale <= 7 && n == calcTimeSize(int(c.Scale)) {
			return decodeTime(c.Scale, v, loc), nil
		}
	case TDSDateTime2N:
		if c.Scale <= 7 && n == calcTimeSize(int(c.Scale))+3 {
			return decodeDateTime2(c.Scale, v, loc), nil
		}
	case TDSDateTimeOffsetN:
		if c.Scale <= 7 && n == calcTimeSize(int(c.Scale))+5 {
			return decodeDateTimeOffset(c.Scale, v), nil
		}
	case TDSDateTim4, TDSDateTime, TDSDateTimeN:
		if n != c.width() {
			break
		}
		switch n {
		case 4:
			return decodeDateTim4(v, loc), nil
		case 8:
			return decodeDateTime(v, loc), nil
		}
	default:
		return time.Time{}, c.typeErr("a date or time type")
	}
	return time.Time{}, c.lenErr(v)
}

// DecodeValue decodes a value of any type to the driver.Value Rows.Scan would
// receive. It allocates like Rows.Scan does; the typed Decode methods do not
// box their results.
func (c *RawColumn) DecodeValue(v []byte) (driver.Value, error) {
	switch c.Type {
	case TDSNull:
		return nil, nil
	case TDSInt1, TDSInt2, TDSInt4, TDSInt8, TDSIntN:
		return c.DecodeInt64(v)
	case TDSFlt4, TDSFlt8, TDSFltN:
		return c.DecodeFloat64(v)
	case TDSBit, TDSBitN:
		return c.DecodeBool(v)
	case TDSDecimal, TDSNumeric, TDSDecimalN, TDSNumericN, TDSMoney, TDSMoney4, TDSMoneyN:
		return c.DecodeDecimal(v)
	case TDSDateN, TDSTimeN, TDSDateTime2N, TDSDateTimeOffsetN, TDSDateTim4, TDSDateTime, TDSDateTimeN:
		return c.DecodeTime(v)
	case TDSChar, TDSVarChar, TDSBigChar, TDSBigVarChar, TDSText, TDSNChar, TDSNVarChar, TDSNText, TDSXml:
		return c.DecodeString(v)
	case TDSGuid:
		if len(v) != 16 {
			return nil, c.lenErr(v)
		}
		return decodeGuid(v, c.enc), nil
	case TDSBinary, TDSVarBinary, TDSBigBinary, TDSBigVarBin, TDSImage, TDSUdt:
		return slices.Clone(v), nil
	case TDSVariant:
		return c.decodeVariant(v)
	}
	return nil, c.typeErr("a known type")
}

// decodeVariant runs the driver's sql_variant reader over the value, turning
// its panic on a malformed value into an error.
func (c *RawColumn) decodeVariant(v []byte) (val driver.Value, err error) {
	if len(v) < 2 || len(v) > maxVariantLen {
		return nil, c.lenErr(v)
	}
	defer func() {
		if p := recover(); p != nil {
			val, err = nil, fmt.Errorf("mssql: invalid sql_variant value for column %q: %v", c.Name, p)
		}
	}()
	stream := binary.LittleEndian.AppendUint32(make([]byte, 0, 4+len(v)), uint32(len(v)))
	stream = append(stream, v...)
	r := &tdsBuffer{rbuf: stream, rsize: len(stream), final: true}
	ti := c.ti
	val = readVariantTypeWithEncoding(&ti, r, nil, c.enc)
	if r.rpos != r.rsize {
		return nil, fmt.Errorf("mssql: invalid sql_variant value for column %q: %d trailing bytes", c.Name, r.rsize-r.rpos)
	}
	return val, nil
}

// RawRow holds one row's values. Value bytes are as sent on the wire, after
// the length prefix:
//
//   - Fixed-length and byte-length types: the value bytes, for example 4 for
//     int, 3 for date, a sign byte and a little-endian magnitude for decimal.
//   - Character and binary types: the bytes as sent, in the column's collation
//     code page for non-Unicode types and UCS-2 little-endian for Unicode types
//     and xml. (max), xml and CLR values arrive in chunks and are joined.
//   - text, ntext and image: the data, without the text pointer and timestamp.
//   - sql_variant: the payload, beginning with its base type and property
//     length (MS-TDS section 2.2.5.5.4).
//
// RawColumn's Decode methods convert these bytes to Go values.
type RawRow struct {
	buf   []byte
	ends  []int
	nulls []bool
	// discard makes the readers skip value bytes instead of keeping them, for
	// rows read only to keep the stream in step after the handler failed.
	discard bool
}

// Len returns the number of columns.
func (r *RawRow) Len() int { return len(r.ends) }

// Value returns column i's value bytes, or ok false when it is NULL.
func (r *RawRow) Value(i int) (v []byte, ok bool) {
	if r.nulls[i] {
		return nil, false
	}
	start := 0
	if i > 0 {
		start = r.ends[i-1]
	}
	// Cap the slice at its end so an append cannot overwrite the next value.
	return r.buf[start:r.ends[i]:r.ends[i]], true
}

func (r *RawRow) reset(n int, discard bool) {
	if r.buf == nil {
		// Non-nil from the start, so an empty value is an empty slice rather
		// than nil, as Rows.Scan returns it.
		r.buf = make([]byte, 0, 64)
	}
	r.buf = r.buf[:0]
	r.discard = discard
	if cap(r.ends) < n {
		r.ends = make([]int, n)
		r.nulls = make([]bool, n)
	}
	r.ends = r.ends[:n]
	r.nulls = r.nulls[:n]
}

// read appends the next n bytes of src to the row, or skips them when the row
// is discarded. A value inside the current packet is copied directly; one that
// spans packets grows the row as each packet arrives, so an untrusted length
// does not allocate ahead of the bytes actually received.
func (r *RawRow) read(src *tdsBuffer, n int) {
	if r.discard {
		skipRaw(src, n)
		return
	}
	if n <= src.rsize-src.rpos {
		start := len(r.buf)
		r.buf = slices.Grow(r.buf, n)[:start+n]
		src.rpos += copy(r.buf[start:], src.rbuf[src.rpos:src.rpos+n])
		return
	}
	for n > 0 {
		if src.rpos == src.rsize {
			if src.final {
				badStreamPanicf("Unexpected end of stream reading %d bytes", n)
			}
			if err := src.readNextPacket(); err != nil {
				badStreamPanic(err)
			}
			continue
		}
		k := min(n, src.rsize-src.rpos)
		r.buf = append(r.buf, src.rbuf[src.rpos:src.rpos+k]...)
		src.rpos += k
		n -= k
	}
}

// append adds bytes that did not come straight from the stream, such as a
// decrypted value.
func (r *RawRow) append(b []byte) {
	if !r.discard {
		r.buf = append(r.buf, b...)
	}
}

func (r *RawRow) end(i int, null bool) {
	r.nulls[i] = null
	r.ends[i] = len(r.buf)
}

// skipRaw advances src by n bytes, reading further packets as needed.
func skipRaw(src *tdsBuffer, n int) {
	for n > 0 {
		if src.rpos == src.rsize {
			if src.final {
				badStreamPanicf("Unexpected end of stream skipping %d bytes", n)
			}
			if err := src.readNextPacket(); err != nil {
				badStreamPanic(err)
			}
			continue
		}
		k := min(n, src.rsize-src.rpos)
		src.rpos += k
		n -= k
	}
}

// rawReader carries a RawRows query's state on the response reader goroutine.
type rawReader struct {
	handler RawRowHandler
	row     RawRow
	nbc     []byte
	// readers holds the current result set's value reader per column, or nil
	// for an Always Encrypted column.
	readers []rawValueReader
	// failed is set once the handler errs or panics; rows are then skipped so
	// the stream stays in step until Rows.Close cancels it.
	failed bool
}

// call runs a handler method, turning a panic into an error, and returns the
// error to report or nil.
func (rr *rawReader) call(f func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
		if err != nil {
			rr.failed = true
			err = &RawRowsHandlerError{Err: err}
		}
	}()
	return f()
}

// columns starts a result set: it picks each column's value reader and passes
// the column descriptions to the handler.
func (rr *rawReader) columns(columns []columnStruct, enc msdsn.EncodeParameters) error {
	rr.readers = slices.Grow(rr.readers[:0], len(columns))[:len(columns)]
	cols := make([]RawColumn, len(columns))
	for i := range columns {
		col := &columns[i]
		rr.readers[i] = nil
		if !col.isEncrypted() {
			rr.readers[i] = rawValueReaderFor(&col.ti)
		}
		ti := col.originalTypeInfo()
		c := RawColumn{
			Name:      col.ColName,
			Type:      TDSType(ti.TypeId),
			Size:      ti.Size,
			Precision: ti.Prec,
			Scale:     ti.Scale,
			Nullable:  col.Flags&colFlagNullable != 0,
			Encrypted: col.isEncrypted(),
			Collation: Collation{LcidAndFlags: ti.Collation.LcidAndFlags, SortID: ti.Collation.SortId},
			ti:        ti,
			enc:       enc,
		}
		if isPLP(&ti) {
			c.Size = -1
		}
		if ti.TypeId == typeUdt {
			c.UDTTypeName = ti.UdtInfo.TypeName
		}
		cols[i] = c
	}
	if rr.failed {
		return nil
	}
	return rr.call(func() error { return rr.handler.Columns(cols) })
}

// deliver reads one ROW or NBCROW token and hands it to the handler. A handler
// error is sent on ch and reading continues, skipping later rows; a decryption
// error is sent and deliver returns false, ending the response as parseRow's
// error does.
func (rr *rawReader) deliver(ctx context.Context, sess *tdsSession, columns []columnStruct, nbc bool, ch chan tokenStruct) bool {
	r := sess.buf
	row := &rr.row
	row.reset(len(columns), rr.failed)
	if nbc {
		n := (len(columns) + 7) / 8
		rr.nbc = slices.Grow(rr.nbc[:0], n)[:n]
		r.ReadFull(rr.nbc)
	}
	for i := range columns {
		if nbc && rr.nbc[i/8]&(1<<(uint(i)%8)) != 0 {
			row.end(i, true)
			continue
		}
		col := &columns[i]
		if read := rr.readers[i]; read != nil {
			row.end(i, read(r, &col.ti, row))
			continue
		}
		null, err := readRawEncrypted(ctx, r, sess, col, row)
		if err != nil {
			ch <- err
			return false
		}
		row.end(i, null)
	}
	if rr.failed {
		return true
	}
	if err := rr.call(func() error { return rr.handler.Row(row) }); err != nil {
		ch <- err
	}
	return true
}

// readRawEncrypted reads an Always Encrypted value and appends its plaintext.
// A NULL is sent unencrypted. A discarded row skips the decryption.
func readRawEncrypted(ctx context.Context, r *tdsBuffer, s *tdsSession, col *columnStruct, row *RawRow) (null bool, err error) {
	if row.discard {
		// Skip the ciphertext by its wire framing without buffering it.
		return rawValueReaderFor(&col.ti)(r, &col.ti, row), nil
	}
	content := col.ti.Reader(&col.ti, r, nil, s.encoding)
	if content == nil {
		return true, nil
	}
	buffer, err := decryptColumn(ctx, col, s, content)
	if err != nil {
		return false, err
	}
	row.append(buffer.rbuf)
	return false, nil
}

// rawValueReader reads one value of a column, appends its bytes to row and
// reports whether it is NULL. Every length read from the stream is checked
// before it is used; a malformed stream panics with a stream error, like the
// type readers.
type rawValueReader func(r *tdsBuffer, ti *typeInfo, row *RawRow) (null bool)

// rawValueReaderFor returns the value reader for a column's wire type.
func rawValueReaderFor(ti *typeInfo) rawValueReader {
	if isPLP(ti) {
		return readRawPLP
	}
	switch ti.TypeId {
	case typeNull:
		return readRawNull
	case typeInt1, typeBit, typeInt2, typeInt4, typeDateTim4,
		typeFlt4, typeMoney, typeDateTime, typeFlt8, typeMoney4, typeInt8:
		return readRawFixed
	case typeDateN, typeTimeN, typeDateTime2N, typeDateTimeOffsetN,
		typeGuid, typeIntN, typeDecimal, typeNumeric,
		typeBitN, typeDecimalN, typeNumericN, typeFltN,
		typeMoneyN, typeDateTimeN, typeChar,
		typeVarChar, typeBinary, typeVarBinary:
		return readRawByteLen
	case typeBigVarBin, typeBigVarChar, typeBigBinary, typeBigChar, typeNVarChar, typeNChar:
		return readRawShortLen
	case typeText, typeNText, typeImage:
		return readRawLongLen
	case typeVariant:
		return readRawVariant
	}
	badStreamPanicf("Invalid typeid %#x", ti.TypeId)
	return nil
}

// isPLP reports whether a column's values arrive as partially length-prefixed
// chunks: the (max) types, xml and CLR types.
func isPLP(ti *typeInfo) bool {
	switch ti.TypeId {
	case typeXml, typeUdt:
		return true
	case typeBigVarBin, typeBigVarChar, typeBigBinary, typeBigChar, typeNVarChar, typeNChar:
		return ti.Size == 0xffff
	}
	return false
}

// maxVariantLen is the largest sql_variant value, including its type header.
const maxVariantLen = 8016

func readRawNull(*tdsBuffer, *typeInfo, *RawRow) bool { return true }

func readRawFixed(r *tdsBuffer, ti *typeInfo, row *RawRow) bool {
	row.read(r, ti.Size)
	return false
}

func readRawByteLen(r *tdsBuffer, ti *typeInfo, row *RawRow) bool {
	size := int(r.byte())
	if size == 0 {
		return true
	}
	if size > ti.Size {
		badStreamPanicf("Invalid length %d for type %#x of declared length %d", size, ti.TypeId, ti.Size)
	}
	row.read(r, size)
	return false
}

func readRawShortLen(r *tdsBuffer, ti *typeInfo, row *RawRow) bool {
	size := int(r.uint16())
	if size == 0xffff {
		return true
	}
	if size > ti.Size {
		badStreamPanicf("Invalid length %d for type %#x of declared length %d", size, ti.TypeId, ti.Size)
	}
	row.read(r, size)
	return false
}

// readRawLongLen reads a text, ntext or image value, skipping its text pointer
// and timestamp.
func readRawLongLen(r *tdsBuffer, _ *typeInfo, row *RawRow) bool {
	textptrsize := int(r.byte())
	if textptrsize == 0 {
		return true
	}
	skipRaw(r, textptrsize+8) // text pointer, timestamp
	size := r.int32()
	if size == -1 {
		return true
	}
	if size < 0 {
		badStreamPanicf("Invalid text/image length %d", size)
	}
	row.read(r, int(size))
	return false
}

func readRawVariant(r *tdsBuffer, _ *typeInfo, row *RawRow) bool {
	size := int(r.int32())
	if size == 0 {
		return true
	}
	if size < 2 || size > maxVariantLen {
		badStreamPanicf("Invalid sql_variant length %d", size)
	}
	row.read(r, size)
	return false
}

// readRawPLP joins a PLP value's chunks. The advertised total and every chunk
// are bounded by the largest LOB a server can send.
func readRawPLP(r *tdsBuffer, _ *typeInfo, row *RawRow) bool {
	size := r.uint64()
	if size == _PLP_NULL {
		return true
	}
	if size != _UNKNOWN_PLP_LEN && size > _MAX_PLP_LEN {
		badStreamPanicf("PLP length %d exceeds the maximum LOB size of %d bytes", size, uint64(_MAX_PLP_LEN))
	}
	known := size != _UNKNOWN_PLP_LEN
	var total uint64
	for {
		chunk := uint64(r.uint32())
		if chunk == 0 {
			if known && total != size {
				badStreamPanicf("PLP value of advertised length %d ended after %d bytes", size, total)
			}
			return false
		}
		total += chunk
		if total > _MAX_PLP_LEN {
			badStreamPanicf("PLP value exceeds the maximum LOB size of %d bytes", uint64(_MAX_PLP_LEN))
		}
		if known && total > size {
			badStreamPanicf("PLP chunks exceed the advertised length %d", size)
		}
		row.read(r, int(chunk))
	}
}
