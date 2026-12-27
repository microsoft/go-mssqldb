package mssql

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// silentServer accepts one connection, reads whatever the client sends and
// never answers, like a server that does not respond to pre-login (#254).
// It returns the address to dial and a channel that is closed once the
// client has closed its end of the connection.
func silentServer(t *testing.T) (*net.TCPAddr, <-chan struct{}) {
	t.Helper()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IP{127, 0, 0, 1}})
	if err != nil {
		t.Fatal("Cannot start listener:", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	clientClosed := make(chan struct{})
	go func() {
		defer close(clientClosed)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		buf := make([]byte, 1024)
		for {
			if _, err := conn.Read(buf); err != nil {
				return
			}
		}
	}()
	return listener.Addr().(*net.TCPAddr), clientClosed
}

func connectToSilentServer(t *testing.T, ctx context.Context, query string) error {
	t.Helper()
	addr, clientClosed := silentServer(t)
	c, err := NewConnector(fmt.Sprintf("sqlserver://sa:unused@%s:%d?protocol=tcp%s", addr.IP, addr.Port, query))
	if err != nil {
		t.Fatal("NewConnector failed:", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := connect(ctx, c, driverInstanceNoProcess.logger, c.params)
		done <- err
	}()

	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("connect did not return after the context was done")
	}

	select {
	case <-clientClosed:
	case <-time.After(10 * time.Second):
		t.Error("connect returned but left the connection open")
	}
	return err
}

func TestConnectContextDeadlineDuringPrelogin(t *testing.T) {
	for _, encrypt := range []string{"disable", "strict"} {
		t.Run("encrypt="+encrypt, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			err := connectToSilentServer(t, ctx, "&encrypt="+encrypt)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected context.DeadlineExceeded, got %v", err)
			}
		})
	}
}

func TestConnectContextCanceledDuringPrelogin(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)
	err := connectToSilentServer(t, ctx, "&encrypt=disable")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

// A connection timeout shorter than the context deadline still wins and
// keeps its own error.
func TestConnectConnTimeoutBeforeContextDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := connectToSilentServer(t, ctx, "&encrypt=disable&connection+timeout=1")
	if err == nil {
		t.Fatal("expected connect to fail")
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("expected the connection timeout error, got %v", err)
	}
}

type closeRecordingConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *closeRecordingConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

type closeRecordingDialer struct {
	inner *MockTransportDialer
	conn  *closeRecordingConn
}

func (d *closeRecordingDialer) DialContext(ctx context.Context, network string, addr string) (net.Conn, error) {
	conn, err := d.inner.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	d.conn = &closeRecordingConn{Conn: conn}
	return d.conn, nil
}

// Once connect has returned, ending its context must not touch the
// connection: it now belongs to the pool.
func TestConnectContextDoneAfterLoginKeepsConnection(t *testing.T) {
	c, err := NewConnector("sqlserver://test:secret@localhost:1433?Workstation ID=localhost&log=128&protocol=tcp&notraceid=true")
	if err != nil {
		t.Fatal("Unable to parse dummy DSN:", err)
	}
	v := versionToHexString(getDriverVersion(driverVersion))
	pid := versionToHexString(uint32(os.Getpid()))
	mock := NewMockTransportDialer(
		[]string{
			fmt.Sprintf("12 01 00 2f 00 00 01 00  00 00 1a 00 06 01 00 20\n"+
				"00 01 02 00 21 00 01 03  00 22 00 04 04 00 26 00\n"+
				"01 ff %s             00 00  00 00 00 00 00 00 00\n", v),
			fmt.Sprintf("10 01 00 c6 00 00 01 00  be 00 00 00 04 00 00 74\n"+
				"00 10 00 00 %s           %s 00 00 00 00\n"+
				"A0 02 00 00 00 00 00 00  00 00 00 00 5e 00 09 00\n"+
				"70 00 04 00 78 00 06 00  84 00 0a 00 98 00 09 00\n"+
				"00 00 00 00 aa 00 0a 00  be 00 00 00 be 00 00 00\n"+
				"%s be 00  00 00 be 00 00 00 be 00\n"+
				"00 00 00 00 00 00 6c 00  6f 00 63 00 61 00 6c 00\n"+
				"68 00 6f 00 73 00 74 00  74 00 65 00 73 00 74 00\n"+
				"92 a5 f3 a5 93 a5 82 a5  f3 a5 e2 a5 67 00 6f 00\n"+
				"2d 00 6d 00 73 00 73 00  71 00 6c 00 64 00 62 00\n"+
				"6c 00 6f 00 63 00 61 00  6c 00 68 00 6f 00 73 00\n"+
				"74 00 67 00 6f 00 2d 00  6d 00 73 00 73 00 71 00\n"+
				"6c 00 64 00 62 00\n", v, pid, clientIdToHexString()),
		},
		[]string{
			"  04 01 00 20  00 00 01 00   00 00 10 00  06 01 00 16\n" +
				"00 01 06 00  17 00 01 FF   0C 00 07 D0  00 00 02 01\n",
			"  04 01 00 4A  00 00 01 00   AD 32 00 01 74  00 00 04\n" +
				"14 4d 00 69  00 63 00 72   00 6f 00 73  00 6f 00 66\n" +
				"00 74 00 20  00 53 00 51   00 4c 00 20  00 53 00 65\n" +
				"00 72 00 76  00 65 00 72   00 0c 00 07  d0 fd 00 00\n" +
				"00 00 00 00  00 00 00 00   00 00\n",
		},
	)
	dialer := &closeRecordingDialer{inner: mock}
	c.Dialer = dialer

	ctx, cancel := context.WithCancel(context.Background())
	sess, err := connect(ctx, c, driverInstanceNoProcess.logger, c.params)
	if err != nil {
		t.Fatal("connect failed:", err)
	}
	if sess == nil {
		t.Fatal("connect returned a nil session")
	}
	if err := <-mock.result; err != nil {
		t.Fatal(err)
	}

	cancel()
	time.Sleep(100 * time.Millisecond)
	if dialer.conn.closed.Load() {
		t.Fatal("cancelling the context after connect returned closed the connection")
	}
	_ = dialer.conn.Close()
}
