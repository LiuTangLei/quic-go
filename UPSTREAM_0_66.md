# Upstream 0.66 integration

## Source and dependency pins

This merge starts from the published fork `v0.65.0-quic.4`
(`490032da4e7405d552492221052d7f37e5cd5515`) and integrates upstream
[`v0.66.0`](https://github.com/quic-go/quic-go/releases/tag/v0.66.0),
commit `d08d86670a1b480bb81a216fb59f6a2b23e8d444`.
The annotated upstream tag object is
`d252f9e0e675d3b0b5bc4a4c8c127f4973ae2f5d`.

The uTLS replacement is the published
[`LiuTangLei/utls v1.8.3-quic.1`](https://github.com/LiuTangLei/utls/releases/tag/v1.8.3-quic.1),
commit `dcdd517fed827c06b310216bd1219b3e08a35741`. It integrates upstream
uTLS commit `360383f893fbe954ff12a701b87295406abbc156` while retaining the
fork's QUIC session-event and early-data behavior. This is a fork version,
not an official uTLS stable release. The module now requires Go 1.27;
validation used Go 1.27.4.

QPACK remains upstream `github.com/quic-go/qpack v0.6.0`.
The root module has no local replacement. The separate
`integrationtests/gomodvendor` consumer fixture explicitly pins the same
public uTLS fork, because dependency modules' replacements are not inherited.

## Integration details

- Keep lightly tuned BBRv3 as the sole production congestion policy,
  including zero configuration, deprecated selector aliases and migration.
  Preserve the packet-number, packet-size, prior-in-flight and receive-time
  callbacks required by the bandwidth sampler.
- Adopt upstream loss accounting in the ACK handler, including subtracting
  spurious losses. Controllers no longer add the same loss a second time.
  The pacer consistently starts from the configured initial packet size.
  Production ECN remains disabled because this BBRv3 implementation has no
  CE response.
- Retain bounded FIFO datagram batches, reliable-control priority, borrowed
  receive-buffer ownership, cancellable portable socket batches, and the
  MTU target/recovery and temporary-PTO-budget rules. Port these paths to
  upstream's `internal/udp` and crypto-stream-manager APIs.
- Enforce the peer's current datagram-frame limit when draining queued
  frames after rejected 0-RTT. Keep immutable applied transport parameters
  separate from parameters waiting for handshake completion.
- Keep deferred, application-authorized session tickets, TLS exporters,
  early HTTP/3 datagram retention, browser-profile authentication and
  resumption. Supply the same real QUIC parameters plus the reserved
  parameter to the new uTLS preset setter. Preserve TLS error events and
  Go 1.27 connection-state fields, including CurveID and HelloRetryRequest.
- Include upstream's 32-bit CONNECTION_CLOSE reason-length overflow fix.
  Restore the proxy test helper still used by fork-specific MTU regressions.
- Keep `.github` absent. No hosted workflows were restored.

The new upstream Reno/ECN integration tests are adapted to the actual BBRv3
policy. They retain reliable transfer through CoDel, capacity bounds, loss
recovery and checks that production never sends ECT-marked packets.
Reno-specific throughput and ECN-loss-ratio expectations are not BBRv3
performance guarantees.

## Consumer API changes

`http3.HTTPStreamer.HTTPStream()` now returns a single `*http3.Stream`.
Handlers must write the response status and explicitly check
`http.NewResponseController(w).Flush()` before taking stream ownership.

Upstream 0.66 also makes low-level `RequestStream.SendRequestHeader` wait
for the current SETTINGS before Extended CONNECT. That check remains the
default. Authenticated applications that already bind a resumption ticket
to previously received capabilities can use the explicit
`SendRequestHeader0RTT(req, rememberedSettings)` method. It requires
remembered Extended CONNECT permission and only uses it while the TLS
handshake and the current SETTINGS are still pending. It does not publish
cached values as newly negotiated SETTINGS.

This follows [RFC 9114 section 7.2.4.2](https://www.rfc-editor.org/rfc/rfc9114.html#section-7.2.4.2):
remembered settings can govern 0-RTT, and a server must reject early data
if those settings are incompatible. Applications remain responsible for
binding the remembered settings to the correct peer/ticket, early-data
rejection and replay handling, and checking the actual SETTINGS before
confirming the resumed session.

The Tailscale consumer stores an immutable copy of settings received on an
authenticated connection in its exact local-backend/peer cache. No remembered
CONNECT/DATAGRAM permission means a full authenticated handshake. Its server
uses single-use authorization tickets with a configuration-scoped journal,
and its response path still checks current SETTINGS and current authorization.

Release consumers must explicitly pin both fork replacements in their root
module, and update the required QUIC version to `v0.66.0`:

```go
replace github.com/quic-go/quic-go => github.com/LiuTangLei/quic-go v0.66.0-quic.1
replace github.com/refraction-networking/utls => github.com/LiuTangLei/utls v1.8.3-quic.1
```

Existing immutable consumer releases are unchanged.

## Validation on 2026-12-08

All commands used `GOWORK=off GOTOOLCHAIN=go1.27.4 GOMAXPROCS=3` and
`-p=2` where supported.

| Check | Result |
| --- | --- |
| `go test -count=1 -timeout=180s ./...` | PASS |
| Race: root package, HTTP/3, ACK handler, congestion and handshake | PASS |
| Final HTTP/3 and all `integrationtests/self` tests with `-race` | PASS |
| Linux ARMv7, `GOARM=7 CGO_ENABLED=0 go build ./...` | PASS |
| Windows amd64, `CGO_ENABLED=0 go build ./...` | PASS |
| Standalone `integrationtests/gomodvendor` tidy and build with public uTLS pin | PASS |
| `go mod verify` and `git diff --check` | PASS |

The added resumed-HRR regression obtains a real early-data ticket, forces
P-256 HelloRetryRequest, observes real 0-RTT packets, and checks rejection of
early streams without losing PSK resumption, certificate verification,
exporter agreement or bidirectional 1-RTT delivery. It passes normally and
with the race detector, including client and server HRR/curve state.

The consumer first-flight refusal/replay, first-flight request/reply, and
live-session handover tests pass normally and with the race detector. New
negative cases cover missing and disabled remembered capabilities.
Library tests also prove that remembered permission cannot bypass SETTINGS
on a completed initial handshake or override newly received disabled settings.

The CONNECTION_CLOSE parser tests were cross-compiled as ELF32 ARM EABI5 and
executed under Docker's Linux ARMv7 emulation with networking disabled and a
read-only binary mount. All five `TestParseConnectionClose*` tests passed,
including the `0x80000005` reason-length regression. This is real 32-bit
execution under emulation, not a RouterOS hardware or performance result.

No new directional WAN, throughput, CPU or battery improvement is claimed.
