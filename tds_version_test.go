package mssql

import (
	"context"
	"database/sql"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTDSVersionAtLeast(t *testing.T) {
	tests := []struct {
		version, min uint32
		want         bool
	}{
		{0, verTDS72, false},
		{0x04020000, verTDS72, false}, // TDS 4.2
		{0x6FFFFFFF, verTDS73, false}, // unknown below 7.0
		{verTDS71rev1, verTDS72, false},
		{verTDS72, verTDS72, true},
		{verTDS72, verTDS73, false},
		{verTDS73A, verTDS73B, false},
		{verTDS73B, verTDS73A, true},
		{verTDS74, verTDS73, true},
		{verTDS74, verTDS80, false},
		{verTDS80, verTDS72, true},
		{verTDS80, verTDS73, true},
		{verTDS80, verTDS74, true},
		{verTDS80, verTDS80, true},
	}
	for _, tc := range tests {
		require.Equal(t, tc.want, tdsVersionAtLeast(tc.version, tc.min),
			"tdsVersionAtLeast(%#08x, %#08x)", tc.version, tc.min)
	}
}

func TestMakeParam_TimeTDSVersion(t *testing.T) {
	// Non-UTC offset catches dropped/inverted offsets; .1204567 loses digits as legacy datetime.
	ist := time.FixedZone("+05:30", 5*3600+30*60)
	input := time.Date(2025, 1, 2, 12, 0, 0, 120456700, ist)
	_, wantOffset := input.Zone()

	assertDTO := func(t *testing.T, p param) {
		t.Helper()
		require.Equal(t, typeInfo{TypeId: typeDateTimeOffsetN, Scale: 7, Size: 10}, p.ti)
		require.Len(t, p.buffer, 10)
		got := decodeDateTimeOffset(p.ti.Scale, p.buffer)
		require.True(t, got.Equal(input), "got %s, want %s", got, input)
		_, gotOffset := got.Zone()
		require.Equal(t, wantOffset, gotOffset)
	}

	for _, tc := range []struct {
		name    string
		version uint32
		wantDTO bool
	}{
		{"zero", 0, false},
		{"TDS7.2", verTDS72, false},
		{"TDS7.3", verTDS73, true},
		{"TDS7.4", verTDS74, true},
		{"TDS8.0", verTDS80, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Stmt{c: &Conn{sess: &tdsSession{loginAck: loginAckStruct{TDSVersion: tc.version}}}}

			pTime, err := s.makeParam(input)
			require.NoError(t, err)
			pValid, err := s.makeParam(sql.NullTime{Time: input, Valid: true})
			require.NoError(t, err)
			pNull, err := s.makeParam(sql.NullTime{Valid: false})
			require.NoError(t, err)
			pExplicit, err := s.makeParam(DateTimeOffset(input))
			require.NoError(t, err)

			assertDTO(t, pExplicit)
			require.Empty(t, pNull.buffer)
			if tc.wantDTO {
				assertDTO(t, pTime)
				assertDTO(t, pValid)
				require.Equal(t, uint8(typeDateTimeOffsetN), pNull.ti.TypeId)
				require.Equal(t, uint8(7), pNull.ti.Scale)
			} else {
				for _, p := range []param{pTime, pValid} {
					require.Equal(t, uint8(typeDateTimeN), p.ti.TypeId)
					require.Equal(t, 8, p.ti.Size)
					require.Len(t, p.buffer, 8)
				}
				require.Equal(t, uint8(typeDateTimeN), pNull.ti.TypeId)
			}
		})
	}
}

func TestBulkCopy_TDSVersionFraming(t *testing.T) {
	for _, tc := range []struct {
		name         string
		version      uint32
		userType     []byte
		rowCountSize int
	}{
		{"TDS7.1r1", verTDS71rev1, []byte{0x02, 0x01}, 4},
		{"TDS7.2", verTDS72, []byte{0x02, 0x01, 0x00, 0x00}, 8},
		{"TDS7.4", verTDS74, []byte{0x02, 0x01, 0x00, 0x00}, 8},
		{"TDS8.0", verTDS80, []byte{0x02, 0x01, 0x00, 0x00}, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()

			b := &Bulk{
				ctx:         context.Background(),
				headerSent:  true,
				cn:          &Conn{sess: &tdsSession{loginAck: loginAckStruct{TDSVersion: tc.version}, buf: newTdsBuffer(4096, client)}},
				bulkColumns: []columnStruct{{UserType: 0x0102, Flags: 0x0304, ColName: "c", ti: typeInfo{TypeId: typeInt4, Size: 4}}},
			}

			wantMeta := append([]byte{byte(tokenColMetadata), 0x01, 0x00}, tc.userType...)
			wantMeta = append(wantMeta, 0x04, 0x03, typeInt4, 1, 'c', 0x00)
			require.Equal(t, wantMeta, b.createColMetadata())

			gotCh := make(chan []byte, 1)
			go func() {
				defer close(gotCh)
				buf := make([]byte, 64)
				if n, err := server.Read(buf); err == nil {
					gotCh <- buf[:n]
				}
				resp := make([]byte, 8+13)
				resp[0], resp[1] = byte(packReply), 1
				binary.BigEndian.PutUint16(resp[2:4], uint16(len(resp)))
				resp[8] = byte(tokenDone)
				binary.LittleEndian.PutUint16(resp[9:11], doneFinal)
				_, _ = server.Write(resp)
			}()

			b.cn.sess.buf.BeginPacket(packBulkLoadBCP, false)
			_, err := b.Done()
			require.NoError(t, err)

			wantDone := make([]byte, 8+5+tc.rowCountSize)
			wantDone[0], wantDone[1], wantDone[6] = byte(packBulkLoadBCP), 1, 1
			binary.BigEndian.PutUint16(wantDone[2:4], uint16(len(wantDone)))
			wantDone[8] = byte(tokenDone)
			binary.LittleEndian.PutUint16(wantDone[9:11], doneFinal)
			require.Equal(t, wantDone, <-gotCh)
		})
	}
}
