package mssql

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"iter"
	"math"
	"reflect"
	"strings"
	"unicode/utf16"

	"github.com/microsoft/go-mssqldb/msdsn"
)

// NewTVPStream returns a table-valued parameter that reads rows during statement
// execution. T must be a struct with the same field and tag rules as a slice TVP.
// Each included column must have an inferable SQL type.
// A non-nil iterator that yields no rows sends an empty table.
//
// The driver consumes rows synchronously and stops on the first yielded error.
// It does not replay a consumed iterator. A single-use iterator requires a fresh
// source for each execution. The source must honor yield returning false and
// should use the statement's context for its own blocking operations.
func NewTVPStream[T any](typeName string, rows iter.Seq2[T, error]) TVP {
	source := tvpStreamSource{rowType: reflect.TypeFor[T]()}
	if rows != nil {
		source.each = func(ctx context.Context, writeRow func(reflect.Value) error) error {
			var current T
			value := reflect.ValueOf(&current).Elem()
			for row, err := range rows {
				if err != nil {
					return err
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				current = row
				if err := writeRow(value); err != nil {
					return err
				}
			}
			return ctx.Err()
		}
	}
	return TVP{TypeName: typeName, Value: source}
}

type tvpStreamSource struct {
	rowType reflect.Type
	each    func(context.Context, func(reflect.Value) error) error
}

type tvpStreamParam struct {
	source  tvpStreamSource
	columns []columnStruct
	fields  []int
	kinds   []reflect.Kind
}

func (tvp TVP) makeStreamParam(source tvpStreamSource, encoding msdsn.EncodeParameters) (param, error) {
	if source.each == nil {
		return param{}, fmt.Errorf("mssql: streaming TVP %q requires a non-nil iterator", tvp.TypeName)
	}
	if source.rowType.Kind() != reflect.Struct {
		return param{}, fmt.Errorf("mssql: streaming TVP row type %s must be a struct", source.rowType)
	}
	schema, name, err := streamTVPName(tvp.TypeName)
	if err != nil {
		return param{}, err
	}
	columns, fields, err := tvp.columnTypesFor(source.rowType)
	if err != nil {
		return param{}, err
	}
	if len(columns) >= 0xffff {
		return param{}, fmt.Errorf("mssql: streaming TVP %q has too many columns", tvp.TypeName)
	}
	kinds := make([]reflect.Kind, len(fields))
	for i, fieldIdx := range fields {
		field := source.rowType.Field(fieldIdx)
		if columns[i].ti.TypeId == typeNull {
			return param{}, fmt.Errorf("mssql: cannot infer a SQL type for streaming TVP field %s (%s)", field.Name, field.Type)
		}
		if columns[i].Flags == fDefault {
			continue
		}
		if !field.IsExported() {
			return param{}, fmt.Errorf("mssql: streaming TVP field %s must be exported or skipped", field.Name)
		}
		if field.Type.PkgPath() == "" {
			switch field.Type.Kind() {
			case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
				reflect.Uint8, reflect.Float32, reflect.Float64, reflect.String:
				kinds[i] = field.Type.Kind()
			case reflect.Slice:
				if field.Type == reflect.TypeFor[[]byte]() {
					kinds[i] = reflect.Slice
				}
			}
		}
	}
	metadata := bytes.NewBuffer(make([]byte, 0, 20+10*len(columns)))
	if err := writeTVPMetadata(metadata, schema, name, columns, encoding); err != nil {
		return param{}, err
	}
	return param{
		ti:     typeInfo{TypeId: typeTvp, UdtInfo: udtInfo{TypeName: name, SchemaName: schema}},
		buffer: metadata.Bytes(),
		tvp:    &tvpStreamParam{source: source, columns: columns, fields: fields, kinds: kinds},
	}, nil
}

func streamTVPName(typeName string) (schema, name string, err error) {
	if strings.TrimSpace(typeName) == "" {
		return "", "", ErrorEmptyTVPTypeName
	}
	parts := splitMultiPartID(typeName)
	if len(parts) > 2 {
		return "", "", ErrorObjectName
	}
	for i, part := range parts {
		part = strings.TrimSpace(part)
		identifier, quoted := unquoteID(part)
		if !quoted {
			if !isProc(part) || strings.ContainsAny(part, "[]\"") {
				return "", "", ErrorObjectName
			}
			identifier = part
		}
		if identifier == "" {
			return "", "", ErrorObjectName
		}
		if len(str2ucs2(identifier)) > 2*128 {
			return "", "", fmt.Errorf("mssql: streaming TVP identifier %q exceeds 128 UTF-16 code units", identifier)
		}
		parts[i] = identifier
	}
	if len(parts) == 2 {
		return parts[0], parts[1], nil
	}
	return "", parts[0], nil
}

type tvpWriter interface {
	io.Writer
	io.ByteWriter
}

func (p *tvpStreamParam) writeRows(ctx context.Context, w tvpWriter, encoding msdsn.EncodeParameters) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stmt := newTVPRowStmt()
	var scratch tvpRowScratch
	err := p.source.each(ctx, func(row reflect.Value) error {
		if err := w.WriteByte(_TVP_ROW_TOKEN); err != nil {
			return err
		}
		for i, fieldIdx := range p.fields {
			column := &p.columns[i]
			if column.Flags == fDefault {
				continue
			}
			field := row.Field(fieldIdx)
			kind := p.kinds[i]
			if kind == reflect.Invalid {
				if err := stmt.writeTVPCell(w, field, column, encoding); err != nil {
					return err
				}
				continue
			}
			if err := scratch.writeCell(w, field, kind, column.ti.Size); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return w.WriteByte(_TVP_END_TOKEN)
}

type tvpRowScratch struct {
	prefix [12]byte
	text   []byte
}

func (s *tvpRowScratch) writeCell(w io.Writer, field reflect.Value, kind reflect.Kind, size int) error {
	var bits uint64
	switch kind {
	case reflect.String:
		s.text = s.text[:0]
		for _, r := range field.String() {
			if r <= 0xffff {
				s.text = binary.LittleEndian.AppendUint16(s.text, uint16(r))
			} else {
				high, low := utf16.EncodeRune(r)
				s.text = binary.LittleEndian.AppendUint16(s.text, uint16(high))
				s.text = binary.LittleEndian.AppendUint16(s.text, uint16(low))
			}
		}
		return s.writePLP(w, s.text, false)
	case reflect.Slice:
		return s.writePLP(w, field.Bytes(), field.IsNil())
	case reflect.Bool:
		if field.Bool() {
			bits = 1
		}
	case reflect.Uint8:
		bits = field.Uint()
	case reflect.Float32:
		bits = uint64(math.Float32bits(float32(field.Float())))
	case reflect.Float64:
		bits = math.Float64bits(field.Float())
	default:
		bits = uint64(field.Int())
	}
	s.prefix[0] = byte(size)
	binary.LittleEndian.PutUint64(s.prefix[1:], bits)
	_, err := w.Write(s.prefix[:1+size])
	return err
}

func (s *tvpRowScratch) writePLP(w io.Writer, data []byte, null bool) error {
	if null {
		binary.LittleEndian.PutUint64(s.prefix[:], _PLP_NULL)
		_, err := w.Write(s.prefix[:8])
		return err
	}
	binary.LittleEndian.PutUint64(s.prefix[:], _UNKNOWN_PLP_LEN)
	if len(data) == 0 {
		clear(s.prefix[8:])
		_, err := w.Write(s.prefix[:])
		return err
	}
	for offset := 8; len(data) > 0; offset = 0 {
		chunkSize := min(uint64(len(data)), math.MaxUint32)
		binary.LittleEndian.PutUint32(s.prefix[offset:], uint32(chunkSize))
		if _, err := w.Write(s.prefix[:offset+4]); err != nil {
			return err
		}
		if _, err := w.Write(data[:chunkSize]); err != nil {
			return err
		}
		data = data[chunkSize:]
	}
	clear(s.prefix[:4])
	_, err := w.Write(s.prefix[:4])
	return err
}
