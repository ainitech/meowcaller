# Relay downlink watchdog (1:1)

**Status:** implemented; unit-tested; live retest pending

**Reference pinned at:**

- zapo `bceb268c846763a2cd0b494da830a54aacdc3818`
  (`packages/voip-media/src/relay/WaRelayDownlinkWatchdog.ts#L42-L67`,
  `packages/voip-media/src/relay/WaSctpRelay.ts#L620-L655`)
- driving change: zapo `1ebadd92b7f16457625ce50cd494f00f1c215501` (PR #311), commit "redial a WebRTC leg whose downlink stalls"

## Observed facts (zapo, measured live)

- A relay leg can keep answering pings and allocates while forwarding none of the peer's
  media; one relay answered 34 keepalives and forwarded nothing. Earlier: a leg lost on one
  side left the other side sending to the old relay, and the relay does not re-point its
  downlink to a sibling leg.
- zapo's rule: on an accepted call, a leg that hears none of the peer's authenticated RTP,
  SRTCP or app data re-allocates after 5 s and is redialled 5 s later, with a doubling wait
  (5 + 5·2ⁿ s) and at most three redials per call. Peer media clears the stall; the redial
  count carries for the call. A peer in DTX still sends RTCP, so it never trips it.

## Reference source (zapo, MIT)

```ts
onSend(): void {
    const now = this.now()
    if (this.stalledSince === null) { this.stalledSince = now; return }
    const stalledMs = Math.round(now - this.stalledSince)
    if (!this.reallocated) {
        if (stalledMs < DOWNLINK_REALLOCATE_AFTER_MS) return   // 5_000
        this.reallocated = true; this.reallocate(stalledMs); return
    }
    if (this.redials >= DOWNLINK_MAX_REDIALS) return            // 3
    const redialAfterMs = DOWNLINK_REALLOCATE_AFTER_MS + DOWNLINK_REDIAL_AFTER_MS * 2 ** this.redials
    if (stalledMs < redialAfterMs) return
    if (this.redial(stalledMs, this.redials + 1)) this.redials++
    this.stalledSince = now; this.reallocated = false
}
notePeerMedia(): void { this.stalledSince = null; this.reallocated = false }
```

## Go target

- `downlinkWatchdog.tick(now)` on every 1 Hz keepalive once `callAccepted`; `notePeerMedia`
  on each authenticated SRTCP, app-data, video and audio packet.
- `relayLink` holds the current leg; `redialRelay` dials the same endpoint, sends the
  current allocate and a ping on the new leg, then swaps it in and closes the old one.
  `Recv` blocked on the old leg continues on the new one.

## Port flip (v0.0.18)

- WhatsApp Web constants: 3478 `FAUX_WEB_CLIENT_RELAY_PORT`, 3480 `TRUE_WEB_CLIENT_RELAY_PORT`.
  On the faux port the handshake completes and the uplink is taken, but the peer's stream
  is never forwarded (zapo PR #254, `packages/voip/CHANGELOG.md`). A companion dials the
  advertised port and is redialled once on the other port when it hears nothing (zapo
  PR #305; `relay-info.ts#L88-L95` keeps `otherPort` for that).
- Go: `redialPort(advertised, attempt)` flips on odd attempts and returns to the advertised
  port on even ones; `flipRelayPort` only swaps 3478 and 3480.

## Endpoint switch (v0.0.19)

- A relay that delivers no downlink on either port is abandoned for the next endpoint of
  the `<te2>` list (`mediaRelayEndpointOrder`: FNA first on inbound, then outbound
  candidates, then any non-FNA, then the rest). The switch opens a new leg to that relay's
  advertised address, sends an allocate signed with that relay's token
  (`buildRelayAllocate`), re-points the keepalive (`groupRelayAllocateState.Replace`) and
  swaps the leg under the link; SRTP state is untouched. The watchdog resets for the new
  relay.
- Timeline per relay: stall marker 5 s, redial other port 10 s, marker 15 s, redial
  advertised port 25 s, marker 30 s, switch 35 s. Exhausted list: terminate with
  `downlink_timeout_all_relays`.
- Not in zapo, which follows the peer across legs of the same relay set; this extends it
  for accounts whose first relay forwards nothing on either port.

## Deviations

- "Re-allocate" is a log and diag marker only: meowcaller's keepalive already re-sends the
  allocate every second on the current leg.
- One leg per call, so the redial replaces it rather than electing among siblings; the
  redial counts as attempted even when the dial fails (zapo counts only successful ones).
- Group calls are left out; their relay follows the `group_update` path.
