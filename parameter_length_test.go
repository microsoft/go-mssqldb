package mssql

import (
	"bytes"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/microsoft/go-mssqldb/msdsn"
)

func TestExplicitParameterLength(t *testing.T) {
	tests := []struct {
		name    string
		value   interface{}
		decl    string
		payload []byte
	}{
		{"varchar", VarCharParam{Value: "abc", Length: 32}, "varchar(32)", []byte("abc")},
		{"nchar", NCharParam{Value: "ab", Length: 32}, "nchar(32)", []byte{'a', 0, 'b', 0}},
		{"nchar shorter", NCharParam{Value: "a", Length: 32}, "nchar(32)", []byte{'a', 0}},
		{"nchar unicode", NCharParam{Value: "\U0001f600", Length: 2}, "nchar(2)", []byte{0x3d, 0xd8, 0, 0xde}},
		{"nchar empty", NCharParam{Length: 32}, "nchar(32)", []byte{}},
		{"nchar null", NCharParam{Value: "ignored", Length: 1, Null: true}, "nchar(1)", nil},
		{"nchar boundary", NCharParam{Value: strings.Repeat("a", 4000), Length: 4000}, "nchar(4000)", bytes.Repeat([]byte{'a', 0}, 4000)},
		{"legacy nchar", NChar("abc"), "nchar(3)", []byte{'a', 0, 'b', 0, 'c', 0}},
		{"varchar shorter", VarCharParam{Value: "a", Length: 32}, "varchar(32)", []byte("a")},
		{"unicode", NVarCharParam{Value: "\U0001f600", Length: 2}, "nvarchar(2)", []byte{0x3d, 0xd8, 0, 0xde}},
		{"binary", VarBinaryParam{Value: []byte{1, 2}, Length: 32}, "varbinary(32)", []byte{1, 2}},
		{"empty", VarCharParam{Length: 1}, "varchar(1)", []byte{}},
		{"empty unicode", NVarCharParam{Length: 1}, "nvarchar(1)", []byte{}},
		{"empty binary", VarBinaryParam{Length: 1}, "varbinary(1)", []byte{}},
		{"null", VarCharParam{Length: 32, Null: true}, "varchar(32)", nil},
		{"null unicode", NVarCharParam{Length: 32, Null: true}, "nvarchar(32)", nil},
		{"null binary", VarBinaryParam{Length: 32, Null: true}, "varbinary(32)", nil},
		{"max", VarCharParam{Value: "a", Length: MaxLength}, "varchar(max)", []byte("a")},
		{"max unicode", NVarCharParam{Value: "a", Length: MaxLength}, "nvarchar(max)", []byte{'a', 0}},
		{"max binary", VarBinaryParam{Value: []byte{1}, Length: MaxLength}, "varbinary(max)", []byte{1}},
		{"boundary", VarCharParam{Value: strings.Repeat("a", 8000), Length: 8000}, "varchar(8000)", []byte(strings.Repeat("a", 8000))},
		{"ordinary", "abc", "nvarchar(3)", []byte{'a', 0, 'b', 0, 'c', 0}},
		{"legacy varchar", VarChar("abc"), "varchar(3)", []byte("abc")},
		{"legacy max", VarCharMax("abc"), "varchar(max)", []byte("abc")},
		{"legacy unicode max", NVarCharMax("a"), "nvarchar(max)", []byte{'a', 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Conn{}
			nv := driver.NamedValue{Name: "value", Ordinal: 1, Value: tt.value}
			if err := c.CheckNamedValue(&nv); err != nil {
				t.Fatal(err)
			}
			s := &Stmt{c: c}
			params, decls, err := s.makeRPCParams([]namedValue{{Name: nv.Name, Value: nv.Value}}, false)
			if err != nil {
				t.Fatal(err)
			}
			if decls[0] != "@value "+tt.decl {
				t.Fatalf("declaration: %s", decls[0])
			}
			p := params[2]
			if !bytes.Equal(p.buffer, tt.payload) || (p.buffer == nil) != (tt.payload == nil) {
				t.Fatalf("payload mismatch")
			}
			var metadata, wire bytes.Buffer
			if err := writeTypeInfo(&metadata, &p.ti, false, msdsn.EncodeParameters{}); err != nil {
				t.Fatal(err)
			}
			if err := p.ti.Writer(&wire, p.ti, p.buffer, msdsn.EncodeParameters{}); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(tt.decl, "max") {
				want := len(tt.payload)
				if tt.payload == nil {
					want = 0xffff
				}
				if int(binary.LittleEndian.Uint16(wire.Bytes())) != want || !bytes.Equal(wire.Bytes()[2:], tt.payload) {
					t.Fatal("incorrect value framing")
				}
				if int(binary.LittleEndian.Uint16(metadata.Bytes()[1:])) != p.ti.Size {
					t.Fatal("incorrect declared capacity")
				}
			}
		})
	}
}

func TestExplicitParameterInvalidLength(t *testing.T) {
	for _, value := range []interface{}{
		NCharParam{}, NCharParam{Length: -2}, NCharParam{Length: MaxLength}, NCharParam{Length: 4001},
		NCharParam{Value: "ab", Length: 1}, NCharParam{Value: "\U0001f600", Length: 1},
		NCharParam{Length: MaxLength, Null: true},
		VarCharParam{}, VarCharParam{Length: -2}, VarCharParam{Length: 8001},
		NVarCharParam{}, NVarCharParam{Length: -2}, NVarCharParam{Length: 4001},
		VarBinaryParam{}, VarBinaryParam{Length: -2}, VarBinaryParam{Length: 8001},
		VarCharParam{Value: "ab", Length: 1}, NVarCharParam{Value: "\U0001f600", Length: 1},
		VarBinaryParam{Value: []byte{1, 2}, Length: 1}, VarCharParam{Length: 0, Null: true},
	} {
		if _, err := (&Stmt{c: &Conn{}}).makeParam(value); err == nil {
			t.Errorf("expected validation error for %T", value)
		}
	}
}

func TestExplicitParameterRejectsOutput(t *testing.T) {
	conn := &Conn{}
	for _, value := range []driver.Value{
		&VarCharParam{Length: 10},
		&NVarCharParam{Length: 10},
		&VarBinaryParam{Length: 10},
	} {
		t.Run(fmt.Sprintf("%T", value), func(t *testing.T) {
			named := driver.NamedValue{Name: "value", Value: sql.Out{Dest: value}}
			if err := conn.CheckNamedValue(&named); err != nil {
				t.Fatal(err)
			}
			if _, err := (&Stmt{c: conn}).makeParam(named.Value); err == nil || !strings.Contains(err.Error(), "input-only") {
				t.Fatalf("expected input-only error, got %v", err)
			}
		})
	}
}

func TestNCharParamRejectsOutput(t *testing.T) {
	for _, in := range []bool{false, true} {
		value := NCharParam{Value: "a", Length: 10}
		c := &Conn{}
		nv := driver.NamedValue{Name: "value", Value: sql.Out{Dest: &value, In: in}}
		if err := c.CheckNamedValue(&nv); err != nil {
			t.Fatal(err)
		}
		if _, err := (&Stmt{c: c}).makeParam(nv.Value); err == nil || !strings.Contains(err.Error(), "input-only") {
			t.Fatalf("expected input-only error, got %v", err)
		}
	}
}
