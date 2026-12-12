package quic

import (
	"github.com/quic-go/quic-go/internal/ackhandler"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/qlog"
)

// appendDatagrams drains only the ready FIFO prefix that fits this packet.
// Keep one lock and one producer notification per packet, rather than a
// Peek/Pop lock pair and notification per frame. Never wait for more data.
//
// full says that maxPayloadSize is all a packet on this path can carry: a
// 1-RTT packet that has the UDP datagram to itself. Only then does a frame
// that does not fit an empty packet show that the path can no longer carry it.
// A 0-RTT packet, or one that shares its datagram with handshake packets, is
// smaller for reasons that end with the handshake; the frame waits for the
// next packet instead of being dropped.
func (h *datagramQueue) appendDatagrams(pl payload, maxPayloadSize, maxDatagramFrameSize protocol.ByteCount, limit int, v protocol.Version, full bool) payload {
	h.sendMx.Lock()
	removed := false
	var dropped []int
	for range min(limit, maxDatagramSendQueueLen) {
		if h.sendQueue.Empty() {
			break
		}
		f := h.sendQueue.PeekFront()
		f.DataLenPresent = true
		size := f.Length(v)
		// STREAMs are always serialized last, even when scheduled first.
		if size > maxPayloadSize-pl.length && len(pl.streamFrames) == 0 {
			f.DataLenPresent = false
			size = f.Length(v)
		}
		tooLarge := size > maxDatagramFrameSize
		if tooLarge || size > maxPayloadSize-pl.length {
			if tooLarge || (full && pl.ack == nil && len(pl.frames) == 0 && len(pl.streamFrames) == 0) {
				// A rejected 0-RTT can reduce the peer's datagram limit.
				// Enforce it independently of this packet's temporary budget.
				h.sendQueue.PopFront()
				if h.qlogger != nil {
					dropped = append(dropped, len(f.Data))
				}
				f.PutBack()
				removed = true
				continue
			}
			f.DataLenPresent = true
			// Do not skip a FIFO head just because an ACK or earlier frame
			// consumed this packet's remaining space.
			break
		}
		pl.frames = append(pl.frames, ackhandler.Frame{Frame: f})
		pl.length += size
		h.sendQueue.PopFront()
		removed = true
		if !f.DataLenPresent {
			break // a frame without a length must be last
		}
	}
	h.sendMx.Unlock()
	if removed {
		select {
		case h.sent <- struct{}{}:
		default:
		}
	}
	for _, size := range dropped {
		h.qlogger.RecordEvent(qlog.DatagramDropped{Direction: qlog.DirectionSending, Raw: qlog.RawInfo{Length: size, PayloadLength: qlog.OmitLength}, Trigger: "too_large"})
	}
	return pl
}
