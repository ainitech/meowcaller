# Relay pool: the web client's media transport

**Status:** implemented; **live-verified on v0.0.31**: audio both ways on an outbound call to an
Android with a companion paired and on an inbound call (consumer, 2026-12-09). Default for 1:1
calls in both directions; `WithLegacyRelayTransport()` restores the single-leg transport. Group
calls stay on the legacy transport. Which of the two v0.0.31 changes (three open legs, no
`accepted_elsewhere` when the primary answers) carried the fix is not yet isolated.

**Reference pinned at:** AstraCalls `b13ea9367d71c3737405cb50f5e839cf668f1b74`
(`internal/voip/transport/sctprelay.go`, `internal/voip/transport/stun.go#L115-L153`,
`internal/voip/transport/subscriptions.go`, `internal/voip/call/callmanager_relay.go#L42-L82`,
`internal/voip/core/types.go#L60-L62`). AGPL-3.0: behavior ported, no code copied.

## What differs from the single-leg transport (pre-v0.0.26)

| | single leg (v0.0.20–25) | pool (web client) |
|---|---|---|
| relays | one elected endpoint, redial on stall, port flip 3478/3480, endpoint switch | up to 3 dialled in parallel, 2 kept open, no redial |
| port | the advertised `<te2>` port | always 3478 |
| connection | DTLS straight over UDP, SCTP, pre-negotiated data channel id 0 | pion/webrtc: ICE (ufrag = auth token or token, base64; pwd = relay key), DTLS against the known relay fingerprint, data channel `wa-web-call` unordered |
| registration | WASM allocate with our 9 stream SSRCs | in-channel bindings (USERNAME `ufrag:localUfrag`, PRIORITY 16777215, ICE-CONTROLLING, SENDER-SUBSCRIPTIONS = **peer audio SSRC**, MESSAGE-INTEGRITY, FINGERPRINT), one more under the token when it differs from the auth token, one bare binding, then the allocate (token, SSRC list **ours + the peer's**, XOR relay address, MESSAGE-INTEGRITY); repeated at 50/150/500/3000 ms and whenever the peer device changes |
| keepalive | allocate + ping every 1 s, no bindings | ping every 1.1 s, consent bindings every 5 s × [0.8, 1.2) |
| send | one leg | every open leg |
| receive | one leg | any leg |

The peer-SSRC subscription is the piece the single leg never sent: the relay learns which
stream to forward to us from it.

## Reference source (AstraCalls)

```go
// sctprelay.go — constants
relayConnectionTimeout = 20 * time.Second
relayKeepaliveInterval = 1100 * time.Millisecond
relayConsentBasePeriod = 5 * time.Second
maxDialRelays = 3
maxOpenRelays = 2

// sctprelay.go — ConfigureRelays dials every relay in parallel, skipping known ids
for _, r := range relays {
    if dialed >= maxDialRelays { break }
    ...
    go func(rc RelayConfig) { defer wg.Done(); m.connectToRelay(rc) }(r)
}

// sctprelay.go — connectToRelay
pc, err := relayAPI.NewPeerConnection(webrtc.Configuration{})
ordered := false
channel, err := pc.CreateDataChannel("wa-web-call", &webrtc.DataChannelInit{Ordered: &ordered})
channel.OnOpen(func() {
    if m.countOpenLocked() >= maxOpenRelays { go m.closeConnection(id); return }
    conn.state = relayStateOpen
    m.sendStunRegistration(conn)
    m.startKeepalive(conn)
})
channel.OnMessage(func(msg webrtc.DataChannelMessage) { m.onReceive(msg.Data) })
offer, _ := pc.CreateOffer(nil)
pc.SetLocalDescription(offer)
conn.localUfrag = extractFirst(reUfrag, offer.SDP)
munged := m.modifySdpForRelay(offer.SDP, info)
pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: munged})

// sctprelay.go — modifySdpForRelay
out := reSetup.ReplaceAllString(sdp, "a=setup:passive")
iceUfrag := info.AuthToken; if iceUfrag == "" { iceUfrag = info.Token }
out = reUfragLine.ReplaceAllString(out, "a=ice-ufrag:"+iceUfrag)
out = rePwdLine.ReplaceAllString(out, "a=ice-pwd:"+info.Key)
out = reFingerprint.ReplaceAllString(out, "a=fingerprint:"+core.WADTLSFingerprint)
out = reMaxMsg.ReplaceAllString(out, "a=max-message-size:1500")
out = reIceOptions.ReplaceAllString(out, "")
out = reCandidate.ReplaceAllString(out, "")
out = reEndCand.ReplaceAllString(out, "")
candidate := fmt.Sprintf("a=candidate:2 1 udp 2122262783 %s %d typ host generation 0 network-cost 5", info.IP, info.Port)
out += candidate + "\r\n" + "a=end-of-candidates" + "\r\n"

// sctprelay.go — sendStunRegistration (send(), then again at 50, 150, 500, 3000 ms)
ssrc := m.subscriptionSsrc; if ssrc == 0 { ssrc = m.audioSsrc }
subs := BuildSenderSubscriptions(ssrc)
if localUfrag != "" {
    username := []byte(remoteUfrag + ":" + localUfrag)
    m.sendRaw(conn, BuildBindingRequestWithSubs(username, hmacKey, subs, true, true))
}
if info.Token != "" && info.Token != remoteUfrag && localUfrag != "" {
    username := []byte(info.Token + ":" + localUfrag)
    m.sendRaw(conn, BuildBindingRequestWithSubs(username, hmacKey, subs, true, true))
}
m.sendRaw(conn, BuildBindingRequestWithSubs(nil, nil, subs, false, false))
if len(info.RawToken) > 0 {
    selfSsrcs = []uint32{m.audioSsrc}; peerSsrcs = []uint32{m.subscriptionSsrc}   // or the video stream lists
    ssrcList := BuildSSRCSubscriptionList(selfSsrcs, peerSsrcs, 0, 0)
    m.sendRaw(conn, BuildAllocateForRelay(info.RawToken, ssrcList, hmacKey, info.IP, info.Port))
}

// sctprelay.go — startKeepalive
m.sendRaw(conn, BuildWhatsAppPing())
ticker := time.NewTicker(relayKeepaliveInterval)
consent := time.NewTimer(consentInterval())   // relayConsentBasePeriod × [0.8, 1.2)
...  <-ticker.C: m.sendRaw(conn, BuildWhatsAppPing())
...  <-consent.C: m.sendConsentBinding(conn); consent.Reset(consentInterval())

// subscriptions.go
func BuildSenderSubscriptions(ssrc uint32) []byte {
    inner := concat(encodeProtobufVarintField(3, uint64(ssrc)), encodeProtobufVarintField(5, 0), encodeProtobufVarintField(6, 0))
    return encodeProtobufLengthDelimited(1, inner)
}
func subscriptionEntries(pid int, ssrcs []uint32) [][]byte {   // {1: pid, 2: 1, 3: ssrc} per SSRC
    inner := concat(encodeProtobufVarintField(1, uint64(pid)), encodeProtobufVarintField(2, 1), encodeProtobufVarintField(3, uint64(ssrc)))
    entries = append(entries, encodeProtobufLengthDelimited(1, inner))
}

// stun.go
func BuildAllocateForRelay(senderSubscriptions, ssrcList, hmacKey []byte, relayIP string, relayPort int) []byte {
    parts = append(parts, encodeAttribute(attrSenderSubscriptions /* 0x4000 */, senderSubscriptions /* the raw token */))
    parts = append(parts, encodeAttribute(attrSsrcList /* 0x4024 */, ssrcList))
    parts = append(parts, encodeAttribute(attrXorRelayedAddress /* 0x0016 */, encodeXorRelayedAddress(relayIP, relayPort)))
    return buildStunMessage(stunAllocateRequest, concat(parts...), txid, hmacKey, false)
}
func BuildBindingRequestWithSubs(username, hmacKey, senderSubscriptions []byte, includeIceControlling, includeFingerprint bool) []byte {
    USERNAME (if any), PRIORITY = 16_777_215, ICE-CONTROLLING (8 random bytes, if asked),
    SENDER-SUBSCRIPTIONS 0x4000 (if any), MESSAGE-INTEGRITY (if key), FINGERPRINT (if asked)
}

// callmanager_relay.go — buildRelayConfigs: protocol 0 only, one per IP, Port: 3478
// relayack.go — sortRelaysByRtt: ascending c2r_rtt, missing RTT last
// core/types.go
const WADTLSFingerprint = "sha-256 F9:CA:0C:98:A3:CC:71:D6:42:CE:5A:E2:53:D2:15:20:D3:1B:BA:D8:57:A4:F0:AF:BE:0B:FB:F3:6B:0C:A0:68"
```

## Two web-client behaviors added in v0.0.28 (outbound: peer heard us, we did not hear the peer)

- **Re-register on every accept.** AstraCalls calls `ResendSubscriptions()` in
  `HandleCallAccept` unconditionally (`callmanager_signaling.go#L161`). We only re-sent when
  the answering device differed from the elected one. On a plain single-device call the
  registration (bindings + allocate with the peer SSRC list) had gone out at ack time, 50 ms
  to 3 s later, before the callee existed on the relay; nothing was sent again at accept.
  Now `engineCall.resubscribe` (the pool's `Resubscribe`) runs on every 1:1 accept.
- **Follow the peer's actual audio SSRC.** AstraCalls adopts the SSRC of the first audio
  packet that is not ours (`callmanager_media.go#L209-L220`, `actualPeerSet`) and re-sends
  the subscription with it. We derive the peer SSRC from its JID and dropped anything else
  ("inactive participant SSRC"). Now, in a direct call, an audio packet on an unknown SSRC is
  probed once under the peer's keys (`adoptDirectPeerAudio`); if the WARP tag verifies it is
  the peer, the receiver moves to that SSRC, `onAdoptSSRC` stores it on the call
  (`peerAudioSSRC`) and the pool re-registers with it. Once per peer receiver, reset by a
  rekey; at most 8 unknown SSRCs are probed. Stricter than AstraCalls, which adopts without
  authenticating. Diag `peer_ssrc_adopted`.

```go
// callmanager_media.go — handleAudioRelayData
ssrc := media.RTPSsrc(data)
if ssrc == m.selfSsrc { return }
if !m.actualPeerSet {
    m.actualPeerSet = true
    if !containsSsrc(m.peerSsrcs, ssrc) {
        m.peerSsrcs = []uint32{ssrc}
        m.relay.SetSubscriptionSsrc(ssrc)
        go m.relay.ResendSubscriptions()
    }
}
```

## Caller RTP only after the accept (v0.0.29)

AstraCalls connects its relays at the offer ack but `startMediaSendLoopLocked` runs only on
`TransitionMediaConnected`, which needs the call in `Connecting`, i.e. after the remote accept
(`callmanager_relay.go#L29-L40`, `callstate.go#L147-L181`). We started the send loop at
relay connect and pushed silence RTP through the whole ringing phase, so the relay saw a
caller stream with nobody on the other side. On the pool as the caller the send loop now
waits for `callAccepted` (diag `send_loop_released`); the legs, registration and keepalive
still start at the ack. Inbound calls and the legacy transport are unchanged.

## First live trace of the pool (v0.0.29) and what it changed (v0.0.30)

Inbound call (voice both ways): legs gru1c02 and poa1c01 open, registration with the derived
peer SSRC, allocate success, the peer's RTP from +480 ms on the derived SSRC, every frame
authenticated. Outbound call to the same phone (peer hears us, we hear nothing): legs
gru3c01 and gig4c02 open (poa1c01, first by RTT, lost the open cap), registration and
allocate success identical, accept at +2.8 s, registration re-sent, our RTP released; then
**nothing but allocate responses and pongs comes back**, two `downlink_stalled`. So keys and
SSRCs are not in question: the relay does not forward the peer's stream to us.

The one difference between the two traces on our side of the channel: on the outbound call
the relay sent us STUN binding requests inside the data channel and we answered them with a
binding success (three `binding_request_answered`); on the inbound call none arrived. The
web client ignores every STUN message that arrives in the channel
(`callmanager_media.go#L163-L166`). From v0.0.30 the pool does too (diag
`binding_request_ignored`); the legacy transport keeps answering. The diag now also lists,
per dialled relay, `is_fna`, `c2r_rtt_ms`, token ids and the advertised port
(`pool_dial.endpoints`), and `pool_leg_capped` names a leg closed over the open cap, so the
next trace shows which relay the phone is likely on and whether we held a leg there.

## Second outbound trace (v0.0.30) and what it changed (v0.0.31)

Same picture with the in-channel bindings ignored: registration and allocate fine, accept,
our RTP out, nothing but allocate responses and pongs back. `pool_dial.endpoints` showed the
three relays with the server's RTT: poa1c01 28 ms, gig4c02 33 ms, gru2c01 45 ms, none FNA.
The legs that opened were gru2c01 (+17 ms) and gig4c02 (+252 ms); **poa1c01 opened last and
was closed by the cap of two** (`pool_leg_capped`), exactly as on the first outbound trace
(gru3c01 + gig4c02 open, poa1c01 out). On the inbound call that had voice, poa1c01 was one of
the two open legs. The nearest relay by the server's RTT is the one the phone is most likely
on, and it is the one we kept losing.

Two changes, both on the caller's side only:

- `PoolMaxOpen` is now 3: every dialled leg stays. A deviation from the web client's two,
  taken because the leg that opens slowest for us was the nearest one on every trace.
- `accepted_elsewhere` is not sent when the **primary** device answered (diag
  `accepted_elsewhere_skipped` with `reason: primary_answered`); it still goes out when a
  companion answered. Every traced call without the peer's audio was one where the primary
  answered and this terminate went to its companions; the phone kept receiving and stopped
  sending. The web client sends it in that case too, so this is an experiment, not parity:
  if voice returns, the two changes are re-enabled one at a time to see which one mattered.

## Go target

- `stun.BuildSenderSubscription`, `stun.BuildSSRCSubscriptionList`,
  `stun.BuildRelayBindingRequest`, `stun.BuildRelayAllocateWithSubscriptions` — the four
  packets, over the existing STUN encoder (0x4000 is `attrRelayToken`, 0x4024
  `attrStreamDescriptors`, 0x0016 `attrWasmRelayEndpoint`: the same attribute numbers the
  WASM allocate already used).
- `relay.Pool` (`relay/pool.go`) — `Dial` (parallel, returns on the first open leg),
  `Send` (every open leg), `Recv` (fan-in), `Resubscribe`, `Close`, open cap, per-leg
  registration schedule and keepalive. The leg dialer is injectable for tests.
- `relay/pool_webrtc.go` — the pion/webrtc leg: `relayAnswerSDP` is the SDP munging,
  `dialWebRTCLeg` opens the data channel and returns once it is open or the 20 s timeout hit.
- `engine_relay_pool.go` — `relayPoolEndpoints` (one leg per relay IP, port 3478, ICE ufrag
  from `<auth_token id>` when the `<te2>` names one, else `<token id>`, RTT order),
  `relayPoolSubscriptionFor` (slot 0 both sides for audio, slots 0,1,4,2,3,5 for video,
  peer SSRCs from the current peer device), `relayPoolPackets` (registration, consent,
  ping), `dialRelayPool`.
- `runMedia` — 1:1 calls wrap the pool in the existing `relayLink`; the legacy consent
  ping, keepalive allocate+ping, redial and endpoint switch are skipped (the stall diag
  stays and triggers `Resubscribe`). A rekey to the answering device re-sends the
  subscription. Group calls and `WithLegacyRelayTransport()` keep the old path.
- `relayData.relayAuthTokens`, `relayEndpoint.hasAuthTokenID` — the `<auth_token>` list and
  whether a `<te2>` named one.
- Diag: `pool_dial`, `pool_leg_open`, `pool_leg_failed`, `pool_registration` (self/peer
  SSRCs per leg), `downlink_stalled` now carries `open_legs` and `dropped`.

## Validation

- `stun`: `TestBuildSenderSubscriptionBytes`, `TestBuildSSRCSubscriptionListEntries` (exact
  bytes), `TestBuildRelayBindingRequestShapes`, `TestBuildRelayAllocateWithSubscriptionsShape`
  (attribute sets and order).
- `relay`: `TestPoolDialsEveryEndpointUpToTheCapAndBroadcasts`,
  `TestPoolRecvFansInFromAnyLegAndClosesCleanly`, `TestPoolToleratesFailedDialsAndFailsWhenNoneOpens`,
  `TestPoolEnforcesTheOpenCap`, `TestPoolResubscribeRepeatsRegistrationOnOpenLegs`,
  `TestRelayAnswerSDPCarriesTheRelayCredentialsAndCandidate`.
- engine: `TestRelayPoolEndpointsFollowTheWebClient`,
  `TestRelayPoolSubscriptionFollowsThePeerDeviceAndVideo`, `TestRelayPoolRegistrationPackets`.
- `TestParticipantReceiveRegistryAdoptsPeerAudioOnAnotherSSRC` (adopts an authenticated
  stranger SSRC once, drops a foreign key), `TestOutgoingAcceptResubscribesTheRelayPoolEvenWithoutARekey`,
  `TestRelayPoolSubscriptionUsesTheLearntPeerAudioSSRC`.
- Live, v0.0.27: inbound bidirectional; outbound the peer hears us and we hear nothing. The
  v0.0.28 behaviors above target that. Decisive trace: `pool_registration` after the accept
  and either `rtp in` on the derived SSRC or `peer_ssrc_adopted`.

## Deviations

- pion/webrtc v4.2.29 / pion/ice v4.4.10 (AstraCalls pins v4.2.15 / v4.2.7; those need an
  older pion/transport than our dtls/sctp accept).
- Astra's `Dial` returns after every connect attempt was *started*; ours returns when the
  first leg is open, so media starts on a live leg.
