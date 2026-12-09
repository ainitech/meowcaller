# Media peer election on the outgoing accept

**Status:** implemented; live-verified on v0.0.31 (audio both ways on outbound and inbound calls)

**Reference pinned at:**

- AstraCalls `b13ea9367d71c3737405cb50f5e839cf668f1b74`
  (`internal/voip/call/callmanager_signaling.go#L100-L134` HandleCallAccept: first accept wins,
  `acceptedByJid` keys the receive side; `callmanager_srtp.go#L35-L42` `rawPeer := m.acceptedByJid`)
- meowcaller upstream `1ac2787` ("select relay-advertised peer device", #17) introduced the
  behavior this replaces

## Observed facts (consumer report, 2026-12-09)

- Outbound calls are mute on an iPhone and drop 0.45 s after the accept on an Android
  **only while the receiving phone has a companion device paired** (WhatsApp Web, Desktop,
  another API). Same build, same callers, same phone, minutes apart: without the companion
  6/6 have voice; pair it again and the same numbers are mute again.
- The accept always comes from the primary as the bare JID (`peer@lid`, no device number),
  both in the consumer's logs and in the AstraCalls trace.
- The pattern predates v0.0.20, so it is not the `accepted_elsewhere` fan-out (v0.0.23 filters
  it correctly and the picture did not change).

## What meowcaller did

`preferQualifiedPeer` (from upstream #17): when the relay ack's `peer_pid` participant was a
device-qualified JID and the accept came from the bare primary, the **relay-elected device was
kept** as the media peer. With a companion paired, the ack can elect the companion
(`peer:25@lid`); the primary then answers and sends the media, but the receive pipelines stay
keyed and SSRC-mapped to `:25`, so every inbound packet fails authentication: silence for the
whole call. With a single device there is nothing else to elect, so it worked.

## Reference source (AstraCalls)

```go
// first accept wins; a later accept from another device is ignored
if accepted := m.acceptedByJid; accepted != "" && accepted != peerJid.String() {
    m.log.Info("accept from another device ignored", ...)
    return
}
...
m.acceptedByJid = peerJid.String()
if m.peerSsrcs == nil || !m.actualPeerSet {
    peerDeviceJid := ensureDeviceJid(peerJid.String())
    m.peerSsrcs = []uint32{media.GenerateSecureSsrc(call.CallID, peerDeviceJid, 0)}
}
m.initSrtpKeysLocked()   // rawPeer := m.acceptedByJid
```

## Go target

- `onAccept` (1:1 outgoing): the accepting device (`ev.From`) becomes the media peer whatever
  the relay ack elected; a bare `peer@lid` is device 0. `engineCall.peerAccepted` is set on the
  first accept; a later accept from another device does not move the keys.
- `onRelay`: the `peer_pid` election only applies while no device has accepted; a relay block
  arriving after the accept (transport, relaylatency) cannot re-elect.
- `preferQualifiedPeer` removed.
- Diag `accept_peer_election`: `accept_from`, `relay_elected`, `media_peer`, `rekey`. On a
  formerly mute call `relay_elected` is expected to be the companion and `media_peer` the
  primary.

## Validation

- `TestBareAcceptOverridesRelayElectedPeerDevice` — relay elects `:7`, the bare primary
  accepts: media rekeyed to the primary; a later relay block changes nothing.
- `TestSecondAcceptFromAnotherDeviceDoesNotMoveMediaPeer`.
- `TestOutgoingAcceptRekeysToAnsweringDevice`, `TestRelayRekeysToElectedPeerDevice` (pre-accept
  election still works).
