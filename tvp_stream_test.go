package mssql

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestTVPStreamMatchesSlice(t *testing.T) {
	type row struct {
		ID           int64  `tvp:"@identity"`
		Skip         string `tvp:"-"`
		Count        int32
		Tiny         uint8
		Enabled      bool
		Float32      float32
		Float64      float64
		Text         string
		Data         []byte
		Null         sql.NullString
		Guid         UniqueIdentifier
		OptionalID   *int64
		OptionalText *string
	}
	negativeZero := math.Copysign(0, -1)
	optionalID, optionalText := int64(7), "optional"
	for _, guidConversion := range []bool{false, true} {
		for _, rows := range [][]row{
			{},
			{
				{
					Count: -42, Tiny: 255, Enabled: true, Float32: -1.25, Float64: -2.5,
					Text: "abc世界𐐀", Data: []byte{1, 2}, Guid: UniqueIdentifier{1, 2, 3},
					OptionalID: &optionalID, OptionalText: &optionalText,
				},
				{Float32: float32(negativeZero), Float64: negativeZero, Text: "\xff", Data: []byte{}, Null: sql.NullString{String: "value", Valid: true}},
				{},
			},
		} {
			stmt := &Stmt{c: &Conn{sess: &tdsSession{}}}
			stmt.c.sess.encoding.GuidConversion = guidConversion
			buffered, err := stmt.makeParam(TVP{TypeName: "dbo.Sample", Value: rows})
			if err != nil {
				t.Fatal(err)
			}
			streamed, err := stmt.makeParam(NewTVPStream("dbo.Sample", func(yield func(row, error) bool) {
				for _, row := range rows {
					if !yield(row, nil) {
						return
					}
				}
			}))
			if err != nil {
				t.Fatal(err)
			}
			buf := bytes.NewBuffer(streamed.buffer)
			if err := streamed.tvp.writeRows(t.Context(), buf, stmt.c.sess.encoding); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(buf.Bytes(), buffered.buffer) {
				t.Fatalf("streamed %x, buffered %x", buf.Bytes(), buffered.buffer)
			}
		}
	}
}

func TestTVPStreamValidation(t *testing.T) {
	type row struct{ Number int32 }
	type skippedRow struct {
		Number int32 `tvp:"-"`
	}
	stmt := &Stmt{c: &Conn{sess: &tdsSession{}}}
	unexpectedCall := func(func(row, error) bool) { t.Fatal("source invoked during parameter preparation") }
	maxIdentifier := strings.Repeat("𐐀", 64) // 128 UTF-16 code units
	for _, tvp := range []TVP{
		NewTVPStream[row]("dbo.Sample", nil),
		NewTVPStream("", unexpectedCall),
		NewTVPStream("db.dbo.Sample", unexpectedCall),
		NewTVPStream("dbo.Bad[Name", unexpectedCall),
		NewTVPStream("dbo.[]", unexpectedCall),
		NewTVPStream("dbo.["+maxIdentifier+"a]", unexpectedCall),
		NewTVPStream("dbo.Sample", func(func(*row, error) bool) { t.Fatal("invalid source invoked") }),
		NewTVPStream("dbo.Sample", func(func(struct{ hidden int }, error) bool) { t.Fatal("invalid source invoked") }),
		NewTVPStream("dbo.Sample", func(func(skippedRow, error) bool) { t.Fatal("invalid source invoked") }),
	} {
		if _, err := stmt.makeParam(tvp); err == nil {
			t.Errorf("accepted invalid TVP %q", tvp.TypeName)
		}
	}

	for _, tc := range []struct{ typeName, declaration string }{
		{"[dbo].[a]]b.c]", "@p1 [dbo].[a]]b.c] READONLY"},
		{"[" + maxIdentifier + "]", "@p1 [" + maxIdentifier + "] READONLY"},
	} {
		args := []namedValue{{Ordinal: 1, Value: NewTVPStream(tc.typeName, unexpectedCall)}}
		decl, err := stmt.buildParametersForColumnEncryption(args)
		if err != nil || decl != tc.declaration {
			t.Errorf("declaration = %q, want %q, err = %v", decl, tc.declaration, err)
		}
	}
}

type nullDefaultTVPCell struct{ Valid bool }

func (v nullDefaultTVPCell) Value() (driver.Value, error) {
	if v.Valid {
		return "value", nil
	}
	return nil, nil
}

func TestTVPStreamRequiresStableColumnTypes(t *testing.T) {
	var sourceCalls int
	type interfaceRow struct{ Cell any }
	type identityRow struct {
		Cell any `tvp:"@identity"`
	}
	type valuerRow struct{ Cell nullDefaultTVPCell }
	for _, tc := range []struct {
		name string
		tvp  TVP
	}{
		{"interface", NewTVPStream("dbo.Sample", func(yield func(interfaceRow, error) bool) {
			sourceCalls++
			yield(interfaceRow{Cell: "value"}, nil)
		})},
		{"interface identity column", NewTVPStream("dbo.Sample", func(yield func(identityRow, error) bool) {
			sourceCalls++
			yield(identityRow{}, nil)
		})},
		{"valuer with untyped NULL default", NewTVPStream("dbo.Sample", func(yield func(valuerRow, error) bool) {
			sourceCalls++
			yield(valuerRow{Cell: nullDefaultTVPCell{Valid: true}}, nil)
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sourceCalls = 0
			transport := &countingTransport{reader: bytes.NewReader(makeDoneReplyPacket(0))}
			buf := newTdsBuffer(512, transport)
			defer buf.bufClose()
			conn := &Conn{sess: &tdsSession{buf: buf}, connectionGood: true}
			stmt := &Stmt{c: conn, query: "dbo.Consume"}
			_, err := stmt.ExecContext(t.Context(), []driver.NamedValue{{Value: tc.tvp}})
			_, writes := transport.counts()
			if err == nil || !strings.Contains(err.Error(), "Cell") || sourceCalls != 0 || writes != 0 || !conn.IsValid() {
				t.Fatalf("got err %v, %d source calls, %d writes, connection valid %v", err, sourceCalls, writes, conn.IsValid())
			}
		})
	}
}

func TestTVPStreamRPCArguments(t *testing.T) {
	type row struct{ Value []byte }
	run := func(first, second TVP) []byte {
		t.Helper()
		transport := &countingTransport{reader: bytes.NewReader(makeDoneReplyPacket(0))}
		buf := newTdsBuffer(512, transport)
		defer buf.bufClose()
		stmt := &Stmt{c: &Conn{sess: &tdsSession{buf: buf}, connectionGood: true}, query: "dbo.Consume"}
		if _, err := stmt.ExecContext(t.Context(), []driver.NamedValue{
			{Name: "first", Value: first},
			{Name: "second", Value: second},
			{Name: "suffix", Value: "end"},
		}); err != nil {
			t.Fatal(err)
		}
		return transport.writes.Bytes()
	}
	values := []row{{bytes.Repeat([]byte{1}, 1_000)}, {bytes.Repeat([]byte{2}, 1_000)}}
	stream := NewTVPStream("dbo.Sample", func(yield func(row, error) bool) {
		data := make([]byte, 1_000)
		for _, value := range values {
			copy(data, value.Value)
			if !yield(row{data}, nil) {
				return
			}
		}
	})
	empty := NewTVPStream("dbo.Sample", func(func(row, error) bool) {})
	if wire := run(stream, empty); !bytes.Equal(wire, run(
		TVP{TypeName: "dbo.Sample", Value: values},
		TVP{TypeName: "dbo.Sample", Value: []row{}},
	)) {
		t.Fatal("RPC changed when using streamed arguments")
	}
}

type streamingTVPValuer struct{ err error }

func (v streamingTVPValuer) Value() (driver.Value, error) {
	if v.err != nil {
		return nil, v.err
	}
	return int64(1), nil
}

func TestTVPStreamProducerError(t *testing.T) {
	const packetSize = 512
	type row struct {
		Value []byte
		Cell  streamingTVPValuer
	}
	recovery := append(makeDoneReplyPacket(doneError), makeDoneReplyPacket(doneAttn)...)
	for _, tc := range []struct {
		name        string
		reply       []byte
		size        int
		valid       bool
		valuerError bool
	}{
		{name: "before write", valid: true},
		{name: "after write", reply: recovery, size: 150_000, valid: true},
		{name: "valuer error after write", reply: recovery, size: 2_000, valid: true, valuerError: true},
		{name: "missing acknowledgement", reply: makeDoneReplyPacket(doneError), size: 2_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The large case wraps the packet sequence number before the error.
			reply := tc.reply
			if tc.valid {
				reply = append(reply, makeDoneReplyPacket(0)...)
			}
			transport := &countingTransport{reader: bytes.NewReader(reply)}
			buf := newTdsBuffer(packetSize, transport)
			t.Cleanup(buf.bufClose)
			conn := &Conn{sess: &tdsSession{buf: buf}, connectionGood: true, resetSession: true}
			stmt := &Stmt{c: conn, query: "dbo.Consume"}
			sourceErr := errors.New("source failure")
			stream := NewTVPStream("dbo.Sample", func(yield func(row, error) bool) {
				if tc.size > 0 && !yield(row{Value: make([]byte, tc.size)}, nil) {
					t.Fatal("driver stopped before source error")
				}
				_, writes := transport.counts()
				if (writes > 0) != (tc.size > 0) {
					t.Fatalf("got %d writes during iteration", writes)
				}
				var next row
				yieldErr := sourceErr
				if tc.valuerError {
					next.Cell.err = sourceErr
					yieldErr = nil
				}
				if yield(next, yieldErr) {
					t.Fatal("iterator continued after error")
				}
			})
			_, err := stmt.ExecContext(context.Background(), []driver.NamedValue{{Value: stream}})
			if !errors.Is(err, sourceErr) || errors.Is(err, driver.ErrBadConn) {
				t.Fatalf("got %v, want source error without retry", err)
			}
			if conn.IsValid() != tc.valid {
				t.Fatalf("connection valid = %v", conn.IsValid())
			}
			wire := transport.writes.Bytes()
			if tc.size == 0 {
				if len(wire) != 0 || !conn.resetSession {
					t.Fatal("local abort sent bytes or lost session reset")
				}
			} else {
				assertStreamingAbortPackets(t, wire, packetSize, 0x08)
			}
			if tc.valid {
				if _, err := stmt.ExecContext(t.Context(), nil); err != nil {
					t.Fatalf("connection reuse: %v", err)
				}
			}
		})
	}
}

func TestTVPStreamProducerPanic(t *testing.T) {
	type row struct{ Payload []byte }
	for _, tc := range []struct {
		name  string
		size  int
		valid bool
	}{
		{"before write", 0, true},
		{"after write", 2_000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := &countingTransport{reader: bytes.NewReader(makeDoneReplyPacket(0))}
			buf := newTdsBuffer(512, transport)
			conn := &Conn{sess: &tdsSession{buf: buf}, connectionGood: true, resetSession: true}
			defer conn.Close()
			stmt := &Stmt{c: conn, query: "dbo.Consume"}
			const producerPanic = "producer panic"
			stream := NewTVPStream("dbo.Sample", func(yield func(row, error) bool) {
				if tc.size > 0 && !yield(row{Payload: make([]byte, tc.size)}, nil) {
					t.Fatal("driver stopped before source panic")
				}
				panic(producerPanic)
			})
			func() {
				defer func() {
					if got := recover(); got != producerPanic {
						t.Fatalf("got panic %v, want %q", got, producerPanic)
					}
				}()
				_, _ = stmt.ExecContext(t.Context(), []driver.NamedValue{{Value: stream}})
			}()
			_, writes := transport.counts()
			if conn.IsValid() != tc.valid || (writes == 0) != tc.valid {
				t.Fatalf("connection valid %v, packet writes %d", conn.IsValid(), writes)
			}
			if tc.valid {
				if !conn.resetSession {
					t.Fatal("local abort lost session reset")
				}
				if _, err := stmt.ExecContext(t.Context(), nil); err != nil {
					t.Fatalf("connection reuse: %v", err)
				}
			}
		})
	}
}

func assertStreamingAbortPackets(t *testing.T, wire []byte, packetSize int, firstStatus byte) {
	t.Helper()
	if len(wire) <= headerSize || (len(wire)-headerSize)%packetSize != 0 {
		t.Fatalf("got %d wire bytes, want full RPC packets followed by ATTENTION", len(wire))
	}
	for seq := byte(1); len(wire) > headerSize; seq++ {
		header := wire[:headerSize]
		if packetType(header[0]) != packRPCRequest || header[1] != firstStatus ||
			binary.BigEndian.Uint16(header[2:]) != uint16(packetSize) || header[6] != seq {
			t.Fatalf("invalid RPC packet before ATTENTION: %x", header)
		}
		wire = wire[packetSize:]
		firstStatus = 0
	}
	if packetType(wire[0]) != packAttention || wire[1] != packetStatusEOM ||
		binary.BigEndian.Uint16(wire[2:]) != uint16(headerSize) || wire[6] != 1 {
		t.Fatalf("invalid ATTENTION packet %x", wire)
	}
}

func TestTVPStreamAbortReply(t *testing.T) {
	packet := func(typ packetType, status byte, seq byte, payload []byte) []byte {
		p := make([]byte, headerSize+len(payload))
		p[0], p[1], p[6] = byte(typ), status, seq
		binary.BigEndian.PutUint16(p[2:], uint16(len(p)))
		copy(p[headerSize:], payload)
		return p
	}
	done := makeDoneReplyPacket(doneAttn | doneInxact)[headerSize:]
	interrupted := packet(packReply, 1, 1, append(infoLikeToken(tokenInfo), makeDoneReplyPacket(doneError)[headerSize:]...))
	doneProc := bytes.Clone(done)
	doneProc[0] = byte(tokenDoneProc)
	rollback := append([]byte{byte(tokenEnvChange), 3, 0, envTypRollbackTran, 0, 0}, done...)
	for _, tc := range []struct {
		name  string
		reply []byte
		valid bool
	}{
		{"final DONE_ATTN", packet(packReply, 1, 1, done), true},
		{"split DONE_ATTN", append(packet(packReply, 0, 1, done[:5]), packet(packReply, 1, 2, done[5:])...), true},
		{"interrupted RPC before DONE_ATTN", append(bytes.Clone(interrupted), packet(packReply, 1, 1, done)...), true},
		{"interrupted RPC without acknowledgement", interrupted, false},
		{"DONEPROC", packet(packReply, 1, 1, doneProc), false},
		{"non-final acknowledgement", makeDoneReplyPacket(doneAttn | doneMore), false},
		{"missing EOM", packet(packReply, 2, 1, done), false},
		{"rollback before DONE", packet(packReply, 1, 1, rollback), false},
		{"trailing token", packet(packReply, 1, 1, append(bytes.Clone(done), byte(tokenDone))), false},
		{"wrong continuation type", append(packet(packReply, 0, 1, done[:5]), packet(packRPCRequest, 1, 2, done[5:])...), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := &countingTransport{reader: bytes.NewReader(tc.reply)}
			buf := newTdsBuffer(512, transport)
			defer buf.bufClose()
			buf.BeginPacket(packRPCRequest, false)
			conn := &Conn{sess: &tdsSession{buf: buf, tranid: 42}, connectionGood: true, inTransaction: true}
			err := conn.abortStreamingRPC(t.Context())
			if (err == nil) != tc.valid || conn.IsValid() != tc.valid || tc.valid && conn.sess.tranid != 42 {
				t.Fatalf("got err %v, connection valid %v, transaction descriptor %d", err, conn.IsValid(), conn.sess.tranid)
			}
		})
	}
}

type closeCountingConn struct {
	net.Conn
	closes atomic.Int32
}

func (c *closeCountingConn) Close() error {
	if c.closes.Add(1) != 1 {
		return errors.New("transport closed more than once")
	}
	return c.Conn.Close()
}

type writeNotifyingConn struct {
	closeCountingConn
	started chan struct{}
}

func (c *writeNotifyingConn) Write(p []byte) (int, error) {
	close(c.started)
	return c.Conn.Write(p)
}

func TestTVPStreamAbortDrainTimeout(t *testing.T) {
	const packetSize = 512
	type row struct{ Data []byte }
	// Split the DONE token after its status, leaving the next packet unsent.
	partialDone := makeDoneReplyPacket(doneAttn)[:headerSize+3]
	partialDone[1] = 0
	binary.BigEndian.PutUint16(partialDone[2:], uint16(len(partialDone)))
	for _, tc := range []struct {
		name  string
		reply []byte
	}{
		{name: "no reply"},
		{name: "partial DONE_ATTN", reply: partialDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, server := net.Pipe()
				transport := &closeCountingConn{Conn: client}
				buf := newTdsBuffer(packetSize, transport)
				release := buf.bufClose
				releases := 0
				buf.bufClose = func() {
					releases++
					if releases == 1 {
						release()
					}
				}
				conn := &Conn{sess: &tdsSession{buf: buf}, connectionGood: true}
				stmt := &Stmt{c: conn, query: "dbo.Consume"}
				sourceErr := errors.New("source failure")
				stream := NewTVPStream("dbo.Sample", func(yield func(row, error) bool) {
					if yield(row{make([]byte, packetSize)}, nil) {
						yield(row{}, sourceErr)
					}
				})
				execDone := make(chan struct{})
				var execErr error
				go func() {
					defer close(execDone)
					_, execErr = stmt.ExecContext(t.Context(), []driver.NamedValue{{Value: stream}})
				}()
				t.Cleanup(func() {
					_ = server.Close()
					<-execDone
					for range 2 {
						if err := conn.Close(); err != nil {
							t.Errorf("close after cancellation: %v", err)
						}
					}
					if closes := transport.closes.Load(); closes != 1 || releases != 1 {
						t.Errorf("got %d transport closes and %d buffer releases, want one each", closes, releases)
					}
				})

				// Bound peer I/O even if the expected request sequence changes.
				if err := server.SetDeadline(time.Now().Add(2 * cancelDrainTimeout)); err != nil {
					t.Fatal(err)
				}
				wire := make([]byte, packetSize+headerSize)
				if _, err := io.ReadFull(server, wire); err != nil {
					t.Fatalf("reading RPC and ATTENTION: %v", err)
				}
				assertStreamingAbortPackets(t, wire, packetSize, 0)
				if len(tc.reply) != 0 {
					if _, err := server.Write(tc.reply); err != nil {
						t.Fatalf("writing partial DONE_ATTN: %v", err)
					}
				}

				time.Sleep(cancelDrainTimeout - time.Nanosecond)
				synctest.Wait()
				select {
				case <-execDone:
					t.Fatalf("execution returned before the drain timeout: %v", execErr)
				default:
				}
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				select {
				case <-execDone:
					if !errors.Is(execErr, sourceErr) || errors.Is(execErr, driver.ErrBadConn) || conn.IsValid() {
						t.Fatalf("execution returned %v, connection valid = %v", execErr, conn.IsValid())
					}
				default:
					t.Fatal("execution did not return at the drain timeout")
				}
				select {
				case <-conn.sess.readDone:
				default:
					t.Fatal("response reader did not finish")
				}
				if closes := transport.closes.Load(); closes != 1 || releases != 0 {
					t.Fatalf("before Conn.Close got %d transport closes and %d buffer releases", closes, releases)
				}
			})
		})
	}
}

func TestTVPStreamCancellationDuringWrite(t *testing.T) {
	type row struct{ Data []byte }
	client, server := net.Pipe()
	defer server.Close()
	started := make(chan struct{})
	transport := &writeNotifyingConn{closeCountingConn: closeCountingConn{Conn: client}, started: started}
	buf := newTdsBuffer(512, transport)
	release := buf.bufClose
	releases := 0
	buf.bufClose = func() {
		releases++
		if releases == 1 {
			release()
		}
	}
	conn := &Conn{sess: &tdsSession{buf: buf}, connectionGood: true}
	t.Cleanup(func() {
		for range 2 {
			if err := conn.Close(); err != nil {
				t.Errorf("close after cancellation: %v", err)
			}
		}
		if closes := transport.closes.Load(); closes != 1 {
			t.Errorf("transport closed %d times, want 1", closes)
		}
		if releases != 1 {
			t.Errorf("packet buffers released %d times, want 1", releases)
		}
	})
	stmt := &Stmt{c: conn, query: "dbo.Consume"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		select {
		case <-started:
			cancel()
		case <-ctx.Done():
		}
	}()

	stream := NewTVPStream("dbo.Sample", func(yield func(row, error) bool) {
		yield(row{make([]byte, 2_048)}, nil)
	})
	_, err := stmt.ExecContext(ctx, []driver.NamedValue{{Value: stream}})
	if !errors.Is(err, context.Canceled) || errors.Is(err, driver.ErrBadConn) || conn.IsValid() {
		t.Fatalf("canceled write returned %v, connection valid = %v", err, conn.IsValid())
	}
}

func TestTVPStreamCancellationBetweenWrites(t *testing.T) {
	const packetSize = 512
	type row struct{ Data []byte }
	transport := &countingTransport{reader: bytes.NewReader(makeDoneReplyPacket(doneAttn))}
	buf := newTdsBuffer(packetSize, transport)
	t.Cleanup(buf.bufClose)
	conn := &Conn{sess: &tdsSession{buf: buf}, connectionGood: true}
	stmt := &Stmt{c: conn, query: "dbo.Consume"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream := NewTVPStream("dbo.Sample", func(yield func(row, error) bool) {
		if !yield(row{make([]byte, 2_048)}, nil) {
			t.Fatal("unexpected stop")
		}
		cancel()
		if yield(row{}, nil) {
			t.Fatal("iterator continued after context cancellation")
		}
	})
	_, err := stmt.QueryContext(ctx, []driver.NamedValue{{Value: stream}})
	if !errors.Is(err, context.Canceled) || !conn.IsValid() {
		t.Fatalf("between-write cancellation returned %v, connection valid = %v", err, conn.IsValid())
	}
	assertStreamingAbortPackets(t, transport.writes.Bytes(), packetSize, 0)
}

type shortWriteTransport struct{ discardRWC }

func (shortWriteTransport) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestTVPStreamShortWrite(t *testing.T) {
	type row struct{ Data []byte }
	buf := newTdsBuffer(512, shortWriteTransport{})
	t.Cleanup(buf.bufClose)
	conn := &Conn{sess: &tdsSession{buf: buf}, connectionGood: true}
	stmt := &Stmt{c: conn, query: "dbo.Consume"}
	stream := NewTVPStream("dbo.Sample", func(yield func(row, error) bool) {
		yield(row{make([]byte, 2_048)}, nil)
	})
	_, err := stmt.ExecContext(t.Context(), []driver.NamedValue{{Value: stream}})
	if !errors.Is(err, io.ErrShortWrite) || errors.Is(err, driver.ErrBadConn) || conn.IsValid() {
		t.Fatalf("short write returned %v, connection valid = %v", err, conn.IsValid())
	}
}

func TestTVPStreamAttentionShortWrite(t *testing.T) {
	buf := newTdsBuffer(512, shortWriteTransport{})
	t.Cleanup(buf.bufClose)
	conn := &Conn{sess: &tdsSession{buf: buf}, connectionGood: true}

	if err := conn.abortStreamingRPC(t.Context()); !errors.Is(err, io.ErrShortWrite) || conn.IsValid() {
		t.Fatalf("short ATTENTION write returned %v, connection valid = %v", err, conn.IsValid())
	}
}

func TestTVPStreamSourceBadConn(t *testing.T) {
	type row struct{ Number int32 }
	buf := newTdsBuffer(512, discardRWC{})
	t.Cleanup(buf.bufClose)
	conn := &Conn{sess: &tdsSession{buf: buf}, connectionGood: true}
	stmt := &Stmt{c: conn, query: "dbo.Consume"}
	stream := NewTVPStream("dbo.Sample", func(yield func(row, error) bool) {
		yield(row{}, fmt.Errorf("reading source: %w", driver.ErrBadConn))
	})
	_, err := stmt.ExecContext(t.Context(), []driver.NamedValue{{Value: stream}})
	if err == nil || errors.Is(err, driver.ErrBadConn) || !conn.IsValid() {
		t.Fatalf("source error returned %v, connection valid = %v", err, conn.IsValid())
	}
}

type bufferedTVPTestConnector struct {
	connections int
	writes      int
}

func (c *bufferedTVPTestConnector) Connect(context.Context) (driver.Conn, error) {
	c.connections++
	transport := &countingTransport{
		reader:  bytes.NewReader(makeDoneReplyPacket(0)),
		onWrite: func() { c.writes++ },
	}
	return &Conn{sess: &tdsSession{buf: newTdsBuffer(512, transport)}, connectionGood: true}, nil
}

func (*bufferedTVPTestConnector) Driver() driver.Driver { return &Driver{} }

type failingBufferedTVPCell struct{ calls *int }

func (v failingBufferedTVPCell) Value() (driver.Value, error) {
	if v.calls != nil {
		(*v.calls)++
		if *v.calls == 1 {
			return nil, driver.ErrBadConn
		}
	}
	return int64(1), nil
}

func TestBufferedTVPCellErrorDoesNotRetry(t *testing.T) {
	connector := &bufferedTVPTestConnector{}
	db := sql.OpenDB(connector)
	defer db.Close()
	var calls int
	rows := []struct{ Cell failingBufferedTVPCell }{{Cell: failingBufferedTVPCell{calls: &calls}}}
	_, err := db.ExecContext(t.Context(), "dbo.Consume", TVP{TypeName: "dbo.Sample", Value: rows})
	const want = "failed to make tvp parameter row col: driver: bad connection"
	if err == nil || err.Error() != want || errors.Is(err, driver.ErrBadConn) {
		t.Errorf("got %v, want %q without retry", err, want)
	}
	if calls != 1 || connector.connections != 1 || connector.writes != 0 {
		t.Errorf("got %d Valuer calls, %d connections and %d writes", calls, connector.connections, connector.writes)
	}
}

func BenchmarkSendTVP(b *testing.B) {
	type row struct {
		Number int32
		Active bool
		Text   string
		Data   []byte
	}
	item := row{42, true, "Saskatoon 𐐀", []byte("payload")}
	for _, count := range []int{100, 10_000} {
		b.Run(fmt.Sprintf("Stream/%d", count), func(b *testing.B) {
			stream := NewTVPStream("dbo.Sample", func(yield func(row, error) bool) {
				for range count {
					if !yield(item, nil) {
						return
					}
				}
			})
			benchmarkSendTVP(b, stream)
		})
		b.Run(fmt.Sprintf("Slice/%d", count), func(b *testing.B) {
			rows := make([]row, count)
			for i := range rows {
				rows[i] = item
			}
			benchmarkSendTVP(b, TVP{TypeName: "dbo.Sample", Value: rows})
		})
	}
}

func benchmarkSendTVP(b *testing.B, tvp TVP) {
	b.Helper()
	b.ReportAllocs()
	buf := newTdsBuffer(defaultPacketSize, discardRWC{})
	defer buf.bufClose()
	stmt := &Stmt{c: &Conn{sess: &tdsSession{buf: buf}, connectionGood: true}, query: "dbo.Consume"}
	args := []namedValue{{Name: "rows", Value: tvp}}
	for b.Loop() {
		if err := stmt.sendQuery(context.Background(), args); err != nil {
			b.Fatal(err)
		}
	}
}
