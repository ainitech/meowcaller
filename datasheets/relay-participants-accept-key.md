# Relay participants (self/peer device) and the accept's echoed callKey

**Status:** implemented; v0.0.21 build (with the since-reverted tctoken/caller-preaccept items) did not ring; live retest of v0.0.22 pending (0120, 4152, 9973, 8998)

**Reference pinned at:**

- AstraCalls `b13ea9367d71c3737405cb50f5e839cf668f1b74`
  (`internal/voip/call/callmanager_signaling.go#L120-L128` accept enc rekey, `#L232-L291`
  offer ack participants; `internal/voip/call/helpers.go#L20-L46` `ensureDeviceJid`,
  `findOurDevice`, `firstPeerDevice`; `internal/voip/call/callmanager_srtp.go#L23-L97`
  send key from our key, receive key from the peer's)
- whatsapp-rust `41095d4e6ba4610e054e9ede3af1d5e88a83faee` `wacore/src/voip/mod.rs#L44-L58`
  (participant id: a bare `@lid` gets `:0`) — unchanged, already ported in `util/participant.go`

## Premises checked against the code (v0.0.20)

- "SSRC/SRTP derive from the bare LID": not the case. Our participant id is
  `Store.GetLID()` with its device suffix; a bare peer LID becomes `peer:0@lid` (the primary),
  the relay ack's `peer_pid` participant replaces it, and the accepting device replaces it
  again on `<accept>` (`RekeyFallback`). That is the same end state AstraCalls reaches with
  `ensureDeviceJid` + `acceptedByJid`.
- What was missing: with no `peer_pid` on the relay block, the `<participants>` were ignored,
  and our own device was never read from them. AstraCalls uses the participants list for both
  (`findOurDevice`, `firstPeerDevice`).
- The accept's `<enc>` was never decrypted. AstraCalls decrypts it and, when the echoed key
  differs from the offered one, re-derives the **receive** SRTP keys from the peer's copy while
  the send side keeps ours.

## Reference source (AstraCalls)

```go
// helpers.go
func ensureDeviceJid(jid string) string { ... return strings.Replace(jid, "@", ":0@", 1) }
func findOurDevice(participants []string, ourBase, fallback string) string {
    for _, jid := range participants {
        if wanode.CleanJID(jid) == ourBase && strings.Contains(jid, ":") { return jid }
    }
    return fallback
}
func firstPeerDevice(participants []string, ourBase string) string {
    for _, jid := range participants {
        if wanode.CleanJID(jid) != ourBase { return jid }
    }
    return ""
}

// callmanager_signaling.go, HandleCallAck
ourDeviceJid := ensureDeviceJid(findOurDevice(parsed.ParticipantJids, ourBase, m.ownCredJid()))
newSelf := media.GenerateSecureSsrc(call.CallID, ourDeviceJid, 0)
if peer := firstPeerDevice(parsed.ParticipantJids, ourBase); peer != "" {
    m.peerSsrcs = []uint32{media.GenerateSecureSsrc(call.CallID, ensureDeviceJid(peer), 0)}
}

// callmanager_signaling.go, HandleCallAccept
if signaling.NeedsDecryption(info.Tag) {
    if peerKey, err := signaling.DecryptCallKeyInNode(ctx, m.sock, info.InnerNode, peerJid); err == nil && peerKey != nil {
        if call.EncryptionKey != nil && !equalBytes(call.EncryptionKey, peerKey) {
            m.reinitSrtpLocked(peerKey, peerJid)
        }
    }
}

// callmanager_srtp.go
sendKM, err1 := media.DerivePerJidSrtpKey(call.EncryptionKey, ourDeviceJid)
recvKM, err2 := media.DerivePerJidSrtpKey(peerKey, peerJid.String())
```

## Go target

- `relayData.participants` / `relayData.selfJID` — every `<participant jid>` in server order
  and the one marked `self_pid`, next to the existing `peer_pid` pick.
- `relayParticipantDevices(rd, selfLID)` — pid marks win. Our device comes **only** from the
  `self_pid` mark (v0.0.22 guard: a participant of our own user without that mark may be
  another of our devices, and adopting it would derive every SSRC and key from the wrong
  identity). The peer falls back to the first participant of another user only once we found
  ourselves in the list, by `self_pid` or by our exact LID; a list we do not understand changes
  nothing, and a relay block without participants is the v0.0.20 path. `peer_pid` alone keeps
  working as in v0.0.20.
- `onRelay` — adopts the announced self device before media starts (never after: our SSRCs
  are on the wire), rekeys to the peer device as before, and emits diag `relay_participants`
  (list, `participant_count`, pid picks, chosen self/peer; count 0 = relay block without
  participants) so a trace shows what the server announced, and `relay_peer_rekey` when the
  peer device changed and the receive side was rekeyed.
- `engineCall.peerCallKey` — the accept's echoed callKey when it differs from ours.
- `engine.acceptedCallKey(ev)` — decrypts the accept's `<enc>` from the accepting device
  (`decryptCallKeyEnc`, shared with the offer path); `engine.decryptCallKey` is the test hook.
- `onAccept` — a differing key is stored once, logged (warn) with diag
  `accept_callkey_differs`, and the receive side is rekeyed through `rekeyPeer` even when the
  device did not change; a retransmitted accept with the same key is a no-op.
- `participantReceiveRegistry.RekeyFallbackWithKey(peerLID, callKey)` — replaces the
  direct-call registry callKey (audio, video, app-data and SRTCP receive pipelines are rebuilt
  from it); `RekeyFallback` delegates with nil. The send pipelines keep the offered key.
- `runMedia` — the rekey closure reads `peerCallKey`; at media start a stored peer key
  triggers the rekey even if the peer device is unchanged.

## Validation

- `TestRelayParticipantsPickPeerDeviceWithoutPeerPid` — no `peer_pid`: the first foreign
  participant is the peer; our self stays.
- `TestRelayParticipantsAdoptAnnouncedSelfDeviceBeforeMedia` — pid-marked self/peer adopted;
  a later relay block after media started does not move self.
- `TestRelayParticipantsIgnoreOurSiblingDeviceWithoutSelfPid` — our user listed only as another
  device, no pid marks: self and peer unchanged, no rekey.
- `TestRelayParticipantsKeepPeerPidWithoutAnySelf` — `peer_pid` alone still elects the peer.
- `TestOutgoingAcceptWithDifferentEchoedCallKeyRekeysReceive` — echoed key stored apart from
  ours, one rekey to the accepting device, retransmit is a no-op.
- `TestOutgoingAcceptWithSameEchoedCallKeyDoesNotRekey`.
- `TestParticipantReceiveRegistryRekeyFallbackWithPeerCallKey` — peer SRTCP authenticates
  under the echoed key and no longer under the offered one.
