// Copyright (c) QUIC fork contributors.
// SPDX-License-Identifier: MIT

package quic

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/ackhandler"
	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
	"github.com/quic-go/quic-go/internal/wire"
)

// The benchmark consumes each frame after dequeue. A real packet owns it
// through serialization and logging, until sent-packet registration.
func BenchmarkDatagramBatchAllocation(b *testing.B) {
	for _, size := range []int{64, 1200} {
		for _, count := range []int{1, 8, 32} {
			b.Run(fmt.Sprintf("bytes=%d/batch=%d", size, count), func(b *testing.B) {
				c := prefixTestConn(1400)
				packets := make([][]byte, count)
				for i := range packets {
					packets[i] = bytes.Repeat([]byte{byte(i)}, size)
				}
				prefix := []byte{0, 0}
				// Initialize the bounded queue before timed iterations.
				if _, err := c.SendDatagramsWithPrefix(prefix, packets); err != nil {
					b.Fatal(err)
				}
				drain := func() {
					for range packets {
						frame := c.datagramQueue.Peek()
						c.datagramQueue.Pop()
						frame.PutBack()
					}
				}
				drain()
				b.ReportAllocs()
				b.SetBytes(int64(count * size))
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					n, err := c.SendDatagramsWithPrefix(prefix, packets)
					if err != nil || n != count {
						b.Fatalf("accepted %d: %v", n, err)
					}
					drain()
				}
			})
		}
	}
}

// BenchmarkSendDatagramToAck includes framing and an immediate synthetic ACK.
// It excludes encryption, UDP and network delay.
func BenchmarkSendDatagramToAck(b *testing.B) {
	for _, size := range []int{64, 1200} {
		for _, count := range []int{1, 8, 32} {
			b.Run(fmt.Sprintf("bytes=%d/batch=%d", size, count), func(b *testing.B) {
				c := prefixTestConn(1400)
				h := ackhandler.NewSentPacketHandler(0, 1400, utils.NewRTTStats(), new(utils.ConnectionStats), true, false, nil, protocol.PerspectiveClient, nil, utils.DefaultLogger)
				var packer packetPacker
				packets := make([][]byte, count)
				for i := range packets {
					packets[i] = make([]byte, size)
				}
				prefix := []byte{0, 0}
				raw := make([]byte, 0, 1400)
				now := monotime.Now()
				ack := &wire.AckFrame{AckRanges: make([]wire.AckRange, 1)}
				b.ReportAllocs()
				b.SetBytes(int64(count * size))
				for b.Loop() {
					n, err := c.SendDatagramsWithPrefix(prefix, packets)
					if err != nil || n != count {
						b.Fatal(n, err)
					}
					for n > 0 {
						pl := c.datagramQueue.appendDatagrams(payload{}, 1400, protocol.MaxByteCount, maxDatagramSendQueueLen, protocol.Version1, true)
						pl.numDatagramFrames = len(pl.frames)
						if len(pl.frames) == 0 {
							b.Fatal("no frames")
						}
						packet, err := packer.appendPacketPayload(raw[:0], pl, 0, protocol.Version1)
						if err != nil {
							b.Fatal(err)
						}
						n -= len(pl.frames)
						pn := h.PopPacketNumber(protocol.PacketNumberSpaceAppData)
						h.SentPacket(now, pn, protocol.InvalidPacketNumber, nil, pl.frames, protocol.Encryption1RTT, protocol.ECNNon, protocol.ByteCount(len(packet)), false, false)
						ack.AckRanges[0] = wire.AckRange{Smallest: pn, Largest: pn}
						now = now.Add(time.Millisecond)
						if _, err := h.ReceivedAck(ack, protocol.Encryption1RTT, now); err != nil {
							b.Fatal(err)
						}
					}
				}
			})
		}
	}
}
