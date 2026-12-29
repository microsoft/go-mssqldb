package mssql

import (
	"math"
	"testing"
)

func TestBulkMakeParamIntegerToDecimal(t *testing.T) {
	bulk := &Bulk{}
	for _, tc := range []struct {
		id, prec, scale byte
		value           any
		want            string
	}{
		{typeDecimalN, 18, 2, 1234, "1234.00"},
		{typeNumericN, 9, 3, int8(-12), "-12.000"},
		{typeNumeric, 9, 2, int16(32767), "32767.00"},
		{typeDecimal, 28, 10, int32(-123456), "-123456.0000000000"},
		{typeNumericN, 38, 19, int64(math.MinInt64), "-9223372036854775808.0000000000000000000"},
		{typeDecimalN, 38, 37, int64(9), "9.0000000000000000000000000000000000000"},
		{typeDecimalN, 19, 0, int64(math.MaxInt64), "9223372036854775807"},
		{typeNumericN, 4, 4, int64(0), "0.0000"},
	} {
		col := columnStruct{ti: typeInfo{TypeId: tc.id, Prec: tc.prec, Scale: tc.scale}}
		p, err := bulk.makeParam(tc.value, col)
		if err != nil {
			t.Errorf("%T(%v): %v", tc.value, tc.value, err)
			continue
		}
		if got := string(decodeDecimal(tc.prec, tc.scale, p.buffer)); got != tc.want {
			t.Errorf("%T(%v) at scale %d: got %s, want %s", tc.value, tc.value, tc.scale, got, tc.want)
		}
	}
}

func TestBulkMakeParamIntegerDecimalOverflow(t *testing.T) {
	col := columnStruct{ti: typeInfo{TypeId: typeDecimalN, Prec: 38, Scale: 37}}
	if _, err := new(Bulk).makeParam(int64(100), col); err == nil {
		t.Fatal("expected an error for a scaled integer exceeding 128 bits")
	}
}
