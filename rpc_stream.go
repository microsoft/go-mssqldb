package mssql

import (
	"context"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"io"
	"sync/atomic"

	"github.com/microsoft/go-mssqldb/msdsn"
)

type streamingRPCError struct{ cause error }

func (e streamingRPCError) Error() string {
	return "mssql: failed to send streaming RPC: " + e.cause.Error()
}
func (e streamingRPCError) Unwrap() error { return e.cause }

func newStreamingRPCError(err error) error {
	if errors.Is(err, driver.ErrBadConn) {
		// A source may itself read from database/sql. Its connection error
		// must not trigger a replay of the outer RPC.
		err = errors.New(err.Error())
	}
	return streamingRPCError{cause: err}
}

func (c *Conn) sendStreamingRPC(ctx context.Context, headers []headerStruct, proc procId, params []param) error {
	written, transportFailed, err := c.writeStreamingRPC(ctx, headers, proc, params)
	if written {
		c.resetSession = false
	}
	if err == nil {
		return nil
	}
	switch {
	case transportFailed:
		c.discardStreamingConn()
	case written:
		if abortErr := c.abortStreamingRPC(ctx); abortErr != nil {
			c.sess.LogF(ctx, msdsn.LogErrors, "Failed to cancel streaming RPC: %v", abortErr)
		}
	}
	return newStreamingRPCError(err)
}

func (c *Conn) discardStreamingConn() {
	c.connectionGood = false
	// database/sql will release the pooled buffer through Conn.Close.
	_ = c.sess.buf.transport.Close()
}

func (c *Conn) writeStreamingRPC(ctx context.Context, headers []headerStruct, proc procId, params []param) (written, transportFailed bool, err error) {
	buf := c.sess.buf
	transport := buf.transport
	// Cancellation between writes leaves the wire at a packet boundary. Close
	// the transport only if cancellation wins ownership of an in-flight write.
	var writing atomic.Bool
	var attempted bool
	cancellable := ctx.Done() != nil
	if cancellable {
		defer waitForContextAction(ctx, func() {
			if writing.CompareAndSwap(true, false) {
				_ = transport.Close()
			}
		})()
	}
	buf.packetWriter = func(packet []byte) (n int, writeErr error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if cancellable {
			writing.Store(true)
		}
		// Check again after publishing the in-flight state, in case the
		// cancellation callback already ran while the writer was idle.
		if writeErr = ctx.Err(); writeErr == nil {
			attempted = true
			n, writeErr = transport.Write(packet)
			if writeErr == nil && n != len(packet) {
				writeErr = io.ErrShortWrite
			}
			transportFailed = writeErr != nil
			written = written || writeErr == nil
		}
		if cancellable && !writing.Swap(false) {
			transportFailed = true
			return n, ctx.Err()
		}
		return n, writeErr
	}
	returned := false
	defer func() {
		buf.packetWriter = nil
		if !returned && (attempted || writing.Load()) {
			c.discardStreamingConn()
		}
	}()
	err = sendRPCContext(ctx, buf, headers, proc, 0, params, c.resetSession, c.sess.encoding)
	returned = true
	return written, transportFailed, err
}

// waitForContextAction registers an action and returns a function that stops
// it or waits for it to finish, so it cannot outlive the operation.
func waitForContextAction(ctx context.Context, action func()) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		action()
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

func (c *Conn) abortStreamingRPC(ctx context.Context) error {
	buf := c.sess.buf
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cancelDrainTimeout)
	defer cancel()
	expired := false
	stop := waitForContextAction(drainCtx, func() {
		expired = true
		_ = buf.transport.Close()
	})
	confirmed := false
	defer func() {
		stop()
		buf.packetWriter = nil
		if expired || !confirmed {
			c.discardStreamingConn()
		}
	}()

	// MS-TDS 2.2.1.7 cancels an incomplete request with an empty continuation
	// carrying IGNORE and EOM. The packet type and sequence remain in place.
	buf.wpos = headerSize
	buf.wbuf[1] = 0x03
	buf.packetWriter = func(packet []byte) (int, error) {
		n, err := buf.transport.Write(packet)
		if err == nil && n != len(packet) {
			err = io.ErrShortWrite
		}
		return n, err
	}
	err := buf.flush()
	buf.packetWriter = nil
	if err != nil {
		return err
	}

	if c.sess.readDone != nil {
		select {
		case <-c.sess.readDone:
		case <-drainCtx.Done():
			return drainCtx.Err()
		}
	}
	if err := readStreamingAbortReply(buf); err != nil {
		return err
	}
	if err := drainCtx.Err(); err != nil {
		return err
	}
	confirmed = true
	return nil
}

// readStreamingAbortReply accepts only a single final DONE_ERROR token and
// leaves session state untouched, even when the reply contains other tokens.
func readStreamingAbortReply(buf *tdsBuffer) error {
	unexpectedReply := errors.New("expected a final DONE_ERROR response after IGNORE|EOM")
	var done [1 + 2 + 2 + 8]byte // token, status, command, row count
	remaining := done[:]
	for {
		packet, err := buf.BeginRead()
		if err != nil {
			return err
		}
		chunk := buf.rbuf[buf.rpos:buf.rsize]
		if packet != packReply || len(chunk) == 0 || len(chunk) > len(remaining) {
			return unexpectedReply
		}
		remaining = remaining[copy(remaining, chunk):]
		buf.rpos = buf.rsize
		if buf.rbuf[1]&0x01 != 0 { // EOM
			break
		}
		if len(remaining) == 0 {
			return unexpectedReply
		}
	}
	status := binary.LittleEndian.Uint16(done[1:])
	if len(remaining) != 0 || token(done[0]) != tokenDone ||
		status&doneError == 0 || status&(doneMore|doneAttn|doneSrvError) != 0 {
		return unexpectedReply
	}
	return nil
}
