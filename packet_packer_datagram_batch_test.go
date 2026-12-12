// Copyright (c) QUIC fork contributors.
// SPDX-License-Identifier: MIT

package quic

import (
	"bytes"
	"testing"

	"github.com/quic-go/quic-go/internal/ackhandler"
	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/udp"
	"github.com/quic-go/quic-go/internal/wire"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func datagramBatchPacker(t *testing.T, hasReliable bool) *testPacketPacker {
	ctrl := gomock.NewController(t)
	tp := newTestPacketPacker(t, ctrl, protocol.PerspectiveServer)
	tp.packer.SetMaxDatagramFrameSize(protocol.MaxByteCount)
	tp.ackFramer.EXPECT().GetAckFrame(protocol.Encryption1RTT, gomock.Any(), gomock.Any()).AnyTimes()
	tp.pnManager.EXPECT().PeekPacketNumber(protocol.PacketNumberSpaceAppData).Return(protocol.PacketNumber(1), protocol.PacketNumberLen2).AnyTimes()
	tp.pnManager.EXPECT().PopPacketNumber(protocol.PacketNumberSpaceAppData).Return(protocol.PacketNumber(1)).AnyTimes()
	tp.sealingManager.EXPECT().Get1RTTSealer().Return(newMockShortHeaderSealer(ctrl), nil).AnyTimes()
	tp.framer.EXPECT().HasData().Return(hasReliable).AnyTimes()
	if hasReliable {
		tp.framer.EXPECT().AppendControlFrames(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(f []ackhandler.Frame, _ protocol.ByteCount, _ monotime.Time, _ protocol.Version) ([]ackhandler.Frame, protocol.ByteCount) {
			return append(f, ackhandler.Frame{Frame: &wire.PingFrame{}}), 1
		}).AnyTimes()
		tp.framer.EXPECT().AppendStreamFrames(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(f []ackhandler.Frame, s []ackhandler.StreamFrame, _ protocol.ByteCount, _ protocol.Version) ([]ackhandler.Frame, []ackhandler.StreamFrame, protocol.ByteCount) {
			return f, s, 0
		}).AnyTimes()
	}
	return tp
}

func TestPackReadyDatagramsTogetherWithoutCrossingBoundaries(t *testing.T) {
	tp := datagramBatchPacker(t, false)
	for i := range 8 {
		tp.datagramQueue.Add(&wire.DatagramFrame{DataLenPresent: true, Data: bytes.Repeat([]byte{byte(i)}, 64)})
	}
	buffer := udp.GetPacketBuffer()
	defer buffer.Release()
	p, e := tp.packer.AppendPacket(buffer, 1200, monotime.Now(), protocol.Version1)
	require.NoError(t, e)
	require.Len(t, p.Frames, 8)
	require.LessOrEqual(t, len(buffer.Data), 1200)
	for i, f := range p.Frames {
		require.Equal(t, bytes.Repeat([]byte{byte(i)}, 64), f.Frame.(*wire.DatagramFrame).Data)
		require.Nil(t, f.Handler)
	}
	require.Nil(t, tp.datagramQueue.Peek())
}

func TestPackDatagramsKeepNextFrameThatDoesNotFitRemainder(t *testing.T) {
	tp := datagramBatchPacker(t, false)
	first := &wire.DatagramFrame{DataLenPresent: true, Data: make([]byte, 700)}
	next := &wire.DatagramFrame{DataLenPresent: true, Data: make([]byte, 800)}
	tp.datagramQueue.Add(first)
	tp.datagramQueue.Add(next)
	buffer := udp.GetPacketBuffer()
	defer buffer.Release()
	p, e := tp.packer.AppendPacket(buffer, 1200, monotime.Now(), protocol.Version1)
	require.NoError(t, e)
	require.Len(t, p.Frames, 1)
	require.Same(t, next, tp.datagramQueue.Peek())
	second := udp.GetPacketBuffer()
	defer second.Release()
	p, e = tp.packer.AppendPacket(second, 1200, monotime.Now(), protocol.Version1)
	require.NoError(t, e)
	require.Len(t, p.Frames, 1)
	require.Same(t, next, p.Frames[0].Frame)
}

func TestPackDatagramsPreserveReliableDataOpportunity(t *testing.T) {
	tp := datagramBatchPacker(t, true)
	for range 2 {
		tp.datagramQueue.Add(&wire.DatagramFrame{DataLenPresent: true, Data: make([]byte, 64)})
	}
	buffer := udp.GetPacketBuffer()
	defer buffer.Release()
	p, e := tp.packer.AppendPacket(buffer, 1200, monotime.Now(), protocol.Version1)
	require.NoError(t, e)
	require.Len(t, p.Frames, 2)
	datagrams, pings := 0, 0
	for _, f := range p.Frames {
		switch f.Frame.(type) {
		case *wire.DatagramFrame:
			datagrams++
		case *wire.PingFrame:
			pings++
		}
	}
	require.Equal(t, 1, datagrams)
	require.Equal(t, 1, pings)
	require.NotNil(t, tp.datagramQueue.Peek())
}

func TestPackDatagramsDropsOnlyAnOversizedEmptyPacketHead(t *testing.T) {
	tp := datagramBatchPacker(t, false)
	tp.datagramQueue.Add(&wire.DatagramFrame{DataLenPresent: true, Data: make([]byte, 2000)})
	next := &wire.DatagramFrame{DataLenPresent: true, Data: make([]byte, 64)}
	tp.datagramQueue.Add(next)
	buffer := udp.GetPacketBuffer()
	defer buffer.Release()
	p, e := tp.packer.AppendPacket(buffer, 1200, monotime.Now(), protocol.Version1)
	require.NoError(t, e)
	require.Len(t, p.Frames, 1)
	require.Same(t, next, p.Frames[0].Frame)
	require.Nil(t, tp.datagramQueue.Peek())
}

func TestDatagramBatchUsesImmutablePublishedParameters(t *testing.T) {
	c := prefixTestConn(1400)
	params := *c.appliedPeerParams.Load()
	params.MaxDatagramFrameSize = 64
	c.appliedPeerParams.Store(&params)
	n, e := c.SendDatagramsWithPrefix(nil, [][]byte{make([]byte, 100)})
	var large *DatagramTooLargeError
	require.ErrorAs(t, e, &large)
	require.Zero(t, n)
	require.Nil(t, c.datagramQueue.Peek())
	c.peerParams.Store(nil) // the public API must not read mutable handshake storage
	n, e = c.SendDatagramsWithPrefix(nil, [][]byte{{1, 2, 3}})
	require.NoError(t, e)
	require.Equal(t, 1, n)
}

func TestPackDatagramsAlternateWithFullStreams(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(map[bool]string{false: "new", true: "retransmit"}[retry], func(t *testing.T) {
			tp := datagramBatchPacker(t, false)
			f := newTestFramer()
			tp.packer.framer = f
			s := NewMockStreamFrameGetter(gomock.NewController(t))
			s.EXPECT().priority().Return(defaultUrgency, true, uint32(0)).AnyTimes()
			const count = maxDatagramSendQueueLen
			for i := range count {
				require.NoError(t, tp.datagramQueue.Add(&wire.DatagramFrame{Data: bytes.Repeat([]byte{byte(i)}, 1136)}))
				sf := ackhandler.StreamFrame{Frame: &wire.StreamFrame{StreamID: 4, Offset: protocol.ByteCount(i * 1136), Data: make([]byte, 1136), DataLenPresent: true}}
				if retry {
					s.EXPECT().popRetransmissionFrame(gomock.Any(), protocol.Version1).Return(sf, true)
				} else {
					s.EXPECT().popStreamFrame(gomock.Any(), protocol.Version1).Return(sf, nil, sendStateReady)
				}
			}
			if retry {
				f.AddStreamWithRetransmission(4, s)
			} else {
				f.AddActiveStream(4, s)
			}
			for i := range count {
				d := packMixedPacket(t, tp)
				require.Len(t, d.Frames, 1)
				require.Equal(t, byte(i), d.Frames[0].Frame.(*wire.DatagramFrame).Data[0])
				require.Empty(t, d.StreamFrames)
				p := packMixedPacket(t, tp)
				require.Len(t, p.StreamFrames, 1)
				require.Equal(t, protocol.ByteCount(i*1136), p.StreamFrames[0].Frame.Offset)
				require.Empty(t, p.Frames)
			}
			require.Nil(t, tp.datagramQueue.Peek())
		})
	}
}

func TestStreamTurnWithDatagram(t *testing.T) {
	for _, tc := range []struct {
		name        string
		streamBytes int
	}{{"blocked", 0}, {"fits", 3}, {"needs_length", 47}} {
		t.Run(tc.name, func(t *testing.T) {
			tp := datagramBatchPacker(t, false)
			f := newTestFramer()
			tp.packer.framer = f
			s := NewMockStreamFrameGetter(gomock.NewController(t))
			s.EXPECT().priority().Return(defaultUrgency, true, uint32(0)).AnyTimes()
			if tc.streamBytes == 0 {
				s.EXPECT().popStreamFrame(gomock.Any(), protocol.Version1).Return(ackhandler.StreamFrame{}, nil, sendStateConnBlocked)
			} else {
				stream := &wire.StreamFrame{StreamID: 4, DataLenPresent: true, Data: make([]byte, tc.streamBytes)}
				s.EXPECT().popStreamFrame(gomock.Any(), protocol.Version1).Return(ackhandler.StreamFrame{Frame: stream}, nil, sendStateIdle)
			}
			f.AddActiveStream(4, s)
			for range 2 {
				require.NoError(t, tp.datagramQueue.Add(&wire.DatagramFrame{Data: make([]byte, 1136)}))
			}
			require.Empty(t, packMixedPacket(t, tp).StreamFrames)
			p := packMixedPacket(t, tp)
			switch tc.name {
			case "blocked":
				require.Empty(t, p.StreamFrames)
				require.Len(t, p.Frames, 1)
			case "fits":
				require.Len(t, p.StreamFrames, 1)
				require.Len(t, p.Frames, 1)
				require.True(t, p.Frames[0].Frame.(*wire.DatagramFrame).DataLenPresent)
			case "needs_length":
				// Only the length-less form would fit. It cannot precede a STREAM.
				require.Len(t, p.StreamFrames, 1)
				require.Empty(t, p.Frames)
				require.Len(t, packMixedPacket(t, tp).Frames, 1)
			}
			require.Nil(t, tp.datagramQueue.Peek())
		})
	}
}

func packMixedPacket(t *testing.T, tp *testPacketPacker) shortHeaderPacket {
	t.Helper()
	b := udp.GetPacketBuffer()
	defer b.Release()
	p, err := tp.packer.AppendPacket(b, 1200, monotime.Now(), protocol.Version1)
	require.NoError(t, err)
	require.LessOrEqual(t, len(b.Data), 1200)
	return p
}
