# AstraCalls parity: the 1:1 caller flow, step by step

**Status:** reference checklist; kept current as steps land

**Reference pinned at:** AstraCalls `b13ea9367d71c3737405cb50f5e839cf668f1b74` (AGPL-3.0: behavior is
ported with a `// Source of truth:` link per function, never copied)

The working client's outbound 1:1 flow, in wire order, and where meowcaller stands.

| # | AstraCalls step | Source | meowcaller | Since |
|---|---|---|---|---|
| 1 | Resolve the peer LID by the server (`IsOnWhatsApp`), local map as fallback | `internal/wa/socket.go#L98-L125` | `resolvePeerLID`: `GetUserInfo` first, map fallback | v0.0.25 |
| 2 | Devices by usync, Signal sessions asserted, `<destination>` with one `<to><enc>` per device | `signaling_build.go#L43-L55`, `#L82-L89` | `placeCall` + `BuildOffer`: always `<destination>` | v0.0.25 |
| 3 | Offer children: audio 8k, audio 16k, [video], net medium=3, capability, destination, encopt, [device-identity]; **no token** | `signaling_build.go#L56-L100` | same order, no token | v0.0.25 |
| 4 | Offer ack: participants pick our device and the peer device; SSRC/SRTP from them | `callmanager_signaling.go#L232-L291` | `relayParticipantDevices` (self via `self_pid`, peer via `peer_pid` or first foreign) | v0.0.25 (re-applied) |
| 5 | Caller `<preaccept>` once after the offer ack | `callmanager_signaling.go#L277-L289` | `sendCallerPreaccept` | v0.0.25 (re-applied) |
| 6 | Connect to up to 3 relays from the ack at once (2 kept open), port 3478, pion/webrtc with the relay's ICE credentials; in-channel bindings subscribing to the peer SSRC + allocate listing both sides' SSRCs; ping 1.1 s, consent 5 s; media broadcast to every leg | `callmanager_relay.go#L42-L82`, `transport/sctprelay.go`, `transport/stun.go#L115-L153` | `relay.Pool` + `engine_relay_pool.go`; legacy path behind `WithLegacyRelayTransport()` | v0.0.26 |
| 7 | Accept: first accept wins, the accepting device keys the receive side | `callmanager_signaling.go#L100-L134` | `onAccept` + `peerAccepted`; relay blocks no longer re-elect | v0.0.24 |
| 8 | Accept `<enc>` decrypted; a differing callKey rekeys the receive side | `callmanager_signaling.go#L120-L128`, `callmanager_srtp.go#L76-L97` | `acceptedCallKey` + `RekeyFallbackWithKey` | v0.0.25 (re-applied) |
| 9 | `<terminate accepted_elsewhere>` to the bare peer, `<destination>` = devices that did not accept | `callmanager_signaling.go#L145-L170` | `nonAnsweringDevices` (user+device match, PN→LID, skip when unknown) | v0.0.23 |
| 10 | `<transport transport-message-type=1 p2p-cand-round=1><net medium=2 protocol=0/>` to the accepting device | `callmanager_signaling.go#L174-L186` | `sendCallerPostAccept` | v0.0.20 |
| 11 | `<mute_v2 mute-state=0>` to the accepting device | `callmanager_signaling.go#L187` | same | v0.0.20 |
| 12 | `<receipt>` for the accept stanza, from our LID | `callmanager_signaling.go#L188-L195` | `BuildAcceptReceipt`, id from the raw `<call>` | v0.0.25 (re-applied) |
| 13 | Media: send keys from our callKey and our device, receive keys from the peer's key and the accepting device | `callmanager_srtp.go#L23-L74` | per-participant receive pipelines, same inputs | v0.0.24/25 |
| 14 | MLow by cgo (`libopus_mlow`) | `media/mlow_codec_real.go` | pure-Go MLow (`mlow/`) | by design, not ported |

Every step of the caller path is aligned as of v0.0.26, with two deliberate deviations
since v0.0.31: the pool keeps three legs open (the web client keeps two) and no
`accepted_elsewhere` is sent when the primary device answers. **v0.0.31 is live-verified:
audio both ways, outbound and inbound.** A divergence found in a trace is fixed at that step,
not by reverting the build. The pool also carries inbound 1:1 calls; group calls stay on the
legacy single-leg transport.
