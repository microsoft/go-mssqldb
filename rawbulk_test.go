package mssql

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"hash/crc32"
	"math"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/microsoft/go-mssqldb/internal/cp"
)

func TestAppendUTF16LE(t *testing.T) {
	for _, s := range []string{"", "abc", "ab©ĎéⒻghïЯ☀", "emoji 😀 and 𝄞", "nul\x00inside"} {
		want := str2ucs2(s)
		if got := appendUTF16LE(nil, s); !bytes.Equal(got, want) {
			t.Errorf("appendUTF16LE(%q) = % x, want % x", s, got, want)
		}
	}
	// Invalid UTF-8 becomes U+FFFD, as []rune conversion does.
	if got, want := appendUTF16LE(nil, "a\xffb"), str2ucs2("a\xffb"); !bytes.Equal(got, want) {
		t.Errorf("invalid UTF-8 = % x, want % x", got, want)
	}
}

func TestPow10x128(t *testing.T) {
	for p := range pow10x128 {
		want := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(p)), nil)
		got := new(big.Int).Lsh(new(big.Int).SetUint64(pow10x128[p][0]), 64)
		got.Or(got, new(big.Int).SetUint64(pow10x128[p][1]))
		if got.Cmp(want) != 0 {
			t.Fatalf("pow10x128[%d] = %s, want %s", p, got, want)
		}
	}
}

func rawBulkColumn(name string, ti typeInfo) RawColumn {
	c := RawColumn{Name: name, Type: TDSType(ti.TypeId), Size: ti.Size, Precision: ti.Prec, Scale: ti.Scale, ti: ti}
	return c
}

// rawBulkWith returns a RawBulk over cols without a connection, for encoding
// tests.
func rawBulkWith(cols ...RawColumn) *RawBulk {
	return &RawBulk{cols: cols, started: true, row: []byte{byte(tokenRow)}}
}

func TestRawBulkEncoding(t *testing.T) {
	for _, tc := range []struct {
		name string
		col  typeInfo
		add  func(r *RawBulk)
		want []byte
	}{
		{"int4", typeInfo{TypeId: typeInt4, Size: 4}, func(r *RawBulk) { r.Int(-2) }, []byte{0xfe, 0xff, 0xff, 0xff}},
		{"intn8", typeInfo{TypeId: typeIntN, Size: 8}, func(r *RawBulk) { r.Int(1) }, []byte{8, 1, 0, 0, 0, 0, 0, 0, 0}},
		{"intn null", typeInfo{TypeId: typeIntN, Size: 4}, func(r *RawBulk) { r.Null() }, []byte{0}},
		{"bitn", typeInfo{TypeId: typeBitN, Size: 1}, func(r *RawBulk) { r.Bool(true) }, []byte{1, 1}},
		{"fltn4", typeInfo{TypeId: typeFltN, Size: 4}, func(r *RawBulk) { r.Float(1.5) }, []byte{4, 0, 0, 0xc0, 0x3f}},
		{"decimal(5,2) -123.45", typeInfo{TypeId: typeDecimalN, Size: 5, Prec: 5, Scale: 2}, func(r *RawBulk) { r.Decimal(-1, uint64(math.MaxUint64-12344)) }, []byte{5, 0, 0x39, 0x30, 0, 0}},
		{"decimal(38,0) 2^64", typeInfo{TypeId: typeNumericN, Size: 17, Prec: 38}, func(r *RawBulk) { r.Decimal(1, 0) }, []byte{17, 1, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0}},
		{"nvarchar(10)", typeInfo{TypeId: typeNVarChar, Size: 20}, func(r *RawBulk) { r.String("hé") }, []byte{4, 0, 'h', 0, 0xe9, 0}},
		{"nvarchar(max) null", typeInfo{TypeId: typeNVarChar, Size: 0xffff}, func(r *RawBulk) { r.Null() }, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}},
		{"nvarchar(max)", typeInfo{TypeId: typeNVarChar, Size: 0xffff}, func(r *RawBulk) { r.String("a") },
			[]byte{0xfe, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 2, 0, 0, 0, 'a', 0, 0, 0, 0, 0}},
		{"nvarchar(max) empty", typeInfo{TypeId: typeNVarChar, Size: 0xffff}, func(r *RawBulk) { r.String("") },
			[]byte{0xfe, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0}},
		{"varbinary(4) null", typeInfo{TypeId: typeBigVarBin, Size: 4}, func(r *RawBulk) { r.Null() }, []byte{0xff, 0xff}},
		{"guid", typeInfo{TypeId: typeGuid, Size: 16}, func(r *RawBulk) {
			r.GUID([16]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15})
		}, []byte{16, 3, 2, 1, 0, 5, 4, 7, 6, 8, 9, 10, 11, 12, 13, 14, 15}},
		{"date", typeInfo{TypeId: typeDateN, Size: 3}, func(r *RawBulk) { r.Date(UnixEpochDays) }, []byte{3, 0x3a, 0xf9, 0x0a}},
		{"time(7)", typeInfo{TypeId: typeTimeN, Size: 5, Scale: 7}, func(r *RawBulk) { r.Time(1e9 + 150) }, []byte{5, 0x81, 0x96, 0x98, 0, 0}},
		{"datetime2(0)", typeInfo{TypeId: typeDateTime2N, Size: 6, Scale: 0}, func(r *RawBulk) { r.DateTime2(1, 61e9) }, []byte{6, 61, 0, 0, 1, 0, 0}},
		{"datetimeoffset(0)", typeInfo{TypeId: typeDateTimeOffsetN, Size: 8, Scale: 0}, func(r *RawBulk) { r.DateTimeOffset(1, 0, -60) }, []byte{8, 0, 0, 0, 1, 0, 0, 0xc4, 0xff}},
		{"datetimeoffset(0) max", typeInfo{TypeId: typeDateTimeOffsetN, Size: 8, Scale: 0}, func(r *RawBulk) { r.DateTimeOffset(maxDays, 82800e9, 59) },
			[]byte{8, 0x70, 0x43, 0x01, 0xda, 0xb9, 0x37, 59, 0}},
		{"varchar value cp1252", typeInfo{TypeId: typeBigVarChar, Size: 10, Collation: cp1252}, func(r *RawBulk) { r.Value("é") }, []byte{1, 0, 0xe9}},
		{"xml as nvarchar(max) null", typeInfo{TypeId: typeNVarChar, Size: 0xffff}, func(r *RawBulk) { r.Null() }, bytes.Repeat([]byte{0xff}, 8)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := rawBulkWith(rawBulkColumn("c", tc.col))
			tc.add(r)
			if r.err != nil {
				t.Fatal(r.err)
			}
			if got := r.row[1:]; !bytes.Equal(got, tc.want) {
				t.Fatalf("encoded % x, want % x", got, tc.want)
			}
		})
	}
}

func TestRawBulkRejects(t *testing.T) {
	for _, tc := range []struct {
		name string
		col  typeInfo
		add  func(r *RawBulk)
		want string
	}{
		{"tinyint range", typeInfo{TypeId: typeInt1, Size: 1}, func(r *RawBulk) { r.Int(256) }, "out of tinyint range"},
		{"string into int", typeInfo{TypeId: typeIntN, Size: 4}, func(r *RawBulk) { r.String("1") }, "not a character column"},
		{"null into fixed", typeInfo{TypeId: typeInt4, Size: 4}, func(r *RawBulk) { r.Null() }, "cannot hold null"},
		{"decimal precision", typeInfo{TypeId: typeDecimalN, Size: 5, Prec: 3}, func(r *RawBulk) { r.Decimal(0, 1000) }, "more than 3 digits"},
		{"decimal negative precision", typeInfo{TypeId: typeDecimalN, Size: 5, Prec: 3}, func(r *RawBulk) { r.Decimal(-1, uint64(math.MaxUint64-999)) }, "more than 3 digits"},
		{"nvarchar too long", typeInfo{TypeId: typeNVarChar, Size: 4}, func(r *RawBulk) { r.String("abc") }, "exceeds"},
		{"nan", typeInfo{TypeId: typeFltN, Size: 8}, func(r *RawBulk) { r.Float(math.NaN()) }, "no SQL Server form"},
		{"day range", typeInfo{TypeId: typeDateN, Size: 3}, func(r *RawBulk) { r.Date(-1) }, "outside"},
		{"time range", typeInfo{TypeId: typeTimeN, Size: 5, Scale: 7}, func(r *RawBulk) { r.Time(86400 * 1e9) }, "not a time of day"},
		{"datetimeoffset local before 0001", typeInfo{TypeId: typeDateTimeOffsetN, Size: 8, Scale: 0}, func(r *RawBulk) { r.DateTimeOffset(0, 0, -60) }, "local time"},
		{"datetimeoffset local after 9999", typeInfo{TypeId: typeDateTimeOffsetN, Size: 8, Scale: 0}, func(r *RawBulk) { r.DateTimeOffset(maxDays, 82800e9, 60) }, "local time"},
		{"real overflow", typeInfo{TypeId: typeFltN, Size: 4}, func(r *RawBulk) { r.Float(1e100) }, "out of real range"},
		{"varchar value unmappable", typeInfo{TypeId: typeBigVarChar, Size: 10, Collation: cp1252}, func(r *RawBulk) { r.Value("日本") }, "not representable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := rawBulkWith(rawBulkColumn("c", tc.col))
			tc.add(r)
			if err := r.EndRow(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("EndRow = %v, want an error containing %q", err, tc.want)
			}
		})
	}
	r := rawBulkWith(rawBulkColumn("a", typeInfo{TypeId: typeIntN, Size: 4}), rawBulkColumn("b", typeInfo{TypeId: typeIntN, Size: 4}))
	r.Int(1)
	if err := r.EndRow(); err == nil || !strings.Contains(err.Error(), "has 1 values, want 2") {
		t.Fatalf("short row EndRow = %v", err)
	}
	// Done after a partial row reports it rather than dropping the value.
	r = rawBulkWith(rawBulkColumn("a", typeInfo{TypeId: typeIntN, Size: 4}))
	r.Int(1)
	if n, err := r.Done(); err == nil || !strings.Contains(err.Error(), "not ended") {
		t.Fatalf("Done with an unfinished row = %d, %v", n, err)
	}
}

var cp1252 = cp.Collation{LcidAndFlags: 0x0409, SortId: 52}

// rawBulkOver returns a RawBulk whose fallback Value path can run: Bulk
// columns with their writers, over a session that is never written.
func rawBulkOver(tis ...typeInfo) *RawBulk {
	b := &Bulk{cn: &Conn{sess: &tdsSession{}}}
	var cols []RawColumn
	for i, ti := range tis {
		switch {
		case isPLP(&ti):
			ti.Writer = writePLPType
		case isLongLen(ti.TypeId):
			ti.Writer = writeLongLenType
		default:
			ti.Writer = writeShortLenType
		}
		b.bulkColumns = append(b.bulkColumns, columnStruct{ColName: fmt.Sprint("c", i), ti: ti})
		cols = append(cols, rawBulkColumn(fmt.Sprint("c", i), ti))
	}
	r := rawBulkWith(cols...)
	r.bulk = b
	return r
}

func TestRawBulkValue(t *testing.T) {
	// Too long for varbinary(4): an error for EndRow, not a writer panic.
	r := rawBulkOver(typeInfo{TypeId: typeBigVarBin, Size: 4})
	r.Value(make([]byte, 0xffff))
	if r.err == nil || !strings.Contains(r.err.Error(), "exceeds") || len(r.row) != 1 {
		t.Fatalf("oversized Value: err %v, row % x", r.err, r.row)
	}
	for _, v := range []any{nil, []byte{1, 2, 3, 4}} {
		r = rawBulkOver(typeInfo{TypeId: typeBigVarBin, Size: 4})
		r.Value(v)
		if r.err != nil {
			t.Fatalf("Value(%v): %v", v, r.err)
		}
	}

	// Strings, bare or from a driver.Valuer, take the column's code page.
	for _, tc := range []struct {
		v    any
		want []byte
	}{
		{"é", []byte{1, 0, 0xe9}},
		{sql.NullString{String: "é", Valid: true}, []byte{1, 0, 0xe9}},
		{sql.NullString{}, []byte{0xff, 0xff}},
	} {
		r = rawBulkOver(typeInfo{TypeId: typeBigVarChar, Size: 10, Collation: cp1252})
		r.Value(tc.v)
		if r.err != nil || !bytes.Equal(r.row[1:], tc.want) {
			t.Fatalf("Value(%#v) = % x, %v; want % x", tc.v, r.row[1:], r.err, tc.want)
		}
	}
}

// TestRawBulkEmptyText checks that "" into text or ntext is an empty value,
// with a text pointer and a zero length, and only Null is the lone zero byte
// of a NULL.
func TestRawBulkEmptyText(t *testing.T) {
	for _, typ := range []uint8{typeText, typeNText} {
		for name, add := range map[string]func(r *RawBulk){
			"String": func(r *RawBulk) { r.String("") },
			"Value":  func(r *RawBulk) { r.Value("") },
			"Null":   func(r *RawBulk) { r.Null() },
		} {
			r := rawBulkOver(typeInfo{TypeId: typ, Size: 0x7fffffff, Collation: cp1252})
			add(r)
			if r.err != nil {
				t.Fatalf("type %#x %s: %v", typ, name, r.err)
			}
			got := r.row[1:]
			if name == "Null" {
				if !bytes.Equal(got, []byte{0}) {
					t.Fatalf("type %#x Null = % x, want 00", typ, got)
				}
				continue
			}
			if len(got) < 5 || got[0] == 0 || !bytes.Equal(got[len(got)-4:], le32(0)) {
				t.Fatalf("type %#x %s(\"\") = % x, want an empty non-NULL value", typ, name, got)
			}
		}
	}
}

func TestRawBulkBytesRejectedBeforeCopy(t *testing.T) {
	r := rawBulkWith(rawBulkColumn("b", typeInfo{TypeId: typeBigVarBin, Size: 4}))
	r.Bytes(make([]byte, 1<<20))
	if r.err == nil || cap(r.row) >= 1<<20 {
		t.Fatalf("err %v, row capacity %d", r.err, cap(r.row))
	}
}

func TestRawBulkDoneIsTerminal(t *testing.T) {
	// Begin never ran on this Bulk, so its Done sends nothing.
	r := rawBulkOver(typeInfo{TypeId: typeBigVarBin, Size: 4})
	if _, err := r.Done(); err != nil {
		t.Fatal(err)
	}
	r.bulk = nil // a second Done must not reach the connection
	if _, err := r.Done(); err == nil || !strings.Contains(err.Error(), "already done") {
		t.Fatalf("second Done = %v", err)
	}
}

func TestRawBulkBeginColumnsAreACopy(t *testing.T) {
	r := rawBulkWith(rawBulkColumn("a", typeInfo{TypeId: typeIntN, Size: 4}), rawBulkColumn("b", typeInfo{TypeId: typeBigVarChar, Size: 4}))
	cols, err := r.Begin()
	if err != nil {
		t.Fatal(err)
	}
	cols[0], cols[1] = cols[1], cols[0]
	r.Int(1)
	r.String("x")
	if r.err != nil {
		t.Fatalf("reordering Begin's columns changed the load order: %v", r.err)
	}
}

// TestRawBulkRoundTrip loads every typed method into a server table and reads
// the values back through the ordinary driver.
func TestRawBulkRoundTrip(t *testing.T) {
	conn, logger := open(t)
	defer conn.Close()
	defer logger.StopLogging()
	if dsn := makeConnStr(t); strings.HasSuffix(strings.Split(dsn.Host, ":")[0], ".database.windows.net") {
		t.Skip("TDS level bulk copy is not supported on Azure SQL Server")
	}
	ctx := context.Background()
	c, err := conn.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, `CREATE TABLE #raw (
		i tinyint NOT NULL, si smallint NULL, n int NULL, bi bigint NULL, b bit NULL,
		r real NULL, f float NULL, d decimal(20,4) NULL, dmax numeric(38,0) NULL,
		nv nvarchar(10) NULL, nvmax nvarchar(max) NULL, v varchar(5) NULL, vb varbinary(4) NULL, vbmax varbinary(max) NULL,
		g uniqueidentifier NULL, dt date NULL, tm time(6) NULL, dt2 datetime2(7) NULL, dto datetimeoffset(3) NULL,
		legacy datetime NULL, m money NULL)`); err != nil {
		t.Fatal(err)
	}
	names := []string{"i", "si", "n", "bi", "b", "r", "f", "d", "dmax", "nv", "nvmax", "v", "vb", "vbmax", "g", "dt", "tm", "dt2", "dto", "legacy", "m"}
	at := time.Date(2026, 8, 1, 12, 34, 56, 123456700, time.UTC)
	days := int64(UnixEpochDays) + at.Unix()/86400
	nanos := at.UnixNano() % (86400 * 1e9)
	maxHi, maxLo := int64(0x4b3b4ca85a86c47a), uint64(0x098a223fffffffff) // 10^38 - 1
	err = c.Raw(func(dc any) error {
		rb := dc.(*Conn).CreateRawBulk(ctx, "#raw", names, BulkOptions{})
		cols, err := rb.Begin()
		if err != nil {
			return err
		}
		if len(cols) != len(names) || cols[10].Size != -1 || cols[9].Size != 20 {
			return fmt.Errorf("columns %+v", cols)
		}
		rb.Int(255)
		rb.Int(-32768)
		rb.Int(-7)
		rb.Int(math.MaxInt64)
		rb.Bool(true)
		rb.Float(1.5)
		rb.Float(-2.25)
		rb.Decimal(-1, uint64(math.MaxUint64-123456788)) // -12345.6789
		rb.Decimal(maxHi, maxLo)
		rb.String("héllo😀")
		rb.String(strings.Repeat("x", 5000) + "é")
		rb.String("abc")
		rb.Bytes([]byte{0, 0xff})
		rb.Bytes(bytes.Repeat([]byte{7}, 9000))
		rb.GUID([16]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff})
		rb.Date(days)
		rb.Time(nanos)
		rb.DateTime2(days, nanos)
		rb.DateTimeOffset(days, nanos, 120)
		rb.Value(at)
		rb.Value("12.5")
		if err := rb.EndRow(); err != nil {
			return err
		}
		rb.Int(0)
		for range names[1:] {
			rb.Null()
		}
		if err := rb.EndRow(); err != nil {
			return err
		}
		n, err := rb.Done()
		if err != nil {
			return err
		}
		if n != 2 {
			return fmt.Errorf("Done = %d rows, want 2", n)
		}
		return nil
	})
	if err != nil {
		discard(c)
		t.Fatal(err)
	}

	var got string
	err = c.QueryRowContext(ctx, `SELECT CONCAT_WS('|', i, si, n, bi, CAST(b AS int), CAST(r AS varchar), CAST(f AS varchar),
		CAST(d AS varchar(50)), CAST(dmax AS varchar(50)), nv, LEN(nvmax), RIGHT(nvmax, 2), v, CONVERT(varchar, vb, 2), DATALENGTH(vbmax),
		LOWER(CAST(g AS varchar(36))), CONVERT(varchar, dt, 23), CONVERT(varchar, tm, 114), CONVERT(varchar(40), dt2, 126),
		CONVERT(varchar(40), dto, 127), DATEPART(TZOFFSET, dto), CONVERT(varchar, legacy, 126), CAST(m AS varchar)) FROM #raw WHERE i = 255`).Scan(&got)
	if err != nil {
		t.Fatal(err)
	}
	want := "255|-32768|-7|9223372036854775807|1|1.5|-2.25|-12345.6789|99999999999999999999999999999999999999|héllo😀|5001|xé|abc|00FF|9000|" +
		"00112233-4455-6677-8899-aabbccddeeff|2026-08-01|12:34:56.123456|2026-08-01T12:34:56.1234567|2026-08-01T14:34:56.123+02:00|120|2026-08-01T12:34:56.123|12.50"
	if got != want {
		t.Fatalf("row 1:\n got %s\nwant %s", got, want)
	}
	var nulls int
	if err := c.QueryRowContext(ctx, `SELECT COUNT(*) FROM #raw WHERE i = 0 AND si IS NULL AND nvmax IS NULL AND vb IS NULL AND g IS NULL AND dto IS NULL AND legacy IS NULL AND m IS NULL`).Scan(&nulls); err != nil {
		t.Fatal(err)
	}
	if nulls != 1 {
		t.Fatal("row 2 is not all nulls")
	}
}

// BenchmarkBulkEncode compares Bulk.AddRow with RawBulk on a lineitem-shaped
// row against a server.
func BenchmarkBulkEncode(b *testing.B) {
	conn, logger := open(b)
	defer conn.Close()
	defer logger.StopLogging()
	ctx := context.Background()
	c, err := conn.Conn(ctx)
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	const ddl = `CREATE TABLE #bench (k bigint NOT NULL, ln int NOT NULL, q decimal(15,2) NULL, p decimal(15,2) NULL,
		flag nvarchar(max) NULL, ship date NULL, comment nvarchar(max) NULL, at datetimeoffset(6) NULL)`
	if _, err := c.ExecContext(ctx, ddl); err != nil {
		b.Fatal(err)
	}
	names := []string{"k", "ln", "q", "p", "flag", "ship", "comment", "at"}
	const rows = 10000
	at := time.Date(2026, 8, 1, 12, 34, 56, 123456000, time.UTC)
	load := func(b *testing.B, raw bool) {
		if _, err := c.ExecContext(ctx, "TRUNCATE TABLE #bench"); err != nil {
			b.Fatal(err)
		}
		err := c.Raw(func(dc any) error {
			cn := dc.(*Conn)
			if raw {
				rb := cn.CreateRawBulk(ctx, "#bench", names, BulkOptions{})
				if _, err := rb.Begin(); err != nil {
					return err
				}
				for i := range rows {
					rb.Int(int64(i))
					rb.Int(int64(i % 4))
					rb.Decimal(0, uint64(i%5000))
					rb.Decimal(0, uint64(90000+i))
					rb.String("N")
					rb.Date(int64(UnixEpochDays + 8036 + i%2500))
					rb.String("carefully final deposits detect slyly")
					rb.DateTimeOffset(int64(UnixEpochDays)+at.Unix()/86400, at.UnixNano()%(86400*1e9), 0)
					if err := rb.EndRow(); err != nil {
						return err
					}
				}
				_, err := rb.Done()
				return err
			}
			bk := cn.CreateBulkContext(ctx, "#bench", names)
			row := make([]any, len(names))
			for i := range rows {
				row[0], row[1] = int64(i), int64(i%4)
				row[2], row[3] = fmt.Sprintf("%d.%02d", i%5000/100, i%100), fmt.Sprintf("%d.%02d", (90000+i)/100, i%100)
				row[4], row[5], row[6], row[7] = "N", time.Unix(int64(8036+i%2500)*86400, 0).UTC(), "carefully final deposits detect slyly", at
				if err := bk.AddRow(row); err != nil {
					return err
				}
			}
			_, err := bk.Done()
			return err
		})
		if err != nil {
			discard(c)
			b.Fatal(err)
		}
	}
	for _, mode := range []struct {
		name string
		raw  bool
	}{{"AddRow", false}, {"RawBulk", true}} {
		b.Run(mode.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				load(b, mode.raw)
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*rows), "ns/row")
		})
	}
}

// TestRawBulkCodePages loads text into varchar columns of several code pages
// and a _UTF8 collation, none of them the database default, and rejects text
// a code page cannot hold rather than storing '?'.
func TestRawBulkCodePages(t *testing.T) {
	conn, logger := open(t)
	defer conn.Close()
	defer logger.StopLogging()
	if dsn := makeConnStr(t); strings.HasSuffix(strings.Split(dsn.Host, ":")[0], ".database.windows.net") {
		t.Skip("TDS level bulk copy is not supported on Azure SQL Server")
	}
	ctx := context.Background()
	c, err := conn.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Global, so a rejection can load it from another session, and unique, so
	// concurrent runs against one server do not collide.
	table := fmt.Sprintf("##cp_%d", time.Now().UnixNano())
	// _UTF8 collations need SQL Server 2019 (15); earlier servers load column
	// u as nvarchar and test the code pages alone.
	var major int
	if err := c.QueryRowContext(ctx, "SELECT CAST(SERVERPROPERTY('ProductMajorVersion') AS int)").Scan(&major); err != nil {
		t.Fatal(err)
	}
	uDecl := "varchar(20) COLLATE Latin1_General_100_CI_AS_SC_UTF8"
	if major < 15 {
		t.Logf("SQL Server %d has no _UTF8 collations; skipping the UTF-8 column", major)
		uDecl = "nvarchar(20)"
	}
	if _, err := c.ExecContext(ctx, `CREATE TABLE `+table+` (u `+uDecl+` NULL,
		w varchar(20) COLLATE SQL_Latin1_General_CP1_CI_AS NULL, j varchar(20) COLLATE Japanese_CI_AS NULL,
		g char(6) COLLATE Greek_CI_AS NULL, n nvarchar(20) NULL, tx text COLLATE Cyrillic_General_CI_AS NULL, ntx ntext NULL)`); err != nil {
		t.Fatal(err)
	}
	// Deferred, so it runs before conn closes, and on conn rather than c, which
	// a failed load discards.
	defer func() {
		if _, err := conn.ExecContext(context.Background(), "DROP TABLE "+table); err != nil {
			t.Errorf("dropping %s: %v", table, err)
		}
	}()
	names := []string{"u", "w", "j", "g", "n", "tx", "ntx"}
	loadOn := func(c *sql.Conn, values ...string) error {
		return c.Raw(func(dc any) error {
			rb := dc.(*Conn).CreateRawBulk(ctx, table, names, BulkOptions{})
			if _, err := rb.Begin(); err != nil {
				return err
			}
			for _, v := range values {
				rb.String(v)
			}
			if err := rb.EndRow(); err != nil {
				return err
			}
			_, err := rb.Done()
			return err
		})
	}
	load := func(values ...string) error { return loadOn(c, values...) }
	// A failed load leaves its session mid-statement, so each rejection gets
	// its own.
	reject := func(values ...string) error {
		fresh, err := conn.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer fresh.Close()
		err = loadOn(fresh, values...)
		discard(fresh)
		return err
	}
	if err := load("héllo😀", "héllo€", "日本語ｱ", "αβγ", "ünï", "привет", "日本"); err != nil {
		discard(c)
		t.Fatal(err)
	}
	var got string
	if err := c.QueryRowContext(ctx, `SELECT CONCAT_WS('|', CAST(u AS nvarchar(20)) COLLATE DATABASE_DEFAULT, CAST(w AS nvarchar(20)) COLLATE DATABASE_DEFAULT, CAST(j AS nvarchar(20)) COLLATE DATABASE_DEFAULT, CAST(g AS nvarchar(20)) COLLATE DATABASE_DEFAULT, n,
		CAST(CAST(tx AS varchar(max)) AS nvarchar(max)) COLLATE DATABASE_DEFAULT, CAST(ntx AS nvarchar(max))) FROM `+table).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "héllo😀|héllo€|日本語ｱ|αβγ   |ünï|привет|日本"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if err := reject("a", "日本", "b", "c", "d", "e", "f"); err == nil || !strings.Contains(err.Error(), "not representable") {
		t.Fatalf("unmappable varchar: err = %v", err)
	}
	if err := reject("a", "b", "c", "d", "e", "日本", "f"); err == nil || !strings.Contains(err.Error(), "not representable") {
		t.Fatalf("unmappable text: err = %v", err)
	}
}

// discard marks c bad so closing it drops the session, left mid-statement by a
// failed bulk load, instead of returning it to the pool.
func discard(c *sql.Conn) {
	_ = c.Raw(func(any) error { return driver.ErrBadConn })
}

// captureTransport records what a tdsBuffer flushes.
type captureTransport struct{ bytes.Buffer }

func (*captureTransport) Close() error { return nil }

// TestRawBulkEncodedCRC checks EncodedCRC against the bytes EndRow actually
// hands the connection, captured below the TDS packet framing.
func TestRawBulkEncodedCRC(t *testing.T) {
	transport := &captureTransport{}
	buf := newTdsBuffer(4096, transport)
	buf.BeginPacket(packBulkLoadBCP, false)
	r := rawBulkWith(rawBulkColumn("a", typeInfo{TypeId: typeIntN, Size: 4}), rawBulkColumn("s", typeInfo{TypeId: typeNVarChar, Size: 20}))
	r.bulk = &Bulk{cn: &Conn{sess: &tdsSession{buf: buf}}}
	for _, v := range []int64{1, 2, 3} {
		r.Int(v)
		r.String("x")
		if err := r.EndRow(); err != nil {
			t.Fatal(err)
		}
	}
	if err := buf.FinishPacket(); err != nil {
		t.Fatal(err)
	}
	rows := transport.Bytes()[headerSize:]
	if got, want := r.EncodedCRC(), crc32.Checksum(rows, crc32.MakeTable(crc32.Castagnoli)); got != want {
		t.Fatalf("EncodedCRC = %08x, CRC-32C of the %d sent bytes = %08x", got, len(rows), want)
	}
}
