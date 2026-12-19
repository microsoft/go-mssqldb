package mssql

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// A cancelled transaction context used to make Rollback return before its
// response reader finished, and database/sql then reused the connection.
func TestRollbackCanceledContextDrainsResponseBeforeReturning(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRead := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseRead)

	transport := &gatedTransport{
		packet:  rollbackTranReplyPacket(),
		release: release,
	}
	sess := &tdsSession{
		buf:    newTdsBuffer(defaultPacketSize, transport),
		tranid: 7,
	}
	conn := &Conn{
		sess:           sess,
		connectionGood: true,
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan error, 1)
	go func() {
		done <- conn.simpleProcessResp(ctx, true)
	}()

	select {
	case err := <-done:
		t.Fatalf("rollback returned while its response was still held: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	releaseRead()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("rollback error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("rollback did not return after its response was released")
	}
	if sess.tranid != 0 {
		t.Fatalf("tranid = %d after rollback response, want 0", sess.tranid)
	}
	if !conn.IsValid() {
		t.Fatal("completed rollback left the connection unusable")
	}
}

func TestRollbackCanceledContextChecksDoneAndTransaction(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		status     uint16
		endsTran   bool
		wantSQLErr bool
		wantReuse  bool
	}{
		{name: "error leaves transaction open", status: doneError, wantSQLErr: true},
		{name: "error after transaction ends", status: doneError, endsTran: true, wantSQLErr: true, wantReuse: true},
		{name: "success without transaction end"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			release := make(chan struct{})
			close(release)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			conn := &Conn{
				sess: &tdsSession{
					buf: newTdsBuffer(defaultPacketSize, &gatedTransport{
						packet:  rollbackReplyPacket(tt.endsTran, tt.status),
						release: release,
					}),
					tranid: 7,
				},
				transactionCtx: ctx,
				connectionGood: true,
				inTransaction:  true,
			}
			defer func() {
				<-conn.sess.readDone
				_ = conn.Close()
			}()

			err := conn.Rollback()
			var sqlErr Error
			if err == nil || errors.As(err, &sqlErr) != tt.wantSQLErr {
				t.Fatalf("Rollback() = %v, want SQL error: %v", err, tt.wantSQLErr)
			}
			if conn.IsValid() != tt.wantReuse {
				t.Fatalf("IsValid() = %v, want %v", conn.IsValid(), tt.wantReuse)
			}
		})
	}
}

func TestRollbackCanceledContextInterruptsSilentPeer(t *testing.T) {
	t.Parallel()

	client, peer := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	t.Cleanup(func() { _ = peer.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	conn := &Conn{
		sess: &tdsSession{
			buf:    newTdsBuffer(defaultPacketSize, client),
			tranid: 7,
		},
		transactionCtx: ctx,
		connectionGood: true,
		inTransaction:  true,
	}

	done := make(chan error, 1)
	go func() { done <- conn.Rollback() }()

	if err := peer.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var header [8]byte
	if _, err := io.ReadFull(peer, header[:]); err != nil {
		t.Fatal(err)
	}
	if header[0] != byte(packTransMgrReq) {
		t.Fatalf("packet type = %d, want transaction manager request", header[0])
	}
	if _, err := io.CopyN(io.Discard, peer, int64(binary.BigEndian.Uint16(header[2:4]))-8); err != nil {
		t.Fatal(err)
	}
	if err := peer.SetWriteDeadline(time.Now().Add(cancelDrainTimeout + 2*time.Second)); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Rollback() = %v, want cleanup timeout", err)
		}
	case <-time.After(cancelDrainTimeout + 2*time.Second):
		t.Fatal("rollback stayed blocked on a silent peer")
	}
	if conn.IsValid() {
		t.Fatal("timed-out rollback left the connection usable")
	}
	select {
	case <-conn.sess.readDone:
	default:
		t.Fatal("rollback returned before its reader exited")
	}
	if _, err := peer.Write([]byte{0}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("peer write = %v, want closed transport", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
}

// A deadline is not the same as cancellation: the connection is discarded, and
// rollback must not wait on a response that the deadline already gave up on.
func TestRollbackDeadlineReturnsWithoutTheResponse(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	conn := &Conn{
		sess: &tdsSession{
			buf: newTdsBuffer(defaultPacketSize, &gatedTransport{
				packet:  rollbackTranReplyPacket(),
				release: release,
			}),
			tranid: 7,
		},
		connectionGood: true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)

	done := make(chan error, 1)
	go func() {
		done <- conn.simpleProcessResp(ctx, true)
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("rollback error = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(time.Second):
		t.Fatal("deadline rollback waited for the response")
	}
	if conn.connectionGood {
		t.Fatal("deadline rollback left the connection usable")
	}
}

// A cancelled rollback whose response read fails must return that error.
// Keeping context.Canceled would leave the broken connection in the pool.
func TestRollbackCanceledContextReadErrorDiscardsConnection(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRead := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseRead)

	conn := &Conn{
		sess: &tdsSession{
			buf: newTdsBuffer(defaultPacketSize, &gatedTransport{
				release: release,
				readErr: io.EOF,
			}),
			tranid: 7,
		},
		connectionGood: true,
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan error, 1)
	go func() {
		done <- conn.simpleProcessResp(ctx, true)
	}()

	select {
	case err := <-done:
		t.Fatalf("rollback returned while its response was still held: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	releaseRead()

	select {
	case err := <-done:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("rollback error = %v, want the read error", err)
		}
		if errors.Is(err, context.Canceled) {
			t.Fatal("rollback kept context.Canceled after the response read failed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("rollback did not return after its response read failed")
	}
	if conn.connectionGood {
		t.Fatal("a failed rollback read left the connection usable")
	}
}

func TestCancelledTxRollbackDoesNotRaceWithReuse(t *testing.T) {
	db := requireTestDB(t)
	if err := db.PingContext(context.Background()); err != nil {
		t.Fatal(err)
	}

	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(2)

	var wg sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				ctx, cancel := context.WithCancel(context.Background())
				if tx, err := db.BeginTx(ctx, nil); err == nil {
					_, _ = tx.ExecContext(ctx, "SELECT 1")
				}
				cancel()
				_ = db.QueryRowContext(context.Background(), "SELECT 1").Scan(new(int))
			}
		}()
	}
	wg.Wait()
}

// gatedTransport serves one TDS packet after release is closed.
// A non-nil readErr is returned instead of the packet.
type gatedTransport struct {
	packet  []byte
	off     int
	release <-chan struct{}
	readErr error

	once sync.Once
}

func (g *gatedTransport) Read(p []byte) (int, error) {
	g.once.Do(func() { <-g.release })
	if g.readErr != nil {
		return 0, g.readErr
	}
	if g.off >= len(g.packet) {
		return 0, io.EOF
	}
	n := copy(p, g.packet[g.off:])
	g.off += n
	return n, nil
}

func (g *gatedTransport) Write(p []byte) (int, error) {
	return len(p), nil
}

func (g *gatedTransport) Close() error {
	return nil
}

func rollbackTranReplyPacket() []byte {
	return rollbackReplyPacket(true, 0)
}

func rollbackReplyPacket(endsTran bool, status uint16) []byte {
	var payload []byte
	if endsTran {
		// ENVCHANGE rollback with empty new and old transaction descriptors.
		payload = []byte{byte(tokenEnvChange), 3, 0, byte(envTypRollbackTran), 0, 0}
	}
	done := make([]byte, 13)
	done[0] = byte(tokenDone)
	binary.LittleEndian.PutUint16(done[1:3], status)
	payload = append(payload, done...)

	total := 8 + len(payload)
	packet := make([]byte, total)
	packet[0] = byte(packReply)
	packet[1] = 0x01
	binary.BigEndian.PutUint16(packet[2:4], uint16(total))
	packet[6] = 1
	copy(packet[8:], payload)
	return packet
}
