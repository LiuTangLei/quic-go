package quic

import (
	"net"
	"testing"

	"github.com/quic-go/quic-go/internal/udp"
)

type legacyBatchPacketConn struct{ net.PacketConn }

func (*legacyBatchPacketConn) WritePacketBatch([][]byte, net.Addr) error { return nil }

type sizedBatchPacketConn struct{ legacyBatchPacketConn }

func (*sizedBatchPacketConn) MaxPacketBatchSize() int { return 32 }

func TestPacketConnBatchCapacity(t *testing.T) {
	for _, tc := range []struct {
		name string
		pc   net.PacketConn
		want int
	}{
		{"no batch writer", nil, 8},
		{"legacy writer", &legacyBatchPacketConn{}, 8},
		{"sized writer", &sizedBatchPacketConn{}, 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer socket.Close()
			switch pc := tc.pc.(type) {
			case *sizedBatchPacketConn:
				pc.PacketConn = socket
			case *legacyBatchPacketConn:
				pc.PacketConn = socket
			default:
				tc.pc = struct{ net.PacketConn }{socket}
			}
			raw, err := udp.Wrap(tc.pc)
			if err != nil {
				t.Fatal(err)
			}
			q := newSendQueue(&sconn{Conn: raw})
			if cap(q.queue) != tc.want {
				t.Fatalf("capacity=%d want=%d", cap(q.queue), tc.want)
			}
		})
	}
}
