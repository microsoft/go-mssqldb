package mssql

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"testing"
)

func TestRowsCloseCancelConfirmation(t *testing.T) {
	for _, mode := range []string{"Rows", "Rowsq"} {
		for _, confirmed := range []bool{true, false} {
			name := "lost"
			if confirmed {
				name = "acknowledged"
			}
			t.Run(mode+"/"+name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ch := make(chan tokenStruct, 1)
				rows := testRows(ch, cancel)
				rows.reader.ctx = ctx
				conn := rows.stmt.c
				buf := newTdsBuffer(4096, RWCBuffer{})
				defer buf.bufClose()
				conn.sess.buf = buf
				// Deliver the response only after Close sends ATTENTION, so
				// nextToken has to follow the cancellation drain path.
				buf.afterFirst = func() {
					if confirmed {
						ch <- doneStruct{Status: doneAttn}
					} else {
						ch <- io.ErrUnexpectedEOF
					}
					close(ch)
				}

				closeRows := rows.Close
				if mode == "Rowsq" {
					closeRows = (&Rowsq{stmt: rows.stmt, reader: rows.reader, cancel: cancel}).Close
				}
				err := closeRows()
				if confirmed {
					if err != nil || !conn.IsValid() {
						t.Fatalf("confirmed cancellation: Close = %v, valid = %v", err, conn.IsValid())
					}
					return
				}
				var streamErr StreamError
				if !errors.As(err, &streamErr) || !errors.Is(streamErr.InnerError, io.ErrUnexpectedEOF) {
					t.Fatalf("Close = %v, want original cancellation drain error", err)
				}
				if conn.IsValid() {
					t.Fatal("connection still valid after losing cancellation confirmation")
				}
				if err := conn.ResetSession(context.Background()); err != driver.ErrBadConn {
					t.Fatalf("ResetSession = %v, want driver.ErrBadConn", err)
				}
			})
		}
	}
}
