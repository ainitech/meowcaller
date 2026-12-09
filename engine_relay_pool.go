package meowcaller

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"sort"

	"github.com/purpshell/meowcaller/relay"
	"github.com/purpshell/meowcaller/rtp"
	"github.com/purpshell/meowcaller/stun"
	"github.com/rs/zerolog"
)

// relayPoolPort is the relay port the web client dials, whatever the <te2> advertises.
const relayPoolPort = 3478

// relayPoolSlots are the stream slots a video call subscribes for both sides; an audio call
// subscribes slot 0 only. They are the first six of rtp.WasmRelayStreamSlotWords.
var relayPoolSlots = []uint32{0, 1, 4, 2, 3, 5}

// relayPoolEndpoints turns the relay block into the legs to dial: one per distinct relay
// address, port 3478, ICE ufrag = the leg's auth token (else its token) in base64, pwd =
// the relay key, nearest relay first by the server-measured RTT.
func relayPoolEndpoints(rd *relayData) ([]relay.LegEndpoint, []*relayEndpoint) {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/callmanager_relay.go#L42-L68
	type candidate struct {
		leg relay.LegEndpoint
		ep  *relayEndpoint
	}
	seen := map[string]bool{}
	var out []candidate
	for i := range rd.endpoints {
		ep := &rd.endpoints[i]
		if len(ep.addresses) == 0 || len(rd.relayKeyASCII) == 0 {
			continue
		}
		if int(ep.tokenID) >= len(rd.relayTokens) || rd.relayTokens[ep.tokenID] == nil {
			continue
		}
		ip := ep.addresses[0].ipv4
		if seen[ip] {
			continue
		}
		seen[ip] = true
		ufrag := base64.StdEncoding.EncodeToString(rd.relayTokens[ep.tokenID])
		id := fmt.Sprintf("%s:%d", ip, relayPoolPort)
		if ep.hasAuthTokenID && int(ep.authTokenID) < len(rd.relayAuthTokens) && rd.relayAuthTokens[ep.authTokenID] != nil {
			ufrag = base64.StdEncoding.EncodeToString(rd.relayAuthTokens[ep.authTokenID])
			id = fmt.Sprintf("%s#%d", id, ep.authTokenID)
		}
		name := ep.relayName
		if name == "" {
			name = ip
		}
		out = append(out, candidate{
			leg: relay.LegEndpoint{ID: id, Name: name, IP: ip, Port: relayPoolPort, ICEUfrag: ufrag, ICEPwd: string(rd.relayKeyASCII)},
			ep:  ep,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := out[i].ep.c2rRTTMs, out[j].ep.c2rRTTMs
		switch {
		case ri == 0 && rj == 0:
			return false
		case ri == 0:
			return false
		case rj == 0:
			return true
		default:
			return ri < rj
		}
	})
	legs := make([]relay.LegEndpoint, 0, len(out))
	eps := make([]*relayEndpoint, 0, len(out))
	for _, c := range out {
		legs = append(legs, c.leg)
		eps = append(eps, c.ep)
	}
	return legs, eps
}

// relayPoolSubscription is what a leg's registration subscribes: our SSRCs and the peer's,
// slot 0 for audio, six slots for a video call.
type relayPoolSubscription struct {
	selfSsrcs []uint32
	peerSsrcs []uint32
}

// relayPoolSubscriptionFor derives the subscription for the current peer device of the
// call; it is recomputed on every registration so a rekey to the answering device is
// followed by a new subscription.
func (e *engine) relayPoolSubscriptionFor(callID string, audioSsrc uint32, streamSsrcs [9]uint32, log zerolog.Logger) relayPoolSubscription {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/video/pipeline.go#L102-L114
	e.mu.Lock()
	var peerLID string
	var learntAudio uint32
	video := false
	if m := e.calls[callID]; m != nil {
		peerLID = m.peerLID
		video = m.localVideo || m.remoteVideo
		learntAudio = m.peerAudioSSRC
	}
	e.mu.Unlock()
	sub := relayPoolSubscription{selfSsrcs: []uint32{audioSsrc}}
	if video {
		sub.selfSsrcs = append([]uint32(nil), streamSsrcs[:len(relayPoolSlots)]...)
	}
	if peerLID == "" {
		return sub
	}
	peerID := rtp.FormatE2ESrtpParticipantID(peerLID)
	slots := []uint32{0}
	if video {
		slots = relayPoolSlots
	}
	for _, slot := range slots {
		ssrc, err := rtp.DeriveWasmParticipantSsrc(callID, peerID, slot, log)
		if err != nil {
			log.Warn().Err(err).Str("call_id", callID).Uint32("slot", slot).Msg("relay pool: peer SSRC derivation failed")
			continue
		}
		if slot == 0 && learntAudio != 0 {
			ssrc = learntAudio
		}
		sub.peerSsrcs = append(sub.peerSsrcs, ssrc)
	}
	return sub
}

// dialRelayPool opens the web client's relay legs for a 1:1 call. Each leg registers with
// authenticated bindings that subscribe to the peer's audio SSRC and an allocate listing
// our SSRCs and the peer's; the pool keeps every leg alive and media goes out on all.
//
// NOT VALIDATED: live-relay only.
func (e *engine) dialRelayPool(ctx context.Context, callID string, rd *relayData, audioSsrc uint32, streamSsrcs [9]uint32, log zerolog.Logger) (*relay.Pool, error) {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L311-L385
	legs, eps := relayPoolEndpoints(rd)
	if len(legs) == 0 {
		return nil, fmt.Errorf("relay has no usable endpoint for the pool")
	}
	byID := make(map[string]*relayEndpoint, len(eps))
	for i, leg := range legs {
		byID[leg.ID] = eps[i]
	}
	names := make([]string, 0, len(legs))
	detail := make([]map[string]any, 0, len(legs))
	for i, leg := range legs {
		names = append(names, leg.Name)
		detail = append(detail, map[string]any{
			"relay_name": leg.Name, "ip": leg.IP, "is_fna": eps[i].isFNA, "c2r_rtt_ms": eps[i].c2rRTTMs,
			"token_id": eps[i].tokenID, "auth_token_id": eps[i].authTokenID, "has_auth_token": eps[i].hasAuthTokenID,
			"advertised_port": eps[i].addresses[0].port,
		})
	}
	e.c.diag.Emit("relay", map[string]any{"event": "pool_dial", "call_id": callID, "relays": names, "port": relayPoolPort, "endpoints": detail})

	registration, consent, ping := e.relayPoolPackets(callID, rd, byID, audioSsrc, streamSsrcs, log)
	pool := relay.NewPool(relay.PoolConfig{
		Endpoints:    legs,
		Registration: registration,
		Consent:      consent,
		Ping:         ping,
		OnLegOpen: func(leg relay.LegEndpoint) {
			log.Info().Str("call_id", callID).Str("relay_name", leg.Name).Str("relay_addr", leg.IP).Msg("relay pool leg open")
			e.c.diag.Emit("relay", map[string]any{"event": "pool_leg_open", "call_id": callID, "relay_name": leg.Name, "relay_addr": leg.IP, "port": leg.Port})
		},
		OnLegFailed: func(leg relay.LegEndpoint, err error) {
			e.c.diag.Emit("relay", map[string]any{"event": "pool_leg_failed", "call_id": callID, "relay_name": leg.Name, "error": err.Error()})
		},
		OnLegCapped: func(leg relay.LegEndpoint) {
			e.c.diag.Emit("relay", map[string]any{"event": "pool_leg_capped", "call_id": callID, "relay_name": leg.Name, "relay_addr": leg.IP})
		},
	}, relay.WithLogger(log))
	if err := pool.Dial(ctx); err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("relay pool: %w", err)
	}
	log.Info().Str("call_id", callID).Int("open_legs", pool.OpenCount()).Int("dialed", len(legs)).Msg("relay pool open")
	return pool, nil
}

// relayPoolPackets builds the packets a leg sends: the registration (authenticated
// bindings subscribing to the peer's audio SSRC, one under the auth token and one under
// the token when they differ, a bare binding, then the allocate listing our SSRCs and the
// peer's), the periodic consent bindings, and the keepalive ping.
func (e *engine) relayPoolPackets(callID string, rd *relayData, byID map[string]*relayEndpoint, audioSsrc uint32, streamSsrcs [9]uint32, log zerolog.Logger) (registration, consent func(relay.LegEndpoint, string) [][]byte, ping func() []byte) {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L311-L385
	key := append([]byte(nil), rd.relayKeyASCII...)
	newTx := func() [12]byte {
		var tx [12]byte
		_, _ = rand.Read(tx[:])
		return tx
	}
	subscribedSsrc := func(sub relayPoolSubscription) uint32 {
		if len(sub.peerSsrcs) > 0 {
			return sub.peerSsrcs[0]
		}
		return audioSsrc
	}
	bindings := func(leg relay.LegEndpoint, localUfrag string, subs []byte) [][]byte {
		var out [][]byte
		if localUfrag == "" {
			return out
		}
		out = append(out, stun.BuildRelayBindingRequest(newTx(), []byte(leg.ICEUfrag+":"+localUfrag), key, subs, true, true, log))
		ep := byID[leg.ID]
		if ep != nil && int(ep.tokenID) < len(rd.relayTokens) {
			token := base64.StdEncoding.EncodeToString(rd.relayTokens[ep.tokenID])
			if token != leg.ICEUfrag {
				out = append(out, stun.BuildRelayBindingRequest(newTx(), []byte(token+":"+localUfrag), key, subs, true, true, log))
			}
		}
		return out
	}
	registration = func(leg relay.LegEndpoint, localUfrag string) [][]byte {
		sub := e.relayPoolSubscriptionFor(callID, audioSsrc, streamSsrcs, log)
		subs := stun.BuildSenderSubscription(subscribedSsrc(sub))
		packets := bindings(leg, localUfrag, subs)
		packets = append(packets, stun.BuildRelayBindingRequest(newTx(), nil, nil, subs, false, false, log))
		ep := byID[leg.ID]
		if ep != nil && int(ep.tokenID) < len(rd.relayTokens) {
			endpointXor, ok := stun.EncodeXorRelayEndpoint(leg.IP, uint16(leg.Port), log)
			if ok {
				list := stun.BuildSSRCSubscriptionList(0, sub.selfSsrcs, 0, sub.peerSsrcs)
				packets = append(packets, stun.BuildRelayAllocateWithSubscriptions(newTx(), rd.relayTokens[ep.tokenID], list, endpointXor, key, log))
			}
		}
		e.c.diag.Emit("relay", map[string]any{
			"event": "pool_registration", "call_id": callID, "relay_name": leg.Name,
			"self_ssrcs": sub.selfSsrcs, "peer_ssrcs": sub.peerSsrcs, "packets": len(packets),
		})
		return packets
	}
	consent = func(leg relay.LegEndpoint, localUfrag string) [][]byte {
		sub := e.relayPoolSubscriptionFor(callID, audioSsrc, streamSsrcs, log)
		return bindings(leg, localUfrag, stun.BuildSenderSubscription(subscribedSsrc(sub)))
	}
	ping = func() []byte {
		p := stun.BuildWhatsappPing(newTx(), log)
		return p[:]
	}
	return registration, consent, ping
}
