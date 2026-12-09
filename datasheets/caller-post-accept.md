# Caller stanzas after the peer accept (transport, accepted_elsewhere, mute_v2)

**Status:** implemented; v0.0.23 destination filter awaiting the consumer retest (iPhone with WhatsApp Web, Android with a companion)

**Reference pinned at:**

- AstraCalls `b13ea9367d71c3737405cb50f5e839cf668f1b74`
  (`internal/voip/call/callmanager_signaling.go#L145-L187` accept handler,
  `internal/voip/signaling/signaling_build.go#L171-L182` terminate builder,
  `#L279-L291` mute_v2 builder)
- whatsapp-rust HEAD has `BuildTransport` as an unwired builder: the reference sends
  nothing on the caller side after the accept

## Observed facts (consumer A/B, 2026-12-09)

- The same mute numbers were paired into AstraCalls v1.1.8 and called the same peers 20-30 s
  apart. 4/4 pairs: meowcaller v0.0.19 received no RTP; AstraCalls received 149-359 RTP
  packets with `srtp_errors=0` and audible voice. Same account, network and peer; the only
  variable was the originating client.
- At the instant of the peer's `<accept>`, AstraCalls sends three stanzas in the same
  millisecond, in this order:

```xml
<call to="peer@lid"><terminate reason="accepted_elsewhere">
  <destination><to jid="peer:25@lid"/><to jid="peer:28@lid"/></destination>
</terminate></call>
<call to="peer:device@lid"><transport transport-message-type="1" p2p-cand-round="1">
  <net medium="2" protocol="0"/>
</transport></call>
<call to="peer:device@lid"><mute_v2 mute-state="0"/></call>
```

- The transport is the operational signal: it tells the server the caller stays on the
  relay (round 1, UDP, no p2p candidates). Without it the server never forwarded the peer's
  downlink to meowcaller.

## Reference source (AstraCalls, callmanager_signaling.go)

```go
firstAccept := m.acceptedByJid == ""
m.acceptedByJid = peerJid.String()
// Só no PRIMEIRO accept fazemos o fan-out do "accepted_elsewhere" para os
// demais devices do destino (os que não atenderam) pararem de tocar.
var siblings []types.JID
if firstAccept {
    for _, dev := range m.calleeDevices {
        if dev.String() != peerJid.String() {
            siblings = append(siblings, dev)
        }
    }
}
basePeer := call.PeerJid
...
if len(siblings) > 0 {
    elsewhere := signaling.BuildTerminateElsewhereStanza(wanode.MustJID(basePeer), callID, creator, siblings)
    _ = m.sock.SendNode(ctx, elsewhere)
}
transport := waBinary.Node{
    Tag:   "call",
    Attrs: waBinary.Attrs{"to": peerJid, "id": signaling.GenerateCallStanzaID()},
    Content: []waBinary.Node{{
        Tag: "transport",
        Attrs: waBinary.Attrs{
            "call-id": callID, "call-creator": creator,
            "transport-message-type": "1", "p2p-cand-round": "1",
        },
        Content: []waBinary.Node{{Tag: "net", Attrs: waBinary.Attrs{"medium": "2", "protocol": "0"}}},
    }},
}
_ = m.sock.SendNode(ctx, transport)
_ = m.sock.SendNode(ctx, signaling.BuildMuteV2Stanza(peerJid, callID, creator, 0))
```

`calleeDevices` is the device list the offer was addressed to; `basePeer` is the peer's
bare user JID.

## Go target

- `engineCall.peerDevices` — the offer's device list, kept from `engine.call`.
- `engineCall.callerSignaled` — set on the first 1:1 peer accept; later accepts (a retry
  from the same device, or another device) send nothing more.
- `engine.sendCallerPostAccept(*callerPostAccept)` — called from `onAccept` right after
  `markPeerAccepted`, before media starts. Sends, in order: `<terminate
  reason="accepted_elsewhere">` to the bare peer with a `<destination>` of the offer devices
  other than the accepting one (skipped when there are none), `<transport
  transport-message-type="1" p2p-cand-round="1"><net medium="2" protocol="0"/>` to the
  accepting device, and `<mute_v2 mute-state="0">` to the accepting device.
- `engine.sendCallerStanza` — gives each stanza its id, records the kind for error-ack
  attribution (`terminate`/`transport`/`mute_v2` are not essential: an error ack is logged,
  the call goes on) and transmits it.
- Diag: `caller_transport_sent` right after `peer_accept`.

## Validation

- `TestOutgoingAcceptSendsCallerTransportMuteAndAcceptedElsewhere` — three devices, device
  25 accepts: terminate to the bare peer naming devices 0 and 28, transport with type 1 /
  round 1 / net medium 2 protocol 0 and no `<te>`, mute_v2 state 0, all to the accepting
  device and all tracked for error acks.
- `TestOutgoingAcceptCallerStanzasGoOutOnce` — a second accept sends nothing.
- `TestOutgoingAcceptSingleDeviceSkipsAcceptedElsewhere` — one device: transport and
  mute_v2 only.

## The accepted_elsewhere destination filter (v0.0.23)

The consumer's A/B on the same number and build: with WhatsApp Web connected on the
receiving iPhone the call is mute, without it voice is fine, reconnect and it is mute again
(5/5). On an Android receiver with a companion, 9/9 calls dropped 0.43-0.54 s after the
accept, and the companion's logs show the `accepted_elsewhere` terminate reaching the device
that accepted. AstraCalls logs `accepted_elsewhere sent to non-answering devices` and never
lists the accepting one.

The v0.0.20 filter compared the offer's device JIDs (`@lid`) with the accept's `from` by struct
equality. A `from` in phone form (`@s.whatsapp.net`), or with a differing agent/integrator
field, matched nothing, so every device, the accepting one included, got the terminate.

Now (`nonAnsweringDevices`, `resolvePeerDeviceLID`):

- a phone-form `from` is first mapped to its LID through the session's LID store, keeping the
  device number;
- two JIDs are the same device when **user and device number** match; the server is not
  compared; a bare `peer@lid` is device 0;
- the terminate goes out only when the accepting device was found in the offer's device list
  and at least one other device remains. Accepting device empty, unmapped or not in the list:
  **no terminate**. Zero is better than wrong: the other devices stop ringing on the server's
  own timeout or on the call's final terminate.

Diag: `accepted_elsewhere_sent` (`accepting_device`, `non_answering`; the accepting device
must never appear in `non_answering`), `accepted_elsewhere_skipped` (`reason`:
`accepting_device_unknown` or `single_device`).

Validation: `TestAcceptedElsewhereSkippedWhenAcceptingDeviceIsUnresolvedPhoneJID`,
`TestAcceptedElsewhereSkippedWhenAcceptingDeviceNotInOfferList`,
`TestAcceptedElsewhereFromPrimaryDeviceExcludesOnlyThePrimary`,
`TestNonAnsweringDevicesMatchesByUserAndDeviceAcrossServers`, plus the v0.0.20 tests.

## Accept receipt, caller preaccept and the offer shape (v0.0.21, re-applied v0.0.25)

- **Accept receipt.** After the mute_v2 the caller answers the accept stanza itself with
  `<receipt to="peer:device@lid" id="<accept stanza id>" from="<our LID>"><accept call-id
  call-creator/></receipt>` (`signaling.BuildAcceptReceipt`). The CallAccept event drops the
  `<call>` id, so `onCallRaw` records it on the outgoing call (`peerAcceptID`) before
  whatsmeow dispatches the event; no id, no receipt. Diag `accept_receipt_sent`.
  Source: `callmanager_signaling.go#L188-L195`, `signaling_build.go#L293-L302`.
- **Caller preaccept.** On the offer ack that carries the relay block, the caller sends its
  own `<preaccept>` to the peer once (`sendCallerPreaccept`, reusing the callee builder: audio
  16000, encopt keygen 2, capability). Diag `caller_preaccept_sent`.
  Source: `callmanager_signaling.go#L277-L289` (`sendPreaccept := isInitiator && …`).
- **Offer token.** None. The working client's `GetTCToken` returns nothing
  (`internal/wa/socket.go#L94-L96`), so its offer carries neither `<privacy>` nor `<tctoken>`.
  The v0.0.21 build sent our stored privacy token as `<tctoken>` and never rang on the peer;
  the server most likely validated it and dropped the offer. The engine now passes no token;
  `BuildOffer` keeps `OfferParams.PrivacyToken` (emitted as `<tctoken>`) for a caller that
  has a real one. zapo sends the stored token as `<privacy>`, which the server ignores.
- **Offer destination.** Always `<destination>` with one `<to>` per device, also for a single
  device; the inline `<enc>` form is recorded by the working client as a regression
  (`signaling_build.go#L82-L89`).
- **Peer LID.** Resolved by the server (`GetUserInfo`) first; the local PN→LID map is the
  fallback. A stale map pointing at a LID with no devices made offers that never rang
  (`internal/wa/socket.go#L98-L125`).

Validation: `TestOfferAckSendsCallerPreacceptOnce`, `TestOfferAckDoesNotPreacceptAnInboundCall`,
`TestOutgoingAcceptReceiptAnswersTheAcceptStanza`, `TestOutgoingAcceptWithoutRawStanzaSendsNoReceipt`,
`TestOfferChildOrderIsLoadBearing` (single device inside `<destination>`).

## v0.0.31: no accepted_elsewhere when the primary answers

When the accept comes from the primary device (device 0), the caller sends no
`accepted_elsewhere` at all, even with companions paired (diag `accepted_elsewhere_skipped`,
`reason: primary_answered`). When a companion answers it still goes out to the other devices.
The web client sends it in both cases; this is the experiment described in
`datasheets/relay-pool.md`, taken on two outbound traces where the phone kept receiving our
audio and stopped sending its own right after the accept. Validation:
`TestAcceptedElsewhereSkippedWhenThePrimaryAnswers`.

## Deviations from the reference

- AstraCalls re-sends transport and mute_v2 on an accept retry from the same device;
  meowcaller sends the set once per call.
