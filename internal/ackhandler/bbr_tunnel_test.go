package ackhandler

import (
	"slices"
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/congestion"
	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
)

type samplingRecorder struct {
	congestion.SendAlgorithmWithDebugInfos
	sent, discarded []protocol.PacketNumber
}

func (r *samplingRecorder) OnPacketSent(at monotime.Time, flight protocol.ByteCount, pn protocol.PacketNumber, size protocol.ByteCount, eliciting bool) {
	r.sent = append(r.sent, pn)
	r.SendAlgorithmWithDebugInfos.OnPacketSent(at, flight, pn, size, eliciting)
}
func (r *samplingRecorder) OnPacketDiscarded(pn protocol.PacketNumber) {
	r.discarded = append(r.discarded, pn)
	r.SendAlgorithmWithDebugInfos.(interface{ OnPacketDiscarded(protocol.PacketNumber) }).OnPacketDiscarded(pn)
}

func TestBBRSamplerNumbersDistinctAcrossPacketSpaces(t *testing.T) {
	stats := new(utils.ConnectionStats)
	h := NewSentPacketHandler(0, 1250, utils.NewRTTStats(), stats, false, false, nil, protocol.PerspectiveClient, nil, utils.DefaultLogger, false, true).(*sentPacketHandler)
	recorder := &samplingRecorder{SendAlgorithmWithDebugInfos: h.congestion}
	h.congestion = recorder
	var packets packetTracker
	now := monotime.Now()
	for _, level := range []protocol.EncryptionLevel{protocol.EncryptionInitial, protocol.EncryptionHandshake, protocol.Encryption1RTT} {
		pn := h.PopPacketNumber(level.PacketNumberSpace())
		h.SentPacket(now, pn, protocol.InvalidPacketNumber, nil, []Frame{packets.NewPingFrame(pn)}, level, protocol.ECNNon, 1250, false, false)
	}
	if len(recorder.sent) != 3 || recorder.sent[0] >= recorder.sent[1] || recorder.sent[1] >= recorder.sent[2] {
		t.Fatal("sampler packet numbers collide", recorder.sent)
	}
	h.DropPackets(protocol.EncryptionInitial, now.Add(time.Millisecond))
	h.DropPackets(protocol.EncryptionHandshake, now.Add(2*time.Millisecond))
	if len(recorder.discarded) != 2 || recorder.discarded[0] != recorder.sent[0] || recorder.discarded[1] != recorder.sent[1] {
		t.Fatal("dropped keyspace leaked samples", recorder.discarded)
	}
	h.MigratedPath(now.Add(time.Second), 1200)
	if h.congestion.GetCongestionWindow() != 32*1200 || !h.congestion.InSlowStart() {
		t.Fatal("migration lost BBR policy or old MTU/window survived")
	}
}

func TestBBRSamplerDiscardsProbesAndRetry(t *testing.T) {
	stats := new(utils.ConnectionStats)
	h := NewSentPacketHandler(0, 1200, utils.NewRTTStats(), stats, true, false, nil, protocol.PerspectiveClient, nil, utils.DefaultLogger, false, true).(*sentPacketHandler)
	recorder := &samplingRecorder{SendAlgorithmWithDebugInfos: h.congestion}
	h.congestion = recorder
	var tracker packetTracker
	now := monotime.Now()
	send := func(level protocol.EncryptionLevel) {
		pn := h.PopPacketNumber(level.PacketNumberSpace())
		h.SentPacket(now, pn, protocol.InvalidPacketNumber, nil, []Frame{tracker.NewPingFrame(pn)}, level, protocol.ECNNon, 1200, false, false)
	}
	send(protocol.EncryptionInitial)
	send(protocol.Encryption0RTT)
	h.ResetForRetry(now.Add(20 * time.Millisecond))
	if h.bytesInFlight != 0 || stats.BytesInFlight.Load() != 0 {
		t.Fatal("Retry retained in-flight bytes")
	}
	for range 100 {
		send(protocol.Encryption1RTT)
		if !h.QueueProbePacket(protocol.PacketNumberSpaceAppData) {
			t.Fatal("missing probe")
		}
	}
	if !slices.Equal(recorder.sent, recorder.discarded) || !slices.Equal(recorder.sent, tracker.Lost) {
		t.Fatal("each abandoned packet must discard its sample and requeue its frames exactly once")
	}
	if h.bytesInFlight != 0 || stats.BytesInFlight.Load() != 0 || stats.PacketsLost.Load() != 0 || stats.BytesLost.Load() != 0 {
		t.Fatal("discarded samples should not remain in flight or count as congestion loss")
	}
}
