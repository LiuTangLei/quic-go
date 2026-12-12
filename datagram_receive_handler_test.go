package quic

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
	"github.com/quic-go/quic-go/internal/wire"
	"github.com/quic-go/quic-go/qlog"

	"github.com/stretchr/testify/require"
)

func receiveHandlerTestConn() *Conn {
	c := prefixTestConn(1400)
	c.config = &Config{EnableDatagrams: true}
	return c
}

func TestDatagramReceiveHandlerDispatchAndOwnership(t *testing.T) {
	c := receiveHandlerTestConn()
	var taken []byte
	if err := c.SetDatagramReceiveHandler(func(b []byte) bool {
		if len(b) == 0 || b[0] != 7 {
			return false
		}
		taken = bytes.Clone(b)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	selected := []byte{7, 2, 3}
	if err := c.handleDatagramFrame(&wire.DatagramFrame{Data: selected}); err != nil {
		t.Fatal(err)
	}
	clear(selected)
	if !bytes.Equal(taken, []byte{7, 2, 3}) {
		t.Fatal("handler did not receive complete payload")
	}
	fallback := []byte{8, 5, 6}
	if err := c.handleDatagramFrame(&wire.DatagramFrame{Data: fallback}); err != nil {
		t.Fatal(err)
	}
	clear(fallback)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := c.datagramQueue.Receive(ctx)
	if err != nil || !bytes.Equal(got, []byte{8, 5, 6}) {
		t.Fatal("fallthrough ownership or dispatch changed", got, err)
	}
	if err := c.SetDatagramReceiveHandler(nil); err != nil {
		t.Fatal(err)
	}
	if err := c.handleDatagramFrame(&wire.DatagramFrame{Data: []byte{7, 9}}); err != nil {
		t.Fatal(err)
	}
	got, err = c.datagramQueue.Receive(ctx)
	if err != nil || !bytes.Equal(got, []byte{7, 9}) {
		t.Fatal("removing handler did not restore ordinary delivery", got, err)
	}
}

func TestDatagramReceiveHandlerCannotBypassFrameLimits(t *testing.T) {
	c := receiveHandlerTestConn()
	calls := 0
	if err := c.SetDatagramReceiveHandler(func([]byte) bool { calls++; return true }); err != nil {
		t.Fatal(err)
	}
	if err := c.handleDatagramFrame(&wire.DatagramFrame{Data: make([]byte, int(wire.MaxDatagramSize)+1)}); err == nil || calls != 0 {
		t.Fatal("handler bypassed QUIC frame-size validation")
	}
	if err := (&Conn{}).SetDatagramReceiveHandler(func([]byte) bool { return true }); err == nil {
		t.Fatal("enabled receiver without negotiated datagram machinery")
	}
}

func TestDatagramReceiveHandlerConcurrentReplacement(t *testing.T) {
	c := receiveHandlerTestConn()
	var calls atomic.Int64
	receiver := func([]byte) bool { calls.Add(1); return true }
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		for range 300 {
			_ = c.SetDatagramReceiveHandler(receiver)
			_ = c.SetDatagramReceiveHandler(nil)
		}
	}()
	for range 300 {
		if err := c.handleDatagramFrame(&wire.DatagramFrame{Data: []byte{1, 2, 3}}); err != nil {
			t.Fatal(err)
		}
	}
	workers.Wait()
}

func TestParsedDatagramDoesNotOutliveBorrowedPacket(t *testing.T) {
	for _, dispatch := range []string{"queue", "fallthrough", "handler"} {
		t.Run(dispatch, func(t *testing.T) {
			c := receiveHandlerTestConn()
			var taken []byte
			if dispatch != "queue" {
				if err := c.SetDatagramReceiveHandler(func(b []byte) bool {
					if dispatch == "handler" {
						taken = bytes.Clone(b)
						return true
					}
					return false
				}); err != nil {
					t.Fatal(err)
				}
			}
			raw := []byte{3, 7, 8, 9, 0x01}
			parser := wire.NewFrameParser(true, false, false)
			f, n, err := parser.ParseDatagramFrame(0x31, raw, c.version)
			if err != nil || n != 4 {
				t.Fatal(n, err)
			}
			if err := c.handleDatagramFrame(f); err != nil {
				t.Fatal(err)
			}
			clear(raw) // decrypted packet can be recycled immediately after dispatch
			if dispatch != "handler" {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				taken, err = c.datagramQueue.Receive(ctx)
				if err != nil {
					t.Fatal(err)
				}
			}
			if !bytes.Equal(taken, []byte{7, 8, 9}) {
				t.Fatalf("retained packet storage: %v", taken)
			}
		})
	}
}

func TestDatagramParserReuseAndTrace(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		c := receiveHandlerTestConn()
		c.frameParser = *wire.NewFrameParser(true, false, false)
		c.logger = utils.DefaultLogger
		// The parser reuses this descriptor during handleFrames.
		frame, _, err := c.frameParser.ParseDatagramFrame(0x30, []byte{1}, c.version)
		require.NoError(t, err)
		a := []byte{7, 8}
		if invalid {
			a = make([]byte, int(wire.MaxDatagramSize)+1)
		}
		raw, err := (&wire.DatagramFrame{Data: a, DataLenPresent: true}).Append(nil, c.version)
		require.NoError(t, err)
		raw = append(raw, 0x30, 9)
		var logged []qlog.Frame
		_, _, _, err = c.handleFrames(raw, protocol.ConnectionID{}, protocol.Encryption1RTT, func(f []qlog.Frame) { logged = f }, monotime.Now())
		clear(raw)
		require.Nil(t, frame.Data, "the parser retained a decrypted packet")
		require.Len(t, logged, 2)
		require.Equal(t, int64(len(a)), logged[0].Frame.(*qlog.DatagramFrame).Length)
		require.Equal(t, int64(1), logged[1].Frame.(*qlog.DatagramFrame).Length)
		n, _, _ := c.DatagramReceiveQueueStats()
		if invalid {
			require.Error(t, err)
			require.Zero(t, n, "frames following the failure are for tracing only")
			continue
		}
		require.NoError(t, err)
		require.Equal(t, 2, n)
		for _, want := range [][]byte{a, {9}} {
			got, err := c.ReceiveDatagram(t.Context())
			require.NoError(t, err)
			require.Equal(t, want, got)
		}
	}
}

func BenchmarkDatagramReceiveDispatch(b *testing.B) {
	for _, queue := range []bool{false, true} {
		b.Run(map[bool]string{false: "handler", true: "queue"}[queue], func(b *testing.B) {
			c := receiveHandlerTestConn()
			c.frameParser = *wire.NewFrameParser(true, false, false)
			c.logger = utils.DefaultLogger
			if !queue {
				if err := c.SetDatagramReceiveHandler(func([]byte) bool { return true }); err != nil {
					b.Fatal(err)
				}
			}
			raw := make([]byte, 1201)
			raw[0] = 0x30
			now := monotime.Now()
			b.ReportAllocs()
			for b.Loop() {
				_, _, _, err := c.handleFrames(raw, protocol.ConnectionID{}, protocol.Encryption1RTT, nil, now)
				if err != nil {
					b.Fatal(err)
				}
				if queue {
					if _, err := c.ReceiveDatagram(b.Context()); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
