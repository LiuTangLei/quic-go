package congestion

import (
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestBBRv3FullPipeDoesNotBecomeApplicationLimited(t *testing.T) {
	b, _ := newTestBBRv3()
	seedBBRv3Path(b)
	// A 64 KiB producer temporarily yields while the .99-paced pipe remains
	// full. Marking that yield app-limited suppresses useful bandwidth
	// samples and can stop the two-cycle rate filter from aging down.
	for _, mode := range []bbrv3Mode{bbrv3ProbeBWDown, bbrv3ProbeBWCruise, bbrv3ProbeBWRefill, bbrv3ProbeBWUp} {
		b.setMode(mode)
		b.sampler.isAppLimited = false
		b.OnApplicationLimited(b.bdp(1) * 99 / 100)
		require.False(t, b.sampler.isAppLimited, "full pipe in mode %v", mode)
		b.OnApplicationLimited(b.bdp(1) / 4)
		require.True(t, b.sampler.isAppLimited, "a genuinely starved pipe still needs marking")
	}
}

func TestBBRv3LossToleranceRequiresLowQueueDelay(t *testing.T) {
	b, _ := newTestBBRv3()
	seedBBRv3Path(b)
	require.Equal(t, bbrv3LossThreshold, b.lossThreshold(), "no RTT evidence")
	b.rttStats.UpdateRTT(50*time.Millisecond, 0)
	require.False(t, b.inflightTooHigh(5000, 100000), "5% with no standing queue")
	require.True(t, b.inflightTooHigh(9000, 100000), "large losses still stop probing")
	b.rttStats.UpdateRTT(100*time.Millisecond, 0)
	require.Equal(t, bbrv3LossThreshold, b.lossThreshold(), "queued path must keep base response")
	require.True(t, b.inflightTooHigh(5000, 100000))
	b.setMode(bbrv3Startup)
	b.fullBandwidthReached = false
	require.Equal(t, bbrv3LossThreshold, b.lossThreshold())
}

func TestBBRv3RandomLossStillReducesShorttermBounds(t *testing.T) {
	b, _ := newTestBBRv3()
	seedBBRv3Path(b)
	b.rttStats.UpdateRTT(50*time.Millisecond, 0)
	b.lossInRound = true
	b.bwLatest = 60_000_000
	b.inflightLatest = 300000
	b.adaptShorttermModel()
	require.EqualValues(t, 60_000_000, b.bwShortterm)
	require.Equal(t, protocol.ByteCount(700000), b.inflightShortterm)
}

// A time-threshold loss may be reported without an accompanying ACK. Replay
// a paced flight and inspect what the scheduler can send before the next ACK.
func TestBBRv3LossTimerProbeFeedback(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		rtt                         time.Duration
		lost, appLimited, stopProbe bool
	}{
		{"clean", 50 * time.Millisecond, false, false, false},
		{"queued", 100 * time.Millisecond, false, false, false},
		{"low-delay-loss", 50 * time.Millisecond, true, false, false},
		{"queued-loss", 100 * time.Millisecond, true, false, true},
		{"app-limited-queued-loss", 100 * time.Millisecond, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, clock := newTestBBRv3()
			seedBBRv3Path(b)
			b.rttStats.UpdateRTT(b.minRtt, 0)
			b.maxBwCurrent = 8_000_000
			b.startProbeUp(b.maxBwCurrent)
			b.isBWProbeSample = true
			b.updateControl(0)
			up := b.pacingRate
			const size protocol.ByteCount = 1200
			var flight protocol.ByteCount
			start := clock.Now()
			for pn := protocol.PacketNumber(1); pn <= 86; pn++ {
				if pn == 40 && tc.appLimited {
					b.OnApplicationLimited(flight)
				}
				require.True(t, b.CanSend(flight) && b.HasPacingBudget(clock.Now()))
				flight += size
				b.OnPacketSent(clock.Now(), flight, pn, size, true)
				clock.Advance(time.Millisecond)
			}
			// Packet 42 was sent at 41 ms. A missing packet 40 is only two
			// behind, so the ACK leaves a gap for time-based detection.
			clock.Advance(start.Add(41*time.Millisecond + tc.rtt).Sub(clock.Now()))
			b.rttStats.UpdateRTT(tc.rtt, 0)
			for pn := protocol.PacketNumber(1); pn <= 42; pn++ {
				if pn == 40 && tc.lost {
					continue
				}
				b.OnPacketAcked(pn, size, flight, clock.Now())
				flight -= size
			}
			require.Equal(t, up, b.pacingRate)
			before := b.GetCongestionWindow()
			// One 1200-byte loss at a 48 kB send flight is 2.5%. This
			// crosses the queued-path threshold but not the low-delay one.
			clock.Advance(tc.rtt/8 - 2*time.Millisecond)
			if tc.lost {
				b.OnCongestionEvent(40, size, flight)
				flight -= size
			}
			t.Logf("rtt=%s flight=%d pacing=%d->%d cwnd=%d->%d canSend=%t",
				tc.rtt, flight, up, b.pacingRate, before, b.GetCongestionWindow(), b.CanSend(flight))
			require.Equal(t, tc.lost, b.InRecovery())
			require.Equal(t, uint64(b.GetCongestionWindow()), b.connStats.CongestionWindow.Load())
			if !tc.stopProbe {
				require.Equal(t, bbrv3ProbeBWUp, b.mode)
				require.Equal(t, up, b.pacingRate)
				require.Equal(t, before, b.GetCongestionWindow())
				return
			}
			require.Equal(t, bbrv3ProbeBWDown, b.mode)
			require.Equal(t, bbrv3ScaleBandwidth(b.modelBandwidth(), .99*b.pacingGain), b.pacingRate)
			if tc.appLimited {
				require.Equal(t, bbrv3Infinity, b.inflightLongterm)
				return
			}
			require.Equal(t, b.inflightLongterm, b.GetCongestionWindow())
			require.False(t, b.CanSend(flight))
			// New ACKs drain enough flight to resume without waiting for a PTO.
			clock.Advance(20 * time.Millisecond)
			for pn := protocol.PacketNumber(43); pn <= 47; pn++ {
				b.OnPacketAcked(pn, size, flight, clock.Now())
				flight -= size
			}
			require.True(t, b.CanSend(flight) && b.HasPacingBudget(clock.Now()))
		})
	}
}
