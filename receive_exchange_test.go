package quic

import (
	"net"
	"testing"
)

type swappingConn struct {
	net.PacketConn
	input, spare []byte
}

func (s *swappingConn) ReadQUICPacket(spare []byte) ([]byte, net.Addr, error) {
	s.spare = spare
	s.input = make([]byte, 3, cap(spare))
	copy(s.input, "abc")
	return s.input, &net.UDPAddr{}, nil
}
func TestBasicConnReceiveExchange(t *testing.T) {
	pc := new(swappingConn)
	c := basicConn{PacketConn: pc}
	p, err := c.ReadPacket()
	if err != nil {
		t.Fatal(err)
	}
	defer p.buffer.Release()
	if &p.data[0] != &pc.input[0] || &p.buffer.Data[0] != &p.data[0] || &p.data[0] == &pc.spare[0] || string(p.data) != "abc" {
		t.Fatal("wrong ownership")
	}
}
