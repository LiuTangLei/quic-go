package quic

import (
	"context"
	"net"

	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/udp"
)

type sender interface {
	Send(p *udp.PacketBuffer, gsoSize uint16, ecn protocol.ECN)
	SendProbe(*udp.PacketBuffer, net.Addr, udp.PacketInfo)
	Run() error
	WouldBlock() bool
	Available() <-chan struct{}
	Close()
}

type queueEntry struct {
	buf     *udp.PacketBuffer
	gsoSize uint16
	ecn     protocol.ECN
}

type sendQueue struct {
	queue        chan queueEntry
	closeCalled  chan struct{} // runStopped when Close() is called
	runStopped   chan struct{} // runStopped when the run loop returns
	available    chan struct{}
	conn         sendConn
	batchWrite   func([][]byte) error
	cancelWrite  context.CancelFunc
	writeContext context.Context
	batchData    [][]byte                // owned by Run; cleared after every synchronous write
	tooLarge     chan protocol.ByteCount // bounded report to the connection owner; never closed
}

var _ sender = &sendQueue{}

const sendQueueCapacity = 8
const maxPortableBatchSize = 32

func newSendQueue(conn sendConn) *sendQueue {
	var batchWrite func([][]byte) error
	var cancelWrite context.CancelFunc
	var writeContext context.Context
	if c, ok := conn.(interface {
		contextBatchWriter() func(context.Context, [][]byte) error
	}); ok {
		if write := c.contextBatchWriter(); write != nil {
			ctx, cancel := context.WithCancel(context.Background())
			cancelWrite = cancel
			writeContext = ctx
			batchWrite = func(p [][]byte) error { return write(ctx, p) }
		}
	}
	if c, ok := conn.(interface{ batchWriter() func([][]byte) error }); ok && batchWrite == nil {
		batchWrite = c.batchWriter()
	}
	capacity := sendQueueCapacity
	if batchWrite != nil {
		if c, ok := conn.(interface{ batchSize() int }); ok {
			if n := c.batchSize(); n >= sendQueueCapacity && n <= maxPortableBatchSize {
				capacity = n
			}
		}
	}
	var batchData [][]byte
	if batchWrite != nil {
		batchData = make([][]byte, capacity)
	}
	return &sendQueue{
		batchWrite:   batchWrite,
		cancelWrite:  cancelWrite,
		writeContext: writeContext,
		tooLarge:     make(chan protocol.ByteCount, 1),
		batchData:    batchData,
		conn:         conn,
		runStopped:   make(chan struct{}),
		closeCalled:  make(chan struct{}),
		available:    make(chan struct{}, 1),
		queue:        make(chan queueEntry, capacity),
	}
}

// Send sends out a packet. It's guaranteed to not block.
// Callers need to make sure that there's actually space in the send queue by calling WouldBlock.
// Otherwise Send will panic.
func (h *sendQueue) Send(p *udp.PacketBuffer, gsoSize uint16, ecn protocol.ECN) {
	select {
	case h.queue <- queueEntry{buf: p, gsoSize: gsoSize, ecn: ecn}:
		// clear available channel if we've reached capacity
		if len(h.queue) == cap(h.queue) {
			select {
			case <-h.available:
			default:
			}
		}
	case <-h.runStopped:
	default:
		panic("sendQueue.Send would have blocked")
	}
}

func (h *sendQueue) SendProbe(p *udp.PacketBuffer, addr net.Addr, info udp.PacketInfo) {
	h.conn.WriteTo(p.Data, addr, info)
}

func (h *sendQueue) WouldBlock() bool {
	return len(h.queue) == cap(h.queue)
}

func (h *sendQueue) Available() <-chan struct{} {
	return h.available
}

func (h *sendQueue) Run() error {
	defer close(h.runStopped)
	var shouldClose bool
	for {
		if shouldClose && len(h.queue) == 0 {
			return nil
		}
		select {
		case <-h.closeCalled:
			h.closeCalled = nil // prevent this case from being selected again
			// make sure that all queued packets are actually sent out
			shouldClose = true
		case e := <-h.queue:
			if h.batchWrite != nil {
				var ready [maxPortableBatchSize]queueEntry
				ready[0] = e
				n := 1
			drainReady:
				for n < cap(h.queue) {
					select {
					case next := <-h.queue:
						ready[n] = next
						n++
					default:
						break drainReady
					}
				}
				// Never wait to form a batch. QUIC already applied pacing and
				// congestion accounting before these packets entered the queue.
				err := h.writeReadyBatch(ready[:n])
				if err != nil && !udp.IsSendMsgSizeErr(err) {
					// Queue replacement during path migration also calls Close. Its
					// intentional cancellation is not a transport failure and must not
					// ask the owner to destroy an otherwise live QUIC connection.
					if h.writeContext != nil && h.writeContext.Err() != nil {
						return nil
					}
					return err
				}
				select {
				case h.available <- struct{}{}:
				default:
				}
				continue
			}
			if err := h.conn.Write(e.buf.Data, e.gsoSize, e.ecn); err != nil {
				h.reportWriteError(err, len(e.buf.Data), e.gsoSize)
				// This additional check enables:
				// 1. Checking for "datagram too large" message from the kernel, as such,
				// 2. Path MTU discovery,and
				// 3. Eventual detection of loss PingFrame.
				if !udp.IsSendMsgSizeErr(err) {
					return err
				}
			}
			e.buf.Release()
			select {
			case h.available <- struct{}{}:
			default:
			}
		}
	}
}

func (h *sendQueue) Close() {
	// A relay can stop consuming its bounded queue. Wake its in-flight write
	// before joining the sender; never close a socket shared by other peers.
	if h.cancelWrite != nil {
		h.cancelWrite()
	}
	close(h.closeCalled)
	// wait until the run loop returned
	<-h.runStopped
	if h.cancelWrite != nil {
		// The owner no longer enqueues after Close. Canceled writes may leave
		// accepted packets behind; release them exactly once without replay.
		for {
			select {
			case e := <-h.queue:
				e.buf.Release()
			default:
				return
			}
		}
	}
}

// GSO errors concern one UDP segment, not the combined host write size.
// Batch errors report the largest datagram in the failed group; its write may
// have been partial, so nothing is replayed. The owner may conservatively
// withdraw a target it can no longer safely assume.
func (h *sendQueue) reportWriteError(err error, size int, gso uint16) {
	if !udp.IsSendMsgSizeErr(err) {
		return
	}
	if gso != 0 {
		size = int(gso)
	}
	select {
	case h.tooLarge <- protocol.ByteCount(size):
	default:
	}
}
