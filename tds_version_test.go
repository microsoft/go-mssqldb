package mssql

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

func TestTDSVersionAtLeast(t *testing.T) {
	tests := []struct {
		name    string
		version uint32
		min     uint32
		want    bool
	}{
		// Pre-7.2 versions, zero value, and garbage below 7.0
		{"zero vs 7.2", 0, verTDS72, false},
		{"zero vs 7.3", 0, verTDS73, false},
		{"TDS 4.2 vs 7.2", 0x04020000, verTDS72, false},
		{"unknown below 7.0 vs 7.3", 0x6FFFFFFF, verTDS73, false},
		{"TDS 7.0 vs 7.2", verTDS70, verTDS72, false},
		{"TDS 7.1 vs 7.2", verTDS71, verTDS72, false},
		{"TDS 7.1r1 vs 7.2", verTDS71rev1, verTDS72, false},
		// TDS 7.2 - 7.4 ordering preserved
		{"TDS 7.2 vs 7.2", verTDS72, verTDS72, true},
		{"TDS 7.2 vs 7.3", verTDS72, verTDS73, false},
		{"TDS 7.3A vs 7.3A", verTDS73A, verTDS73A, true},
		{"TDS 7.3B vs 7.3A", verTDS73B, verTDS73A, true},
		{"TDS 7.3A vs 7.3B", verTDS73A, verTDS73B, false},
		{"TDS 7.4 vs 7.3", verTDS74, verTDS73, true},
		{"TDS 7.4 vs 7.4", verTDS74, verTDS74, true},
		{"TDS 7.4 vs 8.0", verTDS74, verTDS80, false},
		// TDS 8.0
		{"TDS 8.0 vs 7.2", verTDS80, verTDS72, true},
		{"TDS 8.0 vs 7.3", verTDS80, verTDS73, true},
		{"TDS 8.0 vs 7.3B", verTDS80, verTDS73B, true},
		{"TDS 8.0 vs 7.4", verTDS80, verTDS74, true},
		{"TDS 8.0 vs 8.0", verTDS80, verTDS80, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tdsVersionAtLeast(tc.version, tc.min); got != tc.want {
				t.Errorf("tdsVersionAtLeast(%#08x, %#08x) = %t, want %t", tc.version, tc.min, got, tc.want)
			}
		})
	}
}

func TestMakeParam_TimeTDSVersion(t *testing.T) {
	// Non-UTC offset ensures dropped or inverted timezone offsets cannot pass.
	// Sub-millisecond fraction (.1204567) is lost if encoded as legacy datetime.
	ist := time.FixedZone("+05:30", 5*3600+30*60)
	input := time.Date(2025, 1, 2, 12, 0, 0, 120456700, ist)
	_, wantOffset := input.Zone()

	assertDateTimeOffset := func(t *testing.T, label string, p param) {
		t.Helper()
		if p.ti.TypeId != typeDateTimeOffsetN || p.ti.Scale != 7 {
			t.Fatalf("%s: got type=%#x scale=%d, want %#x scale=7", label, p.ti.TypeId, p.ti.Scale, typeDateTimeOffsetN)
		}
		if p.ti.Size != 10 || len(p.buffer) != 10 {
			t.Fatalf("%s: got size=%d len=%d, want 10", label, p.ti.Size, len(p.buffer))
		}
		got := decodeDateTimeOffset(p.ti.Scale, p.buffer)
		if !got.Equal(input) {
			t.Fatalf("%s: round-trip mismatch: got %s, want %s", label, got.Format(time.RFC3339Nano), input.Format(time.RFC3339Nano))
		}
		if _, gotOffset := got.Zone(); gotOffset != wantOffset {
			t.Fatalf("%s: offset mismatch: got %d, want %d", label, gotOffset, wantOffset)
		}
	}

	assertLegacyDateTime := func(t *testing.T, label string, p param) {
		t.Helper()
		if p.ti.TypeId != typeDateTimeN {
			t.Fatalf("%s: got type=%#x, want %#x", label, p.ti.TypeId, typeDateTimeN)
		}
		if p.ti.Size != 8 || len(p.buffer) != 8 {
			t.Fatalf("%s: got size=%d len=%d, want 8", label, p.ti.Size, len(p.buffer))
		}
	}

	tests := []struct {
		name       string
		tdsVersion uint32
		wantOffset bool
	}{
		{"zero", 0, false},
		{"TDS 7.2", verTDS72, false},
		{"TDS 7.3", verTDS73, true},
		{"TDS 7.4", verTDS74, true},
		{"TDS 8.0", verTDS80, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &Stmt{
				c: &Conn{
					sess: &tdsSession{
						loginAck: loginAckStruct{TDSVersion: tc.tdsVersion},
					},
				},
			}

			p, err := s.makeParam(input)
			if err != nil {
				t.Fatalf("makeParam(time.Time) failed: %v", err)
			}
			pValid, err := s.makeParam(sql.NullTime{Time: input, Valid: true})
			if err != nil {
				t.Fatalf("makeParam(valid sql.NullTime) failed: %v", err)
			}
			pNull, err := s.makeParam(sql.NullTime{Valid: false})
			if err != nil {
				t.Fatalf("makeParam(null sql.NullTime) failed: %v", err)
			}

			if tc.wantOffset {
				assertDateTimeOffset(t, "time.Time", p)
				assertDateTimeOffset(t, "valid sql.NullTime", pValid)
				if pNull.ti.TypeId != typeDateTimeOffsetN || pNull.ti.Scale != 7 || len(pNull.buffer) != 0 {
					t.Fatalf("null sql.NullTime: got type=%#x scale=%d len=%d, want %#x scale=7 len=0", pNull.ti.TypeId, pNull.ti.Scale, len(pNull.buffer), typeDateTimeOffsetN)
				}
			} else {
				assertLegacyDateTime(t, "time.Time", p)
				assertLegacyDateTime(t, "valid sql.NullTime", pValid)
				if pNull.ti.TypeId != typeDateTimeN || len(pNull.buffer) != 0 {
					t.Fatalf("null sql.NullTime: got type=%#x len=%d, want %#x len=0", pNull.ti.TypeId, len(pNull.buffer), typeDateTimeN)
				}
			}

			// Explicit DateTimeOffset always uses datetimeoffset(7) regardless of TDS version.
			pExplicit, err := s.makeParam(DateTimeOffset(input))
			if err != nil {
				t.Fatalf("makeParam(DateTimeOffset) failed: %v", err)
			}
			assertDateTimeOffset(t, "DateTimeOffset", pExplicit)
		})
	}
}

func TestBulkCopy_TDSVersionFraming(t *testing.T) {
	tests := []struct {
		name             string
		tdsVersion       uint32
		wantUserType     []byte
		wantRowCountSize int
	}{
		{"TDS 7.1r1", verTDS71rev1, []byte{0x02, 0x01}, 4},
		{"TDS 7.2", verTDS72, []byte{0x02, 0x01, 0x00, 0x00}, 8},
		{"TDS 7.4", verTDS74, []byte{0x02, 0x01, 0x00, 0x00}, 8},
		{"TDS 8.0", verTDS80, []byte{0x02, 0x01, 0x00, 0x00}, 8},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()

			b := &Bulk{
				ctx: context.Background(),
				cn: &Conn{
					sess: &tdsSession{
						loginAck: loginAckStruct{TDSVersion: tc.tdsVersion},
						buf:      newTdsBuffer(4096, client),
					},
				},
				headerSent: true,
				bulkColumns: []columnStruct{
					{
						UserType: 0x0102,
						Flags:    0x0304,
						ColName:  "c",
						ti: typeInfo{
							TypeId: typeInt4,
							Size:   4,
						},
					},
				},
			}

			// COLMETADATA: token(1) + colCount(2) + userType(2 or 4) + flags(2) + typeId(1) + nameLen(1) + nameUCS2(2)
			var wantMeta bytes.Buffer
			wantMeta.WriteByte(byte(tokenColMetadata))
			wantMeta.Write([]byte{0x01, 0x00}) // colCount = 1
			wantMeta.Write(tc.wantUserType)    // userType = 0x0102 (2 or 4 bytes LE)
			wantMeta.Write([]byte{0x04, 0x03}) // flags = 0x0304 LE
			wantMeta.WriteByte(typeInt4)       // typeId
			wantMeta.WriteByte(1)              // nameLen = 1 UTF-16 char
			wantMeta.Write([]byte{'c', 0x00})  // "c" in UTF-16LE

			meta := b.createColMetadata()
			if !bytes.Equal(meta, wantMeta.Bytes()) {
				t.Fatalf("createColMetadata mismatch:\n got: %x\nwant: %x", meta, wantMeta.Bytes())
			}

			// Capture the DONE packet sent by Done().
			donePacketCh := make(chan []byte, 1)
			go func() {
				defer close(donePacketCh)
				buf := make([]byte, 64)
				n, err := server.Read(buf)
				if err != nil {
					return
				}
				donePacketCh <- buf[:n]
				// Reply with a final DONE token so Done() returns cleanly.
				resp := make([]byte, 8+13)
				resp[0] = byte(packReply)
				resp[1] = 1 // EOM
				binary.BigEndian.PutUint16(resp[2:4], uint16(len(resp)))
				resp[8] = byte(tokenDone)
				binary.LittleEndian.PutUint16(resp[9:11], doneFinal)
				_, _ = server.Write(resp)
			}()

			b.cn.sess.buf.BeginPacket(packBulkLoadBCP, false)
			if _, err := b.Done(); err != nil {
				t.Fatalf("Done() failed: %v", err)
			}
			got := <-donePacketCh
			wantPayloadLen := 1 + 2 + 2 + tc.wantRowCountSize
			wantTotalLen := 8 + wantPayloadLen
			if len(got) != wantTotalLen {
				t.Fatalf("DONE packet length = %d, want %d (bytes: %x)", len(got), wantTotalLen, got)
			}
			if got[0] != byte(packBulkLoadBCP) || got[1] != 1 || binary.BigEndian.Uint16(got[2:4]) != uint16(wantTotalLen) {
				t.Fatalf("unexpected TDS packet header: %x", got[:8])
			}
			payload := got[8:]
			if payload[0] != byte(tokenDone) ||
				binary.LittleEndian.Uint16(payload[1:3]) != doneFinal ||
				binary.LittleEndian.Uint16(payload[3:5]) != 0 {
				t.Fatalf("unexpected DONE fields: %x", payload)
			}
			wantRowCount := make([]byte, tc.wantRowCountSize)
			if !bytes.Equal(payload[5:], wantRowCount) {
				t.Fatalf("unexpected DONE rowcount bytes: %x, want %x", payload[5:], wantRowCount)
			}
		})
	}
}
