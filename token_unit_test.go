package mssql

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/golang-sql/sqlexp"
	"github.com/stretchr/testify/assert"
)

func TestRWCBuffer_Read(t *testing.T) {
	tests := []struct {
		name     string
		data     []byte
		readSize int
		wantN    int
		wantErr  error
		wantData string
	}{
		{
			name:     "read all data",
			data:     []byte("hello world"),
			readSize: 11,
			wantN:    11,
			wantErr:  nil,
			wantData: "hello world",
		},
		{
			name:     "read partial data",
			data:     []byte("hello world"),
			readSize: 5,
			wantN:    5,
			wantErr:  nil,
			wantData: "hello",
		},
		{
			name:     "read empty buffer",
			data:     []byte{},
			readSize: 10,
			wantN:    0,
			wantErr:  io.EOF,
			wantData: "",
		},
		{
			name:     "read with larger buffer",
			data:     []byte("hi"),
			readSize: 100,
			wantN:    2,
			wantErr:  nil,
			wantData: "hi",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rwc := RWCBuffer{buffer: bytes.NewReader(tt.data)}
			buf := make([]byte, tt.readSize)
			n, err := rwc.Read(buf)

			assert.Equal(t, tt.wantN, n, "Read() n")
			assert.Equal(t, tt.wantErr, err, "Read() error")

			if n > 0 {
				assert.Equal(t, tt.wantData, string(buf[:n]), "Read() data")
			}
		})
	}
}

func TestRWCBuffer_Write(t *testing.T) {
	tests := []struct {
		name    string
		data    []byte
		wantN   int
		wantErr error
	}{
		{
			name:    "write returns zero",
			data:    []byte("hello"),
			wantN:   0,
			wantErr: nil,
		},
		{
			name:    "write empty slice",
			data:    []byte{},
			wantN:   0,
			wantErr: nil,
		},
		{
			name:    "write nil slice",
			data:    nil,
			wantN:   0,
			wantErr: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rwc := RWCBuffer{buffer: bytes.NewReader([]byte{})}
			n, err := rwc.Write(tt.data)

			assert.Equal(t, tt.wantN, n, "Write() n")
			assert.Equal(t, tt.wantErr, err, "Write() error")
		})
	}
}

func TestRWCBuffer_Close(t *testing.T) {
	rwc := RWCBuffer{buffer: bytes.NewReader([]byte("test"))}
	err := rwc.Close()

	assert.NoError(t, err, "Close() error")

	// Verify we can still read after close (RWCBuffer.Close is a no-op)
	buf := make([]byte, 4)
	n, _ := rwc.Read(buf)
	assert.Equal(t, 4, n, "After Close(), Read() n")
}

func TestRWCBuffer_MultipleReads(t *testing.T) {
	data := []byte("hello world")
	rwc := RWCBuffer{buffer: bytes.NewReader(data)}

	// First read
	buf1 := make([]byte, 5)
	n1, err1 := rwc.Read(buf1)
	assert.Equal(t, 5, n1, "First Read() n")
	assert.NoError(t, err1, "First Read() error")
	assert.Equal(t, "hello", string(buf1), "First Read() data")

	// Second read
	buf2 := make([]byte, 6)
	n2, err2 := rwc.Read(buf2)
	assert.Equal(t, 6, n2, "Second Read() n")
	assert.NoError(t, err2, "Second Read() error")
	assert.Equal(t, " world", string(buf2), "Second Read() data")

	// Third read (EOF)
	buf3 := make([]byte, 1)
	n3, err3 := rwc.Read(buf3)
	assert.Equal(t, 0, n3, "Third Read() n")
	assert.Equal(t, io.EOF, err3, "Third Read() error")
}

func TestReadCancelConfirmation_Success(t *testing.T) {
	t.Parallel()
	tokChan := make(chan tokenStruct, 1)
	tokChan <- doneStruct{Status: doneAttn}
	result, _ := readCancelConfirmation(context.Background(), tokChan)
	if result != cancelConfirmationReceived {
		t.Fatalf("expected cancelConfirmationReceived, got %v", result)
	}
}

func TestReadCancelConfirmation_ChannelClosedWithoutConfirmation(t *testing.T) {
	t.Parallel()
	tokChan := make(chan tokenStruct)
	close(tokChan)
	result, _ := readCancelConfirmation(context.Background(), tokChan)
	if result != cancelConfirmationChannelClosed {
		t.Fatalf("expected cancelConfirmationChannelClosed, got %v", result)
	}
}

func TestReadCancelConfirmation_ContextCancelled(t *testing.T) {
	t.Parallel()
	tokChan := make(chan tokenStruct) // never sends
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, tokErr := readCancelConfirmation(ctx, tokChan)
	if result != cancelConfirmationUnavailable {
		t.Fatalf("expected cancelConfirmationUnavailable, got %v", result)
	}
	if tokErr != nil {
		t.Fatalf("expected nil tokErr for context cancellation, got %v", tokErr)
	}
}

func TestReadCancelConfirmation_SkipsNonAttnTokens(t *testing.T) {
	t.Parallel()
	tokChan := make(chan tokenStruct, 3)
	tokChan <- orderStruct{}
	tokChan <- doneStruct{Status: doneCount}
	tokChan <- doneStruct{Status: doneAttn}
	result, _ := readCancelConfirmation(context.Background(), tokChan)
	if result != cancelConfirmationReceived {
		t.Fatalf("expected cancelConfirmationReceived, got %v", result)
	}
}

func TestReadCancelConfirmation_PrioritizesBufferedTokenOverCancelledContext(t *testing.T) {
	t.Parallel()
	tokChan := make(chan tokenStruct, 1)
	tokChan <- doneStruct{Status: doneAttn}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, _ := readCancelConfirmation(ctx, tokChan)
	if result != cancelConfirmationReceived {
		t.Fatalf("expected cancelConfirmationReceived, got %v", result)
	}
}

func TestReadCancelConfirmation_ErrorTokenIsUnavailable(t *testing.T) {
	t.Parallel()
	tokChan := make(chan tokenStruct, 1)
	tokChan <- io.EOF
	result, tokErr := readCancelConfirmation(context.Background(), tokChan)
	if result != cancelConfirmationUnavailable {
		t.Fatalf("expected cancelConfirmationUnavailable, got %v", result)
	}
	if tokErr != io.EOF {
		t.Fatalf("expected io.EOF, got %v", tokErr)
	}
}

// RowsAffected and the message queue each read a response's row counts, and
// must agree on them.
func TestResponseRowCount(t *testing.T) {
	t.Parallel()
	const (
		cmdSelectInto = 0xc2
		cmdUpdate     = 0xc5
	)
	tests := []struct {
		name   string
		stream []byte
		want   int64
	}{
		{
			name: "assignment before an update in a batch",
			stream: concat(
				doneCountToken(tokenDone, doneMore, cmdSelect, 1),
				doneCountToken(tokenDone, doneFinal, cmdUpdate, 1),
			),
			want: 1,
		},
		{
			name: "assignment before an update in a procedure",
			stream: concat(
				doneCountToken(tokenDoneInProc, doneMore, cmdSelect, 1),
				doneCountToken(tokenDoneInProc, doneMore, cmdUpdate, 1),
				doneToken(tokenDoneProc, doneFinal),
			),
			want: 1,
		},
		{
			name: "assignment after a select in a batch",
			stream: concat(
				colMetadataInt4(), rowInt4(1), rowInt4(2),
				doneCountToken(tokenDone, doneMore, cmdSelect, 2),
				doneCountToken(tokenDone, doneFinal, cmdSelect, 1),
			),
			want: 2,
		},
		{
			name: "assignment after a select in a procedure",
			stream: concat(
				colMetadataInt4(), rowInt4(1), rowInt4(2),
				doneCountToken(tokenDoneInProc, doneMore, cmdSelect, 2),
				doneCountToken(tokenDoneInProc, doneMore, cmdSelect, 1),
				doneToken(tokenDoneProc, doneFinal),
			),
			want: 2,
		},
		{
			name:   "select into",
			stream: doneCountToken(tokenDone, doneFinal, cmdSelectInto, 3),
			want:   3,
		},
		{
			name: "two updates",
			stream: concat(
				doneCountToken(tokenDone, doneMore, cmdUpdate, 3),
				doneCountToken(tokenDone, doneFinal, cmdUpdate, 2),
			),
			want: 5,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			packets, ok := frameReplyPackets(tt.stream, 0)
			assert.True(t, ok)

			tp := startReading(newFuzzSession(packets), ctx, outputs{})
			assert.NoError(t, tp.iterateResponse())
			assert.Equal(t, tt.want, tp.rowCount, "RowsAffected")

			msgq := &sqlexp.ReturnMessage{}
			sqlexp.ReturnMessageInit(msgq)
			tp = startReading(newFuzzSession(packets), ctx, outputs{msgq: msgq})
			assert.NoError(t, tp.iterateResponse())
			_ = sqlexp.ReturnMessageEnqueue(ctx, msgq, msgSentinel{})
			var queued int64
			for done := false; !done; {
				switch m := msgq.Message(ctx).(type) {
				case sqlexp.MsgRowsAffected:
					queued += m.Count
				case msgSentinel:
					done = true
				}
			}
			assert.Equal(t, tt.want, queued, "message queue")
		})
	}
}
