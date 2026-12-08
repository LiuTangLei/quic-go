package congestion

import (
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
	"github.com/stretchr/testify/require"
)

func TestControllerLossAccountingAndInitialPacketSize(t *testing.T) {
	constructors := map[string]func(Clock, *utils.RTTStats, protocol.ByteCount, *utils.ConnectionStats) SendAlgorithmWithDebugInfos{
		"reno": func(clock Clock, rtt *utils.RTTStats, size protocol.ByteCount, stats *utils.ConnectionStats) SendAlgorithmWithDebugInfos {
			return NewCubicSender(clock, rtt, stats, size, true, nil)
		},
		"bbr": func(clock Clock, rtt *utils.RTTStats, size protocol.ByteCount, stats *utils.ConnectionStats) SendAlgorithmWithDebugInfos {
			return NewBBRSender(clock, rtt, size, stats)
		},
		"bbr-v3": func(clock Clock, rtt *utils.RTTStats, size protocol.ByteCount, stats *utils.ConnectionStats) SendAlgorithmWithDebugInfos {
			return NewBBRv3Sender(clock, rtt, size, stats)
		},
	}
	for name, newSender := range constructors {
		t.Run(name+"/loss-statistics", func(t *testing.T) {
			clock := mockClock(time.Second)
			stats := new(utils.ConnectionStats)
			// The ackhandler has already recorded the connection's losses.
			stats.PacketsLost.Store(4)
			stats.BytesLost.Store(4800)
			sender := newSender(&clock, utils.NewRTTStats(), 1200, stats)
			sender.OnPacketSent(clock.Now(), 1200, 1, 1200, true)
			sender.OnCongestionEvent(1, 1200, 1200)
			require.EqualValues(t, 4, stats.PacketsLost.Load())
			require.EqualValues(t, 4800, stats.BytesLost.Load())

			// ECN also must not change packet or byte loss counters.
			sender.OnPacketSent(clock.Now(), 1200, 2, 1200, true)
			sender.OnCongestionEvent(2, 0, 1200)
			require.EqualValues(t, 4, stats.PacketsLost.Load())
			require.EqualValues(t, 4800, stats.BytesLost.Load())
		})
		t.Run(name+"/initial-packet-size", func(t *testing.T) {
			const size protocol.ByteCount = 1500
			clock := mockClock(time.Second)
			rtt := utils.NewRTTStats()
			rtt.UpdateRTT(time.Second, 0)
			sender := newSender(&clock, rtt, size, new(utils.ConnectionStats))
			for pn := protocol.PacketNumber(0); sender.HasPacingBudget(clock.Now()); pn++ {
				require.Less(t, pn, protocol.PacketNumber(1000), "initial burst must be finite")
				sender.OnPacketSent(clock.Now(), protocol.ByteCount(pn+1)*size, pn, size, true)
			}
			next := sender.TimeUntilSend(0)
			require.NotZero(t, next)
			require.True(t, sender.HasPacingBudget(next), "pacing wake-up must cover the configured packet size")
		})
	}
}
