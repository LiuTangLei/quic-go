package quic

import (
	"errors"

	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/wire"
)

// SendDatagramsWithPrefix queues a bounded batch of independent RFC 9221
// datagrams. Prefix is prepended to EACH payload. Each caller slice is borrowed
// only until return. n is the number accepted before an error; callers must
// never resend those n datagrams. No datagram boundary, on-wire frame, pacing,
// congestion control or retransmission behavior is changed.
//
// This optional API is useful when an IP engine already has a batch ready. It
// never waits to accumulate application data and retains the existing 32-frame
// send queue bound. Validation failures enqueue nothing.
func (c *Conn) SendDatagramsWithPrefix(prefix []byte, payloads [][]byte) (int, error) {
	if len(payloads) == 0 {
		return 0, nil
	}
	if len(payloads) > 128 {
		return 0, errors.New("datagram batch exceeds 128 packets")
	}
	params := c.appliedPeerParams.Load()
	if params == nil || params.MaxDatagramFrameSize <= 0 {
		return 0, errors.New("datagram support disabled")
	}
	limit := c.maxDatagramDataLen(params)
	for _, p := range payloads {
		if protocol.ByteCount(len(prefix)) > limit || protocol.ByteCount(len(p)) > limit-protocol.ByteCount(len(prefix)) {
			return 0, &DatagramTooLargeError{MaxDatagramPayloadSize: int64(limit)}
		}
	}
	accepted := 0
	for len(payloads) > 0 {
		count := min(len(payloads), maxDatagramSendQueueLen)
		var frames [maxDatagramSendQueueLen]*wire.DatagramFrame
		for i, p := range payloads[:count] {
			frames[i] = wire.NewSendDatagram(prefix, p)
		}
		n, err := c.datagramQueue.addBatch(frames[:count])
		accepted += n
		if err != nil {
			// Only the unaccepted suffix is still owned by this goroutine.
			for _, f := range frames[n:count] {
				f.PutBack()
			}
			return accepted, err
		}
		payloads = payloads[count:]
	}
	return accepted, nil
}

// addBatch wakes the connection loop once per available group rather than
// once per packet. Already accepted data is owned by the queue. A full queue
// applies the same cancellable backpressure as Add; it is not expanded.
func (h *datagramQueue) addBatch(frames []*wire.DatagramFrame) (int, error) {
	n := 0
	h.sendMx.Lock()
	for n < len(frames) {
		select {
		case <-h.closed:
			h.sendMx.Unlock()
			return n, h.closeErr
		default:
		}
		available := maxDatagramSendQueueLen - h.sendQueue.Len()
		if available > 0 {
			end := min(len(frames), n+available)
			for _, f := range frames[n:end] {
				h.sendQueue.PushBack(f)
			}
			n = end
			h.sendMx.Unlock()
			h.hasData()
			if n == len(frames) {
				return n, nil
			}
			h.sendMx.Lock()
			continue
		}
		select {
		case <-h.sent:
		default:
		}
		h.sendMx.Unlock()
		if err := h.waitForSendSpace(true); err != nil {
			return n, err
		}
		h.sendMx.Lock()
	}
	h.sendMx.Unlock()
	return n, nil
}
