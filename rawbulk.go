package mssql

import (
	"context"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"math/bits"
	"slices"
	"unicode/utf8"

	"github.com/microsoft/go-mssqldb/internal/cp"
)

// RawBulk streams rows into a table through INSERT BULK, like Bulk, with each
// value appended by a typed method that encodes it straight into the row's
// TDS bytes. It skips what Bulk.AddRow costs per value: no interface boxing,
// no driver.Value conversion, no intermediate strings, decimals, time.Time
// values or byte slices, and no allocation per row.
//
//	rb := conn.CreateRawBulk(ctx, "dbo.t", []string{"id", "name"}, mssql.BulkOptions{})
//	cols, err := rb.Begin() // sends INSERT BULK, describes the destination columns
//	for ... {
//		rb.Int(id)
//		rb.String(name)
//		if err := rb.EndRow(); err != nil { ... }
//	}
//	n, err := rb.Done()
//
// Values are appended in column order, one call per column. A value that does
// not fit its column, such as a string into an int column or 300 into a
// tinyint, records an error that EndRow returns; the row is not sent. Any
// error leaves the bulk load unusable and the connection mid-statement, so the
// caller should discard the connection.
//
// Value appends an arbitrary value through Bulk's own conversion, for the
// column types the typed methods do not cover (datetime, smalldatetime, money,
// text, ntext, image). sql_variant columns are not supported.
type RawBulk struct {
	bulk    *Bulk
	cols    []RawColumn
	row     []byte
	col     int
	err     error
	started bool
	done    bool
	crc     uint32
}

// castagnoli is the CRC-32C table EncodedCRC uses.
var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// CreateRawBulk prepares a raw bulk load of columns into table. Nothing is
// sent until Begin.
func (c *Conn) CreateRawBulk(ctx context.Context, table string, columns []string, options BulkOptions) *RawBulk {
	b := c.CreateBulkContext(ctx, table, columns)
	b.Options = options
	b.collations = true
	return &RawBulk{bulk: b}
}

// UnixEpochDays is 1970-01-01 as days since 0001-01-01, the epoch of the
// date-based methods.
const UnixEpochDays = 719162

// Begin reads the destination's column metadata, sends the INSERT BULK
// statement and returns the destination columns in load order. The returned
// slice is the caller's; reordering it does not change the load order.
func (r *RawBulk) Begin() ([]RawColumn, error) {
	if r.started {
		return slices.Clone(r.cols), nil
	}
	if err := r.bulk.sendBulkCommand(r.bulk.ctx); err != nil {
		return nil, err
	}
	r.started = true
	r.cols = make([]RawColumn, len(r.bulk.bulkColumns))
	for i := range r.bulk.bulkColumns {
		col := &r.bulk.bulkColumns[i]
		ti := col.ti
		c := RawColumn{
			Name:      col.ColName,
			Type:      TDSType(ti.TypeId),
			Size:      ti.Size,
			Precision: ti.Prec,
			Scale:     ti.Scale,
			Nullable:  col.Flags&colFlagNullable != 0,
			Collation: Collation{LcidAndFlags: ti.Collation.LcidAndFlags, SortID: ti.Collation.SortId},
			ti:        ti,
			enc:       r.bulk.cn.sess.encoding,
		}
		if isPLP(&ti) {
			c.Size = -1
		}
		r.cols[i] = c
	}
	r.row = append(r.row[:0], byte(tokenRow))
	return slices.Clone(r.cols), nil
}

// next returns the column the next value fills, or nil after recording an
// error.
func (r *RawBulk) next() *RawColumn {
	if r.err != nil {
		return nil
	}
	if !r.started {
		r.err = errors.New("mssql: raw bulk value appended before Begin")
		return nil
	}
	if r.col >= len(r.cols) {
		r.err = fmt.Errorf("mssql: raw bulk row has more than %d values", len(r.cols))
		return nil
	}
	c := &r.cols[r.col]
	r.col++
	return c
}

func (r *RawBulk) fail(c *RawColumn, format string, args ...any) {
	r.err = fmt.Errorf("mssql: raw bulk column %q of type %#x: %s", c.Name, uint8(c.Type), fmt.Sprintf(format, args...))
}

// Null appends a null.
func (r *RawBulk) Null() {
	c := r.next()
	if c == nil {
		return
	}
	r.appendNull(c)
}

func (r *RawBulk) appendNull(c *RawColumn) {
	switch {
	case isPLP(&c.ti):
		r.row = binary.LittleEndian.AppendUint64(r.row, _PLP_NULL)
	case isShortLen(c.ti.TypeId):
		r.row = binary.LittleEndian.AppendUint16(r.row, 0xffff)
	case isByteLen(c.ti.TypeId) || c.ti.TypeId == typeGuid:
		r.row = append(r.row, 0)
	case isLongLen(c.ti.TypeId):
		r.appendParam(c, nil)
	default:
		r.fail(c, "a fixed-length column cannot hold null")
	}
}

// Int appends an integer to a tinyint, smallint, int or bigint column.
func (r *RawBulk) Int(v int64) {
	c := r.next()
	if c == nil {
		return
	}
	var size int
	switch c.ti.TypeId {
	case typeInt1, typeInt2, typeInt4, typeInt8, typeIntN:
		size = c.ti.Size
	default:
		r.fail(c, "not an integer column")
		return
	}
	switch size {
	case 1:
		if v < 0 || v > math.MaxUint8 {
			r.fail(c, "%d is out of tinyint range", v)
			return
		}
	case 2:
		if v < math.MinInt16 || v > math.MaxInt16 {
			r.fail(c, "%d is out of smallint range", v)
			return
		}
	case 4:
		if v < math.MinInt32 || v > math.MaxInt32 {
			r.fail(c, "%d is out of int range", v)
			return
		}
	case 8:
	default:
		r.fail(c, "unexpected integer size %d", size)
		return
	}
	if c.ti.TypeId == typeIntN {
		r.row = append(r.row, byte(size))
	}
	u := uint64(v) //nolint:gosec // two's complement bit pattern, truncated to size
	for i := 0; i < size; i++ {
		r.row = append(r.row, byte(u>>(8*i)))
	}
}

// Bool appends a bit.
func (r *RawBulk) Bool(v bool) {
	c := r.next()
	if c == nil {
		return
	}
	var b byte
	if v {
		b = 1
	}
	switch c.ti.TypeId {
	case typeBit:
		r.row = append(r.row, b)
	case typeBitN:
		r.row = append(r.row, 1, b)
	default:
		r.fail(c, "not a bit column")
	}
}

// Float appends a float or real. A real stores v rounded to float32.
func (r *RawBulk) Float(v float64) {
	c := r.next()
	if c == nil {
		return
	}
	var size int
	switch c.ti.TypeId {
	case typeFlt4:
		size = 4
	case typeFlt8:
		size = 8
	case typeFltN:
		size = c.ti.Size
	default:
		r.fail(c, "not a float column")
		return
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		r.fail(c, "%v has no SQL Server form", v)
		return
	}
	if c.ti.TypeId == typeFltN {
		r.row = append(r.row, byte(size))
	}
	if size == 4 {
		f := float32(v)
		if math.IsInf(float64(f), 0) {
			r.fail(c, "%v is out of real range", v)
			return
		}
		r.row = binary.LittleEndian.AppendUint32(r.row, math.Float32bits(f))
	} else {
		r.row = binary.LittleEndian.AppendUint64(r.row, math.Float64bits(v))
	}
}

// Decimal appends a decimal or numeric given as its unscaled 128-bit two's
// complement value at the column's scale: 123.45 into decimal(10,2) is
// Decimal(0, 12345). The caller rescales; a value with more digits than the
// column's precision is an error.
func (r *RawBulk) Decimal(hi int64, lo uint64) {
	c := r.next()
	if c == nil {
		return
	}
	switch c.ti.TypeId {
	case typeDecimal, typeDecimalN, typeNumeric, typeNumericN:
	default:
		r.fail(c, "not a decimal column")
		return
	}
	sign := byte(1)
	uhi := uint64(hi) //nolint:gosec // two's complement bit pattern
	if hi < 0 {
		sign = 0
		var borrow uint64
		lo, borrow = bits.Sub64(0, lo, 0)
		uhi, _ = bits.Sub64(0, uhi, borrow)
	}
	prec := int(c.ti.Prec)
	if prec < 1 || prec > 38 {
		r.fail(c, "unexpected precision %d", prec)
		return
	}
	if p := pow10x128[prec]; uhi > p[0] || uhi == p[0] && lo >= p[1] {
		r.fail(c, "value has more than %d digits", prec)
		return
	}
	n := decimalLen(prec)
	r.row = append(r.row, byte(1+n), sign)
	r.row = binary.LittleEndian.AppendUint64(r.row, lo)
	switch n {
	case 4:
		r.row = r.row[:len(r.row)-4]
	case 12:
		r.row = binary.LittleEndian.AppendUint32(r.row, uint32(uhi)) //nolint:gosec // bounded by precision
	case 16:
		r.row = binary.LittleEndian.AppendUint64(r.row, uhi)
	}
}

// decimalLen is the magnitude's byte length on the wire for a precision.
func decimalLen(prec int) int {
	switch {
	case prec <= 9:
		return 4
	case prec <= 19:
		return 8
	case prec <= 28:
		return 12
	default:
		return 16
	}
}

// pow10x128[p] is 10^p as {hi, lo}, for p up to 38.
var pow10x128 = func() (t [39][2]uint64) {
	hi, lo := uint64(0), uint64(1)
	for p := range t {
		t[p] = [2]uint64{hi, lo}
		// multiply by 10
		h1, l1 := bits.Mul64(lo, 10)
		hi = hi*10 + h1
		lo = l1
	}
	return
}()

// String appends UTF-8 text to an nvarchar, nchar, varchar, char, xml, text or
// ntext column. Unicode columns receive it as UTF-16. Non-Unicode columns receive it
// in their collation's encoding, the code page or UTF-8 for a _UTF8
// collation. Text the code page cannot represent is an error, where a server
// conversion would store '?'.
func (r *RawBulk) String(s string) {
	c := r.next()
	if c == nil {
		return
	}
	r.appendString(c, s)
}

func (r *RawBulk) appendString(c *RawColumn, s string) {
	switch c.ti.TypeId {
	case typeNVarChar, typeNChar, typeXml:
		r.appendVar(c, func(dst []byte) []byte { return appendUTF16LE(dst, s) })
	case typeBigVarChar, typeBigChar:
		ok := true
		r.appendVar(c, func(dst []byte) []byte {
			var out []byte
			out, ok = cp.UTF8ToCharset(dst, c.ti.Collation, s)
			return out
		})
		if !ok && r.err == nil {
			r.fail(c, "%q is not representable in the column's code page", s)
		}
	case typeText:
		// Non-nil, so "" is an empty value: the writer sends nil as NULL.
		b, ok := cp.UTF8ToCharset([]byte{}, c.ti.Collation, s)
		if !ok {
			r.fail(c, "%q is not representable in the column's code page", s)
			return
		}
		r.appendParam(c, b)
	case typeNText:
		r.appendParam(c, s)
	default:
		r.fail(c, "not a character column")
	}
}

// Bytes appends a varbinary or binary value.
func (r *RawBulk) Bytes(v []byte) {
	c := r.next()
	if c == nil {
		return
	}
	switch c.ti.TypeId {
	case typeBigVarBin, typeBigBinary:
		// Checked before the copy, which a rejected value would otherwise
		// leave allocated in the row buffer.
		if limit, _ := valueLimit(&c.ti); len(v) > limit {
			r.fail(c, "%d-byte value exceeds the column's %d bytes", len(v), limit)
			return
		}
		r.appendVar(c, func(dst []byte) []byte { return append(dst, v...) })
	default:
		r.fail(c, "not a binary column")
	}
}

// GUID appends a uniqueidentifier given in RFC 4122 byte order, the order its
// canonical text spells. The driver reorders it for the wire.
func (r *RawBulk) GUID(u [16]byte) {
	c := r.next()
	if c == nil {
		return
	}
	if c.ti.TypeId != typeGuid {
		r.fail(c, "not a uniqueidentifier column")
		return
	}
	r.row = append(r.row, 16,
		u[3], u[2], u[1], u[0], u[5], u[4], u[7], u[6])
	r.row = append(r.row, u[8:]...)
}

// Date appends a date given as days since 0001-01-01. Add UnixEpochDays to
// days since 1970-01-01.
func (r *RawBulk) Date(days int64) {
	c := r.next()
	if c == nil {
		return
	}
	if c.ti.TypeId != typeDateN {
		r.fail(c, "not a date column")
		return
	}
	if !r.checkDays(c, days) {
		return
	}
	r.row = append(r.row, 3)
	r.row = appendDays(r.row, days)
}

// Time appends a time of day given in nanoseconds, truncated to the column's
// scale.
func (r *RawBulk) Time(nanos int64) {
	c := r.next()
	if c == nil {
		return
	}
	if c.ti.TypeId != typeTimeN {
		r.fail(c, "not a time column")
		return
	}
	if !r.checkNanos(c, nanos) {
		return
	}
	n := calcTimeSize(int(c.ti.Scale))
	r.row = append(r.row, byte(n))
	r.row = appendTimeUnits(r.row, nanos, int(c.ti.Scale), n)
}

// DateTime2 appends a datetime2 given as days since 0001-01-01 and
// nanoseconds into that day, truncated to the column's scale.
func (r *RawBulk) DateTime2(days, nanos int64) {
	c := r.next()
	if c == nil {
		return
	}
	if c.ti.TypeId != typeDateTime2N {
		r.fail(c, "not a datetime2 column")
		return
	}
	if !r.checkDays(c, days) || !r.checkNanos(c, nanos) {
		return
	}
	n := calcTimeSize(int(c.ti.Scale))
	r.row = append(r.row, byte(n+3))
	r.row = appendTimeUnits(r.row, nanos, int(c.ti.Scale), n)
	r.row = appendDays(r.row, days)
}

// DateTimeOffset appends a datetimeoffset given as its UTC days since
// 0001-01-01 and nanoseconds into that day, and the offset in minutes the
// value displays in.
func (r *RawBulk) DateTimeOffset(days, nanos int64, offsetMinutes int16) {
	c := r.next()
	if c == nil {
		return
	}
	if c.ti.TypeId != typeDateTimeOffsetN {
		r.fail(c, "not a datetimeoffset column")
		return
	}
	if !r.checkDays(c, days) || !r.checkNanos(c, nanos) {
		return
	}
	if offsetMinutes < -14*60 || offsetMinutes > 14*60 {
		r.fail(c, "offset %d minutes is out of range", offsetMinutes)
		return
	}
	// The server also checks the local date the offset displays.
	localDays := days
	switch local := nanos - nanos%pow10i64[9-int(c.ti.Scale)] + int64(offsetMinutes)*60e9; {
	case local < 0:
		localDays--
	case local >= dayNanos:
		localDays++
	}
	if localDays < 0 || localDays > maxDays {
		r.fail(c, "local time at offset %d minutes is outside 0001-01-01 to 9999-12-31", offsetMinutes)
		return
	}
	n := calcTimeSize(int(c.ti.Scale))
	r.row = append(r.row, byte(n+5))
	r.row = appendTimeUnits(r.row, nanos, int(c.ti.Scale), n)
	r.row = appendDays(r.row, days)
	r.row = binary.LittleEndian.AppendUint16(r.row, uint16(offsetMinutes)) //nolint:gosec // two's complement
}

// maxDays is 9999-12-31 as days since 0001-01-01.
const maxDays = 3652058

const dayNanos = 86400e9

func (r *RawBulk) checkDays(c *RawColumn, days int64) bool {
	if days < 0 || days > maxDays {
		r.fail(c, "day %d is outside 0001-01-01 to 9999-12-31", days)
		return false
	}
	return true
}

func (r *RawBulk) checkNanos(c *RawColumn, nanos int64) bool {
	if nanos < 0 || nanos >= dayNanos {
		r.fail(c, "%d nanoseconds is not a time of day", nanos)
		return false
	}
	return true
}

func appendDays(dst []byte, days int64) []byte {
	return append(dst, byte(days), byte(days>>8), byte(days>>16))
}

// appendTimeUnits appends a time of day as n little-endian bytes of
// 10^-scale second units.
func appendTimeUnits(dst []byte, nanos int64, scale, n int) []byte {
	units := uint64(nanos / pow10i64[9-scale]) //nolint:gosec // checked non-negative
	for i := 0; i < n; i++ {
		dst = append(dst, byte(units>>(8*i)))
	}
	return dst
}

var pow10i64 = [10]int64{1, 10, 100, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9}

// Value appends v through Bulk.AddRow's conversion, for column types the
// typed methods do not cover. It allocates as AddRow does. A string, or a
// driver.Valuer such as sql.NullString that yields one, for a varchar, char or
// text column is encoded for the column's code page, as String does.
func (r *RawBulk) Value(v any) {
	c := r.next()
	if c == nil {
		return
	}
	switch c.ti.TypeId {
	case typeBigVarChar, typeBigChar, typeText:
		if valuer, ok := v.(driver.Valuer); ok {
			dv, err := driver.DefaultParameterConverter.ConvertValue(valuer)
			if err != nil {
				r.err = fmt.Errorf("mssql: raw bulk column %q: %w", c.Name, err)
				return
			}
			if dv == nil {
				r.appendNull(c)
				return
			}
			v = dv
		}
		if s, ok := v.(string); ok {
			r.appendString(c, s)
			return
		}
	}
	r.appendParam(c, v)
}

func (r *RawBulk) appendParam(c *RawColumn, v any) {
	col := r.bulk.bulkColumns[r.col-1]
	p, err := r.bulk.makeParam(v, col)
	if err != nil {
		r.err = fmt.Errorf("mssql: raw bulk column %q: %w", c.Name, err)
		return
	}
	if p.buffer != nil {
		if limit, ok := valueLimit(&col.ti); ok && len(p.buffer) > limit {
			r.fail(c, "%d-byte value exceeds the column's %d bytes", len(p.buffer), limit)
			return
		}
	}
	if col.ti.Writer == nil {
		r.fail(c, "no writer for this column type")
		return
	}
	at := len(r.row)
	defer func() {
		// A writer panics on a value its type cannot frame; record it for
		// EndRow like any other bad value.
		if p := recover(); p != nil {
			r.row = r.row[:at]
			r.fail(c, "%v", p)
		}
	}()
	w := appendWriter{&r.row}
	if err := col.ti.Writer(w, p.ti, p.buffer, r.bulk.cn.sess.encoding); err != nil {
		r.err = fmt.Errorf("mssql: raw bulk column %q: %w", c.Name, err)
	}
}

// valueLimit returns the most bytes a variable-length column's value can hold,
// or ok false for a fixed-length type.
func valueLimit(ti *typeInfo) (limit int, ok bool) {
	switch {
	case isPLP(ti), isLongLen(ti.TypeId):
		return _MAX_PLP_LEN, true
	case isShortLen(ti.TypeId), isByteLen(ti.TypeId):
		return ti.Size, true
	}
	return 0, false
}

type appendWriter struct{ p *[]byte }

func (w appendWriter) Write(b []byte) (int, error) {
	*w.p = append(*w.p, b...)
	return len(b), nil
}

// appendVar appends a variable-length value: as one PLP chunk for a (max)
// column, else with a two-byte length checked against the column's size.
func (r *RawBulk) appendVar(c *RawColumn, encode func([]byte) []byte) {
	if isPLP(&c.ti) {
		r.row = binary.LittleEndian.AppendUint64(r.row, _UNKNOWN_PLP_LEN)
		at := len(r.row)
		r.row = append(r.row, 0, 0, 0, 0)
		r.row = encode(r.row)
		n := len(r.row) - at - 4
		if n > _MAX_PLP_LEN {
			r.row = r.row[:at-8]
			r.fail(c, "%d-byte value exceeds the maximum LOB size of %d bytes", n, _MAX_PLP_LEN)
			return
		}
		if n == 0 {
			// An empty value is the terminator alone.
			r.row = r.row[:at]
		} else {
			binary.LittleEndian.PutUint32(r.row[at:], uint32(n)) //nolint:gosec // checked against _MAX_PLP_LEN
		}
		r.row = binary.LittleEndian.AppendUint32(r.row, _PLP_TERMINATOR)
		return
	}
	at := len(r.row)
	r.row = append(r.row, 0, 0)
	r.row = encode(r.row)
	n := len(r.row) - at - 2
	if n > c.ti.Size {
		r.row = r.row[:at]
		r.fail(c, "%d-byte value exceeds the column's %d bytes", n, c.ti.Size)
		return
	}
	binary.LittleEndian.PutUint16(r.row[at:], uint16(n)) //nolint:gosec // checked against the column size
}

// appendUTF16LE appends s as UTF-16LE. Invalid UTF-8 becomes U+FFFD.
func appendUTF16LE(dst []byte, s string) []byte {
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			dst = append(dst, b, 0)
			i++
			continue
		}
		ru, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if ru >= 0x10000 {
			ru -= 0x10000
			hi, lo := 0xd800+(ru>>10), 0xdc00+(ru&0x3ff)
			dst = append(dst, byte(hi), byte(hi>>8), byte(lo), byte(lo>>8))
			continue
		}
		dst = append(dst, byte(ru), byte(ru>>8))
	}
	return dst
}

// EndRow sends the row, or returns the first error any of its values
// recorded.
func (r *RawBulk) EndRow() error {
	if r.err != nil {
		return r.err
	}
	if !r.started {
		return errors.New("mssql: raw bulk row ended before Begin")
	}
	if r.col != len(r.cols) {
		r.err = fmt.Errorf("mssql: raw bulk row has %d values, want %d", r.col, len(r.cols))
		return r.err
	}
	r.crc = crc32.Update(r.crc, castagnoli, r.row)
	if _, err := r.bulk.cn.sess.buf.Write(r.row); err != nil {
		r.err = err
		return err
	}
	r.bulk.numRows++
	r.row = append(r.row[:0], byte(tokenRow))
	r.col = 0
	return nil
}

// EncodedCRC returns the CRC-32C (Castagnoli) of every row's bytes as EndRow
// handed them to the connection, from the row token through the last value.
func (r *RawBulk) EncodedCRC() uint32 { return r.crc }

// Done finishes the bulk load and returns the row count the server reports.
// It must follow a successful EndRow, or Begin: values appended to a row that
// was never ended are an error, not dropped.
func (r *RawBulk) Done() (int64, error) {
	if r.done {
		return 0, errors.New("mssql: raw bulk load already done")
	}
	if r.err != nil {
		return 0, r.err
	}
	if r.col != 0 {
		r.err = fmt.Errorf("mssql: raw bulk row has %d of %d values and was not ended", r.col, len(r.cols))
		return 0, r.err
	}
	// Terminal from here on: a second Done must not send another terminator.
	r.done = true
	r.err = errors.New("mssql: raw bulk load already done")
	return r.bulk.Done()
}

func isByteLen(t uint8) bool {
	switch t {
	case typeIntN, typeDecimal, typeNumeric, typeBitN, typeDecimalN, typeNumericN, typeFltN,
		typeMoneyN, typeDateTimeN, typeChar, typeVarChar, typeBinary, typeVarBinary,
		typeDateN, typeTimeN, typeDateTime2N, typeDateTimeOffsetN:
		return true
	}
	return false
}

func isShortLen(t uint8) bool {
	switch t {
	case typeBigVarBin, typeBigVarChar, typeBigBinary, typeBigChar, typeNVarChar, typeNChar, typeXml, typeUdt:
		return true
	}
	return false
}

func isLongLen(t uint8) bool {
	switch t {
	case typeText, typeImage, typeNText, typeVariant:
		return true
	}
	return false
}
