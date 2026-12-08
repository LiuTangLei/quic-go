package self_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"math/big"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/testutils/simnet"
	"github.com/stretchr/testify/require"
)

// A cached browser session must keep its PSK binder valid through HRR while
// dropping early_data from the second ClientHello. Rejected early streams must
// not leak into the resumed, authenticated 1-RTT connection.
func TestBrowserProfileResumedHRRRejectsZeroRTT(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		cert := &x509.Certificate{
			SerialNumber: big.NewInt(43), DNSNames: []string{"localhost"},
			NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
		require.NoError(t, err)
		leaf, err := x509.ParseCertificate(der)
		require.NoError(t, err)
		roots := x509.NewCertPool()
		roots.AddCert(leaf)
		serverTLS := &tls.Config{
			Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
			NextProtos:   []string{"h3"}, MinVersion: tls.VersionTLS13,
			CurvePreferences: []tls.CurveID{tls.X25519},
		}
		var ticketKey [32]byte
		_, err = rand.Read(ticketKey[:])
		require.NoError(t, err)
		serverTLS.SetSessionTicketKeys([][32]byte{ticketKey})
		hrrTLS := serverTLS.Clone()
		hrrTLS.CurvePreferences = []tls.CurveID{tls.CurveP256}
		var forceHRR atomic.Bool
		selectorTLS := serverTLS.Clone()
		selectorTLS.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
			if forceHRR.Load() {
				return hrrTLS, nil
			}
			return serverTLS, nil
		}

		router := &zeroRTTCountingRouter{Router: &simnet.PerfectRouter{}}
		clientSocket, serverSocket, closeFn := newSimnetLinkWithRouter(t, 20*time.Millisecond, router)
		defer closeFn(t)
		listener, err := quic.ListenEarly(serverSocket, selectorTLS, getQuicConfig(&quic.Config{Allow0RTT: true}))
		require.NoError(t, err)
		defer listener.Close()
		transport := &quic.Transport{Conn: clientSocket}
		defer transport.Close()
		cache := &notifyingSessionCache{ClientSessionCache: tls.NewLRUClientSessionCache(4), ready: make(chan struct{})}
		clientTLS := &tls.Config{RootCAs: roots, ServerName: "localhost", NextProtos: []string{"h3"}, ClientSessionCache: cache, MinVersion: tls.VersionTLS13}
		cfg := getQuicConfig(&quic.Config{ClientHelloProfile: "chromium-h3"})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		first, err := transport.Dial(ctx, listener.Addr(), clientTLS, cfg)
		require.NoError(t, err)
		defer first.CloseWithError(0, "")
		firstServer, err := listener.Accept(ctx)
		require.NoError(t, err)
		defer firstServer.CloseWithError(0, "")
		select {
		case <-cache.ready:
		case <-ctx.Done():
			t.Fatal("initial browser connection did not obtain a session ticket")
		}
		cached, ok := cache.Get("localhost")
		require.True(t, ok)
		_, state, err := cached.ResumptionState()
		require.NoError(t, err)
		require.True(t, state.EarlyData, "the HRR attempt must start with a 0-RTT-capable ticket")
		require.False(t, first.ConnectionState().TLS.DidResume)
		require.False(t, firstServer.ConnectionState().TLS.HelloRetryRequest)
		require.NoError(t, first.CloseWithError(0, "ticket received"))

		// Keep the same certificate and ticket key, changing only supported
		// key shares. Chromium offers P256 but does not send it initially.
		forceHRR.Store(true)
		earlyConn, err := transport.DialEarly(ctx, listener.Addr(), clientTLS, cfg)
		require.NoError(t, err)
		defer earlyConn.CloseWithError(0, "")
		require.False(t, earlyConn.ConnectionState().TLS.HandshakeComplete)
		earlyStream, err := earlyConn.OpenUniStream()
		require.NoError(t, err)
		_, err = earlyStream.Write([]byte("discard this rejected early stream"))
		require.NoError(t, err)
		require.NoError(t, earlyStream.Close())
		select {
		case <-earlyConn.HandshakeComplete():
		case <-ctx.Done():
			t.Fatal("resumed browser HRR handshake did not complete")
		}
		server, err := listener.Accept(ctx)
		require.NoError(t, err)
		defer server.CloseWithError(0, "")
		select {
		case <-server.HandshakeComplete():
		case <-ctx.Done():
			t.Fatal("server did not complete the resumed HRR handshake")
		}
		require.Positive(t, router.Num0RTTPackets(), "the test must send real 0-RTT packets")
		for _, c := range []*quic.Conn{earlyConn, server} {
			require.True(t, c.ConnectionState().TLS.HelloRetryRequest)
			require.Equal(t, tls.CurveP256, c.ConnectionState().TLS.CurveID)
			require.True(t, c.ConnectionState().TLS.DidResume)
			require.False(t, c.ConnectionState().Used0RTT)
		}
		require.NotEmpty(t, earlyConn.ConnectionState().TLS.VerifiedChains)
		require.Equal(t, "chromium-h3", earlyConn.ConnectionState().ClientHelloProfile)
		_, err = earlyConn.OpenUniStream()
		require.ErrorIs(t, err, quic.Err0RTTRejected)
		client, err := earlyConn.NextConnection(ctx)
		require.NoError(t, err)
		clientBinding, err := client.ExportKeyingMaterial("resumed HRR binding", []byte("authenticated peer"), 32)
		require.NoError(t, err)
		serverBinding, err := server.ExportKeyingMaterial("resumed HRR binding", []byte("authenticated peer"), 32)
		require.NoError(t, err)
		require.Equal(t, clientBinding, serverBinding)

		// Reusing stream 0 after rejection must deliver only the new payload,
		// and both directions must still deliver the final byte and FIN.
		payload := []byte("authenticated resumed 1-RTT data after HRR")
		for i, sender := range []*quic.Conn{client, server} {
			receiver := []*quic.Conn{server, client}[i]
			stream, err := sender.OpenUniStream()
			require.NoError(t, err)
			_, err = stream.Write(payload)
			require.NoError(t, err)
			require.NoError(t, stream.Close())
			recv, err := receiver.AcceptUniStream(ctx)
			require.NoError(t, err)
			require.NoError(t, recv.SetReadDeadline(time.Now().Add(time.Second)))
			got, err := io.ReadAll(recv)
			require.NoError(t, err)
			require.Equal(t, payload, got)
		}
	})
}
