package mssql

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Integers copied into an nchar, nvarchar or ntext column must be sent as UTF-16 text, like strings are.
func TestBulkMakeParamIntegerToUnicodeColumn(t *testing.T) {
	values := []struct {
		name string
		val  interface{}
		want string
	}{
		{"int", 1234, "1234"},
		{"int8", int8(-12), "-12"},
		{"int16", int16(1234), "1234"},
		{"int32", int32(12345), "12345"},
		{"int64", int64(123456), "123456"},
	}
	columns := map[string]uint8{
		"nvarchar": typeNVarChar,
		"nchar":    typeNChar,
		"ntext":    typeNText,
	}
	for colName, typeID := range columns {
		for _, tc := range values {
			t.Run(colName+"/"+tc.name, func(t *testing.T) {
				bulk := &Bulk{cn: &Conn{sess: &tdsSession{}}}
				col := columnStruct{ti: typeInfo{TypeId: typeID, Size: 100}}

				param, err := bulk.makeParam(tc.val, col)

				assert.NoError(t, err)
				assert.Equal(t, str2ucs2(tc.want), param.buffer)
				assert.Equal(t, len(param.buffer), param.ti.Size)
			})
		}
	}
}
