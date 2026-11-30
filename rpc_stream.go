package mssql

import (
	"context"
	"database/sql/driver"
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
	_ = c.sess.buf.closeTransport()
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
				_ = buf.closeTransport()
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
		_ = buf.closeTransport()
	})
	confirmed := false
	defer func() {
		stop()
		buf.packetWriter = nil
		if expired || !confirmed {
			c.discardStreamingConn()
		}
	}()

	if c.sess.readDone != nil {
		select {
		case <-c.sess.readDone:
		case <-drainCtx.Done():
			return drainCtx.Err()
		}
	}

	// MS-TDS 2.2.1.7 specifies IGNORE|EOM for an incomplete request, but
	// SQL Server can return error 4002 for that packet with an unfinished TVP.
	// Follow SqlClient's FailureCleanup: drop the unsent RPC bytes, send a
	// standalone ATTENTION, and drain through DONE_ATTN before reuse.
	buf.packetWriter = func(packet []byte) (int, error) {
		n, err := buf.transport.Write(packet)
		if err == nil && n != len(packet) {
			err = io.ErrShortWrite
		}
		return n, err
	}
	err := sendAttention(buf)
	buf.packetWriter = nil
	if err != nil {
		return err
	}

	transaction := c.sess.tranid
	if err := c.sess.drainStreamingAttention(drainCtx); err != nil {
		return err
	}
	if c.inTransaction && c.sess.tranid != transaction {
		return errors.New("transaction changed during streaming RPC cancellation")
	}
	confirmed = true
	return nil
}

// SQL Server can finish the interrupted RPC with DONE_ERROR and send its
// attention acknowledgement in a separate response.
func (sess *tdsSession) drainStreamingAttention(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		reader := startReading(sess, ctx, outputs{})
		var acknowledged bool
		var responseErr error
		for tok := range reader.tokChan {
			switch tok := tok.(type) {
			case doneStruct:
				if tok.Status&doneAttn != 0 {
					if tok.tokenType != tokenDone || tok.Status&doneMore != 0 {
						responseErr = errors.New("invalid DONE_ATTN after streaming RPC cancellation")
					}
					acknowledged = true
				}
			case error:
				responseErr = tok
			}
		}
		<-sess.readDone
		if responseErr != nil {
			return responseErr
		}
		buf := sess.buf
		if buf.rPacketType != packReply || buf.rbuf[1]&packetStatusEOM == 0 || buf.rpos != buf.rsize {
			return errors.New("incomplete TDS response after streaming RPC cancellation")
		}
		if acknowledged {
			return ctx.Err()
		}
	}
}
