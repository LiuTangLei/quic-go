package wire

import (
	"bytes"
	"testing"

	"github.com/quic-go/quic-go/internal/protocol"

	"github.com/stretchr/testify/require"
)

func TestGetAndPutStreamFrames(t *testing.T) {
	f := GetStreamFrame()
	putStreamFrame(f)
}

func TestPanicOnPuttingStreamFrameWithWrongCapacity(t *testing.T) {
	f := GetStreamFrame()
	f.Data = []byte("foobar")
	require.PanicsWithValue(t, "wire.PutStreamFrame called with packet of wrong size!", func() { putStreamFrame(f) })
}

func TestAcceptStreamFramesNotFromBuffer(t *testing.T) {
	f := &StreamFrame{Data: []byte("foobar")}
	putStreamFrame(f)
	// No assertion needed as we're just checking it doesn't panic
}

func TestSendDatagramPoolOwnership(t *testing.T) {
	for _, size := range []int{0, 64, 1200, protocol.MaxPacketBufferSize, protocol.MaxPacketBufferSize + 1} {
		raw := bytes.Repeat([]byte{42}, size)
		first := min(2, len(raw))
		f := NewSendDatagram(raw[:first], raw[first:])
		clear(raw)
		require.Equal(t, size, cap(f.Data))
		require.Equal(t, bytes.Repeat([]byte{42}, size), f.Data)
		require.True(t, f.DataLenPresent)
		// A copied descriptor doesn't own the buffer.
		other := *f
		require.False(t, other.PutBack())
		require.Equal(t, size <= protocol.MaxPacketBufferSize, f.PutBack())
	}
	frame := &DatagramFrame{Data: []byte("caller owned")}
	require.False(t, frame.PutBack())
	require.Equal(t, []byte("caller owned"), frame.Data)
}
