package mssql

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
	"strings"
	"testing"
)

// returnValueStream is a RETURNVALUE token for an nvarchar OUTPUT parameter
// named @out holding value, followed by a DONE token.
func returnValueStream(value string) []byte {
	var s []byte
	s = append(s, byte(tokenReturnValue))
	s = binary.LittleEndian.AppendUint16(s, 1) // ParamOrdinal
	name := ucs2("@out")
	s = append(s, byte(len(name)/2))
	s = append(s, name...)
	s = append(s, 1)                             // Status
	s = binary.LittleEndian.AppendUint32(s, 0)   // UserType
	s = binary.LittleEndian.AppendUint16(s, 0)   // Flags
	s = append(s, typeNVarChar)                  // TypeId
	s = binary.LittleEndian.AppendUint16(s, 200) // max size
	s = append(s, 0x09, 0x04, 0xd0, 0x00, 0x34)  // collation
	v := ucs2(value)
	s = binary.LittleEndian.AppendUint16(s, uint16(len(v)))
	s = append(s, v...)
	s = append(s, byte(tokenDone))
	s = binary.LittleEndian.AppendUint16(s, 0) // status
	s = binary.LittleEndian.AppendUint16(s, 0) // current command
	s = binary.LittleEndian.AppendUint64(s, 0) // row count
	return s
}

// An OUTPUT parameter that cannot be scanned into its destination is
// reported as an error, and its value is not printed to standard output.
func TestOutputParamScanErrorIsNotPrinted(t *testing.T) {
	const value = "not-a-number-example-value"
	packets, ok := frameReplyPackets(returnValueStream(value), 0)
	if !ok {
		t.Fatal("could not frame the reply")
	}
	sess := newFuzzSession(packets)
	defer sess.buf.bufClose()

	var dest int
	outs := outputs{params: map[string]interface{}{"out": &dest}}

	stdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	printed := make(chan string)
	go func() {
		var b bytes.Buffer
		_, _ = io.Copy(&b, r)
		printed <- b.String()
	}()

	ch := make(chan tokenStruct, 5)
	go processSingleResponse(context.Background(), sess, ch, outs)
	var scanErr error
	for tok := range ch {
		if e, isErr := tok.(error); isErr && scanErr == nil {
			scanErr = e
		}
	}

	os.Stdout = stdout
	w.Close()
	out := <-printed

	if scanErr == nil {
		t.Fatal("expected the scan error on the token channel")
	}
	if strings.Contains(out, value) {
		t.Errorf("the OUTPUT parameter's value was printed to standard output: %q", out)
	}
}
