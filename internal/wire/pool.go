package wire

import (
	"sync"

	"github.com/quic-go/quic-go/internal/protocol"
)

var pool sync.Pool

func init() {
	pool.New = func() any {
		return &StreamFrame{
			Data:     make([]byte, 0, protocol.MaxPacketBufferSize),
			fromPool: true,
		}
	}
}

func GetStreamFrame() *StreamFrame {
	f := pool.Get().(*StreamFrame)
	return f
}

func putStreamFrame(f *StreamFrame) {
	if !f.fromPool {
		return
	}
	if protocol.ByteCount(cap(f.Data)) != protocol.MaxPacketBufferSize {
		panic("wire.PutStreamFrame called with packet of wrong size!")
	}
	pool.Put(f)
}

// Keep a send frame and its owned bytes in one allocation. Parsed and
// caller-constructed frames never reference this pool.
type sendDatagramBuffer struct {
	frame DatagramFrame
	data  [protocol.MaxPacketBufferSize]byte
}

var sendDatagramPool = sync.Pool{New: func() any { return new(sendDatagramBuffer) }}

// NewSendDatagram takes a private copy of prefix and payload. Limit the
// slice capacity to the exact payload even when the backing store is larger.
func NewSendDatagram(prefix, payload []byte) *DatagramFrame {
	size := len(prefix) + len(payload)
	var f *DatagramFrame
	if size <= protocol.MaxPacketBufferSize {
		buf := sendDatagramPool.Get().(*sendDatagramBuffer)
		f = &buf.frame
		f.sendBuffer = buf
		f.Data = buf.data[:size:size]
	} else {
		f = &DatagramFrame{Data: make([]byte, size)}
	}
	f.DataLenPresent = true
	copy(f.Data, prefix)
	copy(f.Data[len(prefix):], payload)
	return f
}

// PutBack releases an owned send frame once serialization and logging
// are complete, or when discarded before sending. The caller must give
// up all references. It returns false for non-pooled frames and copies.
func (f *DatagramFrame) PutBack() bool {
	buf := f.sendBuffer
	if buf == nil || &buf.frame != f {
		return false
	}
	*f = DatagramFrame{}
	sendDatagramPool.Put(buf)
	return true
}
