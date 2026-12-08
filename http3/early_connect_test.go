package http3

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/quic-go/quic-go/quicvarint"
	"github.com/stretchr/testify/require"
)

func TestRequestStream0RTTRequiresRememberedConnect(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings *Settings
	}{
		{name: "missing"},
		{name: "disabled", settings: &Settings{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := newConnPair(t)
			h3 := (&Transport{}).NewClientConn(client)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			stream, err := h3.OpenRequestStream(ctx)
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodConnect, "https://quic-go.test/tunnel", nil)
			require.NoError(t, err)
			req.Proto = "connect-ip"
			require.ErrorContains(t, stream.SendRequestHeader0RTT(req, tc.settings), "remembered SETTINGS did not enable Extended CONNECT")
		})
	}
}

// A remembered permission cannot bypass negotiation on an initial or completed
// handshake, and current SETTINGS always override the remembered permission.
func TestRequestStream0RTTAfterHandshakeUsesCurrentSettings(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "disabled"
		if enabled {
			name = "enabled"
		}
		t.Run(name, func(t *testing.T) {
			client, server := newConnPair(t)
			h3 := (&Transport{}).NewClientConn(client)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			stream, err := h3.OpenRequestStream(ctx)
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodConnect, "https://quic-go.test/tunnel", nil)
			require.NoError(t, err)
			req.Proto = "connect-ip"
			done := make(chan error, 1)
			go func() {
				done <- stream.SendRequestHeader0RTT(req, &Settings{EnableExtendedConnect: true})
			}()
			select {
			case err := <-done:
				t.Fatalf("remembered SETTINGS bypassed the completed handshake: %v", err)
			case <-time.After(scaleDuration(10 * time.Millisecond)):
			}

			control, err := server.OpenUniStream()
			require.NoError(t, err)
			_, err = control.Write((&settingsFrame{ExtendedConnect: enabled, MaxFieldSectionSize: -1}).Append(quicvarint.Append(nil, streamTypeControlStream)))
			require.NoError(t, err)
			select {
			case err := <-done:
				if enabled {
					require.NoError(t, err)
					_, err = server.AcceptStream(ctx)
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, "http3: server didn't enable Extended CONNECT")
				}
			case <-ctx.Done():
				t.Fatal("request did not observe the current SETTINGS")
			}
		})
	}
}
