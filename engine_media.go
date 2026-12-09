package meowcaller

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/purpshell/meowcaller/diag"
	"github.com/purpshell/meowcaller/mlow"
	"github.com/purpshell/meowcaller/relay"
	"github.com/purpshell/meowcaller/rtp"
	"github.com/purpshell/meowcaller/srtp"
	"github.com/purpshell/meowcaller/stun"
	"github.com/rs/zerolog"
)

// The live-relay media loop: connect+allocate to the elected relay, then run the
// per-frame send/recv loop. Outbound pulls frames from the Call's Player (silence when
// idle), encodes via MLow + ProtectAudio, and sends to the relay; inbound classifies
// relay packets, unprotects+decodes RTP, and writes to the Call's sink.

const (
	groupRegistryInstallMaxAttempts = 32
	groupRegistryInstallBackoff     = 5 * time.Millisecond
	videoPLIInterval                = 300 * time.Millisecond
)

type videoReceiveState struct {
	assembler   rtp.H264AccessUnitAssembler
	orientation int
}

// maybeStartMedia launches the media loop for callID once both the callKey and the relay
// endpoint are known. It is idempotent — the loop starts exactly once per call.
func (e *engine) maybeStartMedia(callID string) {
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil || m.started {
		e.mu.Unlock()
		return
	}
	if m.group && (!m.hasGroupEpoch || len(m.groupRawEpoch) != 32 ||
		m.groupUpdate == nil || m.groupUpdate.Relay == nil) {
		e.c.log.Debug().
			Str("call_id", callID).
			Bool("has_group_epoch", m.hasGroupEpoch).
			Int("group_epoch_bytes", len(m.groupRawEpoch)).
			Bool("has_group_update", m.groupUpdate != nil).
			Bool("has_group_relay", m.groupUpdate != nil && m.groupUpdate.Relay != nil).
			Msg("group media prerequisites incomplete")
		e.mu.Unlock()
		return
	}
	if !m.group && m.relay == nil {
		e.mu.Unlock()
		return
	}
	if !m.group && len(m.callKey) == 0 {
		e.mu.Unlock()
		return
	}
	rd := m.relay
	if m.group {
		groupRelay, err := groupRelayData(*m.groupUpdate, m.direction == CallDirectionIncoming)
		if err != nil {
			e.mu.Unlock()
			e.c.log.Debug().Err(err).Str("call_id", callID).Msg("group media is waiting for an authoritative relay")
			return
		}
		rd = groupRelay
	}
	if rd == nil {
		e.mu.Unlock()
		return
	}
	m.started = true
	mctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	call := m.call
	var callKey []byte
	if m.group {
		callKey = append([]byte(nil), m.groupRawEpoch...)
	} else {
		callKey = append([]byte(nil), m.callKey...)
	}
	selfLID, peerLID := m.selfLID, m.peerLID
	inbound := m.direction == CallDirectionIncoming
	e.mu.Unlock()

	if call != nil {
		call.setPhase(CallPhaseConnecting)
	}
	e.c.log.Info().Str("call_id", callID).Msg("starting media")
	go func() {
		defer clear(callKey)
		if err := e.runMedia(mctx, callID, call, callKey, selfLID, peerLID, rd, inbound); err != nil {
			e.c.log.Warn().Err(err).Str("call_id", callID).Msg("media ended")
		}
	}()
}

// dialRelayChannel opens the relay DataChannel, bounded by the DTLS handshake timeout.
func dialRelayChannel(ctx context.Context, addr *net.UDPAddr, log zerolog.Logger) (*relay.RelayMediaChannel, error) {
	type result struct {
		ch  *relay.RelayMediaChannel
		err error
	}
	done := make(chan result, 1)
	go func() {
		ch, err := relay.ConnectRelayMedia(addr, relay.WithLogger(log))
		done <- result{ch, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return nil, fmt.Errorf("relay connect: %w", r.err)
		}
		return r.ch, nil
	case <-time.After(12 * time.Second):
		return nil, fmt.Errorf("relay connect timed out (DTLS didn't complete)")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// connectAndAllocate opens the relay DataChannel and sends the STUN allocate, returning
// the channel and the allocate bytes (re-sent by the keepalive).
//
// NOT VALIDATED: live-relay only.
func (e *engine) connectAndAllocate(ctx context.Context, rd *relayData, streamSsrcs [9]uint32, inbound bool) (*relay.RelayMediaChannel, []byte, error) {
	log := e.c.log
	ep := getMediaRelayEndpoint(rd, inbound)
	if ep == nil || len(ep.addresses) == 0 {
		return nil, nil, fmt.Errorf("relay has no usable endpoint")
	}
	addr := &net.UDPAddr{IP: net.ParseIP(ep.addresses[0].ipv4), Port: int(ep.addresses[0].port)}
	log.Info().Str("relay_name", ep.relayName).Str("addr", addr.String()).Msg("connecting media transport to relay")
	e.c.diag.Emit("relay", map[string]any{
		"event": "endpoint", "relay_name": ep.relayName, "relay_addr": addr.String(),
		"ipv4": ep.addresses[0].ipv4, "port": ep.addresses[0].port, "token_id": ep.tokenID,
	})

	ch, err := dialRelayChannel(ctx, addr, log)
	if err != nil {
		return nil, nil, err
	}
	log.Info().Str("relay_name", ep.relayName).Msg("relay DataChannel open")

	allocate, tx, err := e.buildRelayAllocate(rd, ep, streamSsrcs, log)
	if err != nil {
		ch.Close()
		return nil, nil, err
	}
	if _, err := ch.Send(allocate); err != nil {
		ch.Close()
		return nil, nil, fmt.Errorf("allocate send: %w", err)
	}
	log.Info().Int("bytes", len(allocate)).Msg("sent STUN allocate")
	e.c.diag.Emit("stun", map[string]any{
		"event": "allocate_sent", "bytes": len(allocate),
		"tx_id_hex":    hex.EncodeToString(tx[:]),
		"stream_ssrcs": streamSsrcs,
	})
	return ch, allocate, nil
}

// buildRelayAllocate builds the STUN allocate for ep: its token, the XOR of its advertised
// address, our stream SSRCs and the relay key.
func (e *engine) buildRelayAllocate(rd *relayData, ep *relayEndpoint, streamSsrcs [9]uint32, log zerolog.Logger) ([]byte, [12]byte, error) {
	var tx [12]byte
	if int(ep.tokenID) >= len(rd.relayTokens) || rd.relayTokens[ep.tokenID] == nil {
		return nil, tx, fmt.Errorf("no relay token #%d", ep.tokenID)
	}
	if len(rd.relayKeyASCII) == 0 {
		return nil, tx, fmt.Errorf("relay has no <key>")
	}
	e.c.diag.Emit("relay", map[string]any{
		"event": "keying", "relay_name": ep.relayName, "token_id": ep.tokenID, "token_count": len(rd.relayTokens),
		"relay_key_bytes": len(rd.relayKeyASCII),
		"token_bytes":     len(rd.relayTokens[ep.tokenID]),
	})
	endpointXor, ok := stun.EncodeXorRelayEndpoint(ep.addresses[0].ipv4, ep.addresses[0].port, log)
	if !ok {
		return nil, tx, fmt.Errorf("bad endpoint XOR")
	}
	_, _ = rand.Read(tx[:])
	return stun.BuildWasmStunAllocateRequestWithStreamSsrcs(tx, rd.relayTokens[ep.tokenID], endpointXor, streamSsrcs, rd.relayKeyASCII, log), tx, nil
}

// callAccepted reports whether the peer is on the call: the caller's accept arrived, or on
// an inbound call the caller's first <mute_v2>, which is what triggers our accept.
func (e *engine) callAccepted(callID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.calls[callID]
	if m == nil || m.call == nil {
		return false
	}
	if m.direction == CallDirectionIncoming {
		return m.peerMuteSeen
	}
	m.call.mu.Lock()
	defer m.call.mu.Unlock()
	return m.call.peerAccepted
}

// WhatsApp Web names relay port 3478 FAUX_WEB_CLIENT_RELAY_PORT and 3480
// TRUE_WEB_CLIENT_RELAY_PORT: a relay reached on the faux port completes the handshake and
// takes the uplink but never forwards the peer's stream back. Which one a <te2> advertises
// depends on the account's device mix, so a stalled downlink is first retried on the other
// port of the same relay.
const (
	fauxWebClientRelayPort = 3478
	trueWebClientRelayPort = 3480
)

// flipRelayPort swaps 3478 and 3480; any other port is returned unchanged.
func flipRelayPort(port uint16) uint16 {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/702fefc/packages/voip-media/src/relay/relay-info.ts#L88-L95
	switch port {
	case fauxWebClientRelayPort:
		return trueWebClientRelayPort
	case trueWebClientRelayPort:
		return fauxWebClientRelayPort
	default:
		return port
	}
}

// redialPort is the port the n-th redial of a stalled leg dials: the other port of the
// same relay first, then alternating back, so one wrong advertisement is tried both ways.
func redialPort(advertised uint16, attempt int) uint16 {
	if attempt%2 == 1 {
		return flipRelayPort(advertised)
	}
	return advertised
}

// redialRelay opens a fresh leg to the relay this call dials, on the port redialPort picks
// for this attempt, sends the current allocate and a ping on it, and swaps it under the
// link; the SRTP sessions are untouched.
func (e *engine) redialRelay(ctx context.Context, callID string, ep *relayEndpoint, link *relayLink, allocateState *groupRelayAllocateState, attempt int, log zerolog.Logger) {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/bceb268c846763a2cd0b494da830a54aacdc3818/packages/voip-media/src/relay/WaSctpRelay.ts#L638-L655
	if ep == nil || len(ep.addresses) == 0 {
		return
	}
	advertised := ep.addresses[0].port
	port := redialPort(advertised, attempt)
	addr := &net.UDPAddr{IP: net.ParseIP(ep.addresses[0].ipv4), Port: int(port)}
	log.Warn().Str("call_id", callID).Str("relay_name", ep.relayName).Int("attempt", attempt).
		Uint16("advertised_port", advertised).Uint16("port", port).Str("relay_addr", addr.String()).
		Msg("relay downlink still stalled; redialling the relay")
	e.c.diag.Emit("relay", map[string]any{
		"event": "redial", "call_id": callID, "relay_name": ep.relayName, "attempt": attempt,
		"relay_addr": addr.String(), "from_port": advertised, "to_port": port, "port_flip": port != advertised,
	})
	leg, err := dialRelayChannel(ctx, addr, log)
	if err != nil {
		log.Warn().Err(err).Str("call_id", callID).Int("attempt", attempt).Msg("relay redial failed; keeping the current leg")
		return
	}
	if err := allocateState.SendCurrent(func(packet []byte) error {
		_, sendErr := leg.Send(packet)
		return sendErr
	}); err != nil {
		log.Warn().Err(err).Str("call_id", callID).Msg("allocate on the redialled leg failed; keeping the current leg")
		_ = leg.Close()
		return
	}
	var tx [12]byte
	_, _ = rand.Read(tx[:])
	ping := stun.BuildWhatsappPing(tx, log)
	_, _ = leg.Send(ping[:])
	link.swap(leg)
	log.Info().Str("call_id", callID).Str("relay_name", ep.relayName).Int("attempt", attempt).Str("relay_addr", addr.String()).Msg("relay redialled; media continues on the new leg")
}

// switchRelayEndpoint moves the call to the next relay endpoint that was not tried yet:
// a fresh leg, a fresh allocate with that relay's token, the keepalive re-pointed at it,
// and the leg swapped under the link. It returns false when no endpoint is left or the new
// one could not be opened.
func (e *engine) switchRelayEndpoint(ctx context.Context, callID string, rd *relayData, inbound bool, tried map[int]bool, link *relayLink, allocateState *groupRelayAllocateState, streamSsrcs [9]uint32, log zerolog.Logger) (*relayEndpoint, bool) {
	for {
		ep, idx := nextMediaRelayEndpoint(rd, inbound, tried)
		if ep == nil {
			log.Error().Str("call_id", callID).Int("endpoints", len(rd.endpoints)).Msg("downlink stalled on every relay endpoint; ending the call")
			e.c.diag.Emit("relay", map[string]any{"event": "all_endpoints_exhausted", "call_id": callID, "endpoints": len(rd.endpoints)})
			return nil, false
		}
		addr := &net.UDPAddr{IP: net.ParseIP(ep.addresses[0].ipv4), Port: int(ep.addresses[0].port)}
		log.Warn().Str("call_id", callID).Str("relay_name", ep.relayName).Str("relay_addr", addr.String()).Int("endpoint_index", idx).
			Msg("downlink still stalled after both ports; switching to the next relay endpoint")
		e.c.diag.Emit("relay", map[string]any{
			"event": "endpoint_switch", "call_id": callID, "relay_name": ep.relayName,
			"relay_addr": addr.String(), "endpoint_index": idx, "token_id": ep.tokenID,
		})
		allocate, tx, err := e.buildRelayAllocate(rd, ep, streamSsrcs, log)
		if err != nil {
			log.Warn().Err(err).Str("call_id", callID).Str("relay_name", ep.relayName).Msg("endpoint switch: allocate could not be built; trying the next endpoint")
			continue
		}
		leg, err := dialRelayChannel(ctx, addr, log)
		if err != nil {
			log.Warn().Err(err).Str("call_id", callID).Str("relay_name", ep.relayName).Msg("endpoint switch: dial failed; trying the next endpoint")
			continue
		}
		if _, err := leg.Send(allocate); err != nil {
			log.Warn().Err(err).Str("call_id", callID).Str("relay_name", ep.relayName).Msg("endpoint switch: allocate send failed; trying the next endpoint")
			_ = leg.Close()
			continue
		}
		var ptx [12]byte
		_, _ = rand.Read(ptx[:])
		ping := stun.BuildWhatsappPing(ptx, log)
		_, _ = leg.Send(ping[:])
		allocateState.Replace(allocate, rd.relayKeyASCII)
		link.swap(leg)
		e.c.diag.Emit("stun", map[string]any{"event": "allocate_sent", "bytes": len(allocate), "tx_id_hex": hex.EncodeToString(tx[:]), "relay_name": ep.relayName})
		log.Info().Str("call_id", callID).Str("relay_name", ep.relayName).Str("relay_addr", addr.String()).Msg("switched to the next relay endpoint; media continues on the new leg")
		return ep, true
	}
}

// runMedia runs the per-frame media loop over the relay DataChannel: the Player's frames
// (or silence) → MLow → E2E-SRTP protect → DataChannel, and DataChannel → classify →
// unprotect → MLow decode → the Call's sink. A 1 Hz allocate+ping keepalive holds the
// relay's consent freshness; the relay's binding-requests are answered with
// binding-success. The working recipe is preserved exactly: a consent ping (0x0801) goes
// out with the allocate at t+0, BEFORE any RTP; no STUN binding-requests are ever sent.
//
// NOT VALIDATED: live-relay only.
func (e *engine) runMedia(ctx context.Context, callID string, call *Call, callKey []byte, selfLID, peerLID string, rd *relayData, inbound bool) error {
	log := e.c.log
	selfParticipantID := rtp.FormatE2ESrtpParticipantID(selfLID)
	ssrc, err := rtp.DeriveWasmParticipantSsrc(callID, selfParticipantID, 0, log)
	if err != nil {
		return err
	}
	videoSelfSsrc, err := rtp.DeriveWasmParticipantSsrc(callID, selfParticipantID, rtp.VideoSlotWord, log)
	if err != nil {
		return err
	}
	appDataSelfSsrc, err := rtp.DeriveWasmParticipantSsrc(callID, selfParticipantID, rtp.AppDataSlotWord, log)
	if err != nil {
		return err
	}
	hbhFECTXSSRC, err := rtp.DeriveWasmParticipantSsrc(callID, selfParticipantID, rtp.HBHFECTXSlotWord, log)
	if err != nil {
		return err
	}
	hbhFECRXSSRC, err := rtp.DeriveWasmParticipantSsrc(callID, selfParticipantID, rtp.HBHFECRXSlotWord, log)
	if err != nil {
		return err
	}
	streamSsrcs, err := rtp.DeriveWasmRelayStreamSsrcs(callID, selfParticipantID, log)
	if err != nil {
		return err
	}
	streamSsrcs, err = prepareWasmRelayStreamSSRCs(streamSsrcs, appDataSelfSsrc, rand.Reader)
	if err != nil {
		return err
	}
	e.mu.Lock()
	groupCall := false
	if current := e.calls[callID]; current != nil {
		groupCall = current.group
	}
	e.mu.Unlock()
	var leg relayTransport
	var allocate []byte
	var pool *relay.Pool
	if !groupCall && !e.c.legacyRelay {
		pool, err = e.dialRelayPool(ctx, callID, rd, ssrc, streamSsrcs, log)
		if err != nil {
			return err
		}
		leg = pool
	} else {
		leg, allocate, err = e.connectAndAllocate(ctx, rd, streamSsrcs, inbound)
		if err != nil {
			return err
		}
	}
	ch := newRelayLink(leg)
	var watchdog downlinkWatchdog
	var relayOpInFlight atomic.Bool
	var currentEndpoint atomic.Pointer[relayEndpoint]
	triedEndpoints := map[int]bool{}
	if order := mediaRelayEndpointOrder(rd, inbound); len(order) > 0 {
		triedEndpoints[order[0]] = true
		currentEndpoint.Store(&rd.endpoints[order[0]])
	}
	defer ch.Close()
	allocateState := newGroupRelayAllocateStateWithHBHFEC(
		allocate,
		rd.relayKeyASCII,
		[2]uint32{hbhFECTXSSRC, hbhFECRXSSRC},
	)

	// Send a consent ping (0x0801) immediately, together with the allocate and BEFORE any
	// RTP. The relay won't forward the peer's media until consent (ping → pong) is
	// established; RTP sent before the first ping is dropped and the relay never bridges.
	if pool == nil {
		var ptx [12]byte
		_, _ = rand.Read(ptx[:])
		initPing := stun.BuildWhatsappPing(ptx, log)
		_, _ = ch.Send(initPing[:])
		e.c.diag.Emit("stun", map[string]any{
			"event": "consent_ping_sent", "tx_id_hex": hex.EncodeToString(ptx[:]),
			"ping_hex": hex.EncodeToString(initPing[:]),
		})
	}

	log.Info().
		Str("self_lid", selfLID).
		Str("peer_lid", peerLID).
		Str("ssrc", fmt.Sprintf("0x%08x", ssrc)).
		Str("video_ssrc", fmt.Sprintf("0x%08x", videoSelfSsrc)).
		Str("app_data_ssrc", fmt.Sprintf("0x%08x", appDataSelfSsrc)).
		Msg("media session")
	e.c.diag.Emit("ssrc", map[string]any{
		"call_id": callID, "ssrc": ssrc, "video_ssrc": videoSelfSsrc, "app_data_ssrc": appDataSelfSsrc,
		"stream_ssrcs": streamSsrcs, "self_lid": selfLID,
		"participant_id": selfParticipantID,
	})

	enc := mlow.NewMlowEncoder(mlow.WithLogger(log))
	e.mu.Lock()
	m := e.calls[callID]
	audioReceivers := (*participantReceiveRegistry)(nil)
	var groupMode atomic.Bool
	if m != nil {
		audioReceivers = m.groupReceivers
		groupMode.Store(m.group)
	}
	e.mu.Unlock()
	if audioReceivers == nil {
		audioReceivers, err = newParticipantReceiveRegistry(
			callID,
			callKey,
			selfLID,
			peerLID,
			func() participantAudioDecoder {
				return mlow.NewMlowDecoder(mlow.WithLogger(log))
			},
			WithLogger(log),
		)
		if err != nil {
			return err
		}
		unpublishedReceivers := audioReceivers
		defer func() {
			if unpublishedReceivers != nil {
				unpublishedReceivers.clear()
			}
		}()
		if groupMode.Load() {
			installed := false
			for attempt := 0; attempt < groupRegistryInstallMaxAttempts; attempt++ {
				if err = ctx.Err(); err != nil {
					return err
				}
				e.mu.Lock()
				current := e.calls[callID]
				if current == nil || !current.group || current.groupUpdate == nil ||
					!current.hasGroupEpoch || len(current.groupRawEpoch) != 32 {
					e.mu.Unlock()
					return fmt.Errorf("meowcaller: group media prerequisites changed during startup")
				}
				update := cloneGroupCallUpdate(*current.groupUpdate)
				rawEpoch := append([]byte(nil), current.groupRawEpoch...)
				transactionID := current.groupEpochTxID
				e.mu.Unlock()

				if err = audioReceivers.ApplyGroupUpdate(update); err == nil {
					err = audioReceivers.ApplyGroupRawEpoch(transactionID, rawEpoch)
				}
				clear(rawEpoch)
				if err != nil {
					return fmt.Errorf("initialize group participant media: %w", err)
				}

				e.mu.Lock()
				current = e.calls[callID]
				if current == nil || !current.group {
					e.mu.Unlock()
					return fmt.Errorf("meowcaller: group call ended during media startup")
				}
				if current.groupReceivers != nil {
					discarded := audioReceivers
					audioReceivers = current.groupReceivers
					e.mu.Unlock()
					discarded.clear()
					unpublishedReceivers = nil
					installed = true
					break
				}
				if current.groupUpdate != nil &&
					current.groupUpdate.TransactionID <= update.TransactionID &&
					current.groupEpochTxID <= transactionID {
					current.groupReceivers = audioReceivers
					e.mu.Unlock()
					unpublishedReceivers = nil
					installed = true
					break
				}
				e.mu.Unlock()
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(groupRegistryInstallBackoff):
				}
			}
			if !installed {
				return fmt.Errorf(
					"meowcaller: group media roster changed during %d startup attempts",
					groupRegistryInstallMaxAttempts,
				)
			}
		} else {
			e.mu.Lock()
			current := e.calls[callID]
			if current == nil {
				e.mu.Unlock()
				return fmt.Errorf("meowcaller: direct call ended during media startup")
			}
			if current.groupReceivers == nil {
				current.groupReceivers = audioReceivers
				e.mu.Unlock()
			} else {
				discarded := audioReceivers
				audioReceivers = current.groupReceivers
				e.mu.Unlock()
				discarded.clear()
			}
			unpublishedReceivers = nil
		}
	}
	audioPlayout := newAudioPlayoutBuffer()
	var audioPlayoutMu sync.Mutex
	var groupMixing atomic.Bool
	defer func() {
		if groupMixing.Load() {
			return
		}
		audioPlayoutMu.Lock()
		defer audioPlayoutMu.Unlock()
		_, sink := callPlayerSink(call)
		_ = audioPlayout.Flush(sink)
	}()
	audioMixer := newParticipantAudioMixer()
	var audioSinkFramer participantAudioSinkFramer
	go func() {
		ticker := time.NewTicker(time.Duration(participantAudioMixChunkSamples) * time.Second / SampleRate)
		defer ticker.Stop()
		playoutStarted := false
		var writeFailures uint64
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if !groupMixing.Load() {
				continue
			}
			_, sink := callPlayerSink(call)
			if sink == nil {
				continue
			}
			chunk, ok := audioMixer.MixChunk()
			if !ok {
				continue
			}
			frame, ok := audioSinkFramer.Push(chunk)
			if !ok {
				continue
			}
			if err := sink.WriteFrame(frame); err != nil {
				if writeFailures++; writeFailures == 1 {
					log.Warn().Err(err).Msg("failed to write mixed WhatsApp audio")
				}
				continue
			}
			if !playoutStarted {
				playoutStarted = true
				log.Info().
					Int("prefill_ms", participantAudioMixerPrefillSamples*1000/SampleRate).
					Int("chunk_ms", participantAudioMixChunkSamples*1000/SampleRate).
					Msg("started participant-mixed inbound audio playout")
			}
		}
	}()
	txPipe, err := NewMediaPipeline(callKey, selfLID, peerLID, ssrc, FrameSamples, WithLogger(log))
	if err != nil {
		return err
	}
	if err = audioReceivers.attachSendPipeline(txPipe); err != nil {
		return fmt.Errorf("attach audio RTP sender: %w", err)
	}
	audioRtcp, err := newMediaSrtcpSender(callKey, selfLID, ssrc, false)
	if err != nil {
		return err
	}
	if err = audioReceivers.attachSRTCPSender(audioRtcp); err != nil {
		return fmt.Errorf("attach audio SRTCP sender: %w", err)
	}
	// The derived E2E-SRTP keys live inside MediaPipeline; record the derivation INPUTS
	// (callKey + participant-ID info strings) so a reference can re-derive and compare.
	e.c.diag.Emit("srtp", map[string]any{
		"event": "media_keys_input", "call_id": callID, "ssrc": ssrc,
		"self_participant_id": selfParticipantID,
		"peer_participant_id": rtp.FormatE2ESrtpParticipantID(peerLID),
		"call_key_bytes":      len(callKey),
	})
	e.c.diag.Emit("meta", map[string]any{
		"event": "media_start", "call_id": callID, "self_lid": selfLID,
		"peer_lid": peerLID, "ssrc": ssrc,
	})

	// relayRx counts packets received from the relay, so the silence watchdog can warn if
	// the relay never answers our allocate.
	var relayRx atomic.Uint64
	relayAnswered := false

	// Inbound calls are torn down by the caller within ~400ms if the relay bind never
	// comes alive; check at 400ms and 900ms and say so explicitly.
	go func() {
		for _, d := range []time.Duration{400 * time.Millisecond, 900 * time.Millisecond} {
			select {
			case <-ctx.Done():
				return
			case <-time.After(d):
			}
			if relayRx.Load() == 0 {
				log.Warn().Dur("after", d).Msg("relay silent after allocate, no bytes back yet (allocate undelivered or rejected)")
			}
		}
	}()

	// Keepalive: re-send the Allocate AND a WhatsApp ping (0x0801) ~1 Hz. This matches the
	// working capture exactly — allocate+ping every second, NO STUN binding-requests at
	// all; the relay answers allocate-success + pong and bridges the peer's media.
	// Binding-requests instead flip the relay into ICE-consent mode and the bridge never
	// forms.
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		var tickCount uint64
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			var tx [12]byte
			_, _ = rand.Read(tx[:])
			ping := stun.BuildWhatsappPing(tx, log)
			allocateSent := false
			e.mu.Lock()
			currentCall := e.calls[callID]
			if currentCall != nil && currentCall.group {
				groupMode.Store(true)
			}
			e.mu.Unlock()
			if groupMode.Load() {
				e.mu.Lock()
				current := e.calls[callID]
				var update *groupCallUpdate
				if current != nil && current.groupUpdate != nil {
					cloned := cloneGroupCallUpdate(*current.groupUpdate)
					update = &cloned
				}
				e.mu.Unlock()
				if update != nil && update.Relay != nil {
					var relayTx [12]byte
					if _, err := rand.Read(relayTx[:]); err == nil {
						endpoint := getMediaRelayEndpoint(rd, inbound)
						allocateSent, err = allocateState.ApplyWithSubscriptions(
							endpoint,
							update.Relay,
							streamSsrcs,
							appDataSelfSsrc,
							connectedRemoteParticipantPIDs(*update, audioReceivers.selfID),
							relayTx,
							func(packet []byte) error {
								_, sendErr := ch.Send(packet)
								return sendErr
							},
						)
						if err != nil {
							log.Warn().Err(err).Str("call_id", callID).Msg("failed to refresh group relay allocation")
						}
					}
				}
				activeParticipantIDs := audioReceivers.ActiveParticipantIDs()
				audioMixer.Retain(activeParticipantIDs)
				if shouldStartParticipantMixing(activeParticipantIDs) && !groupMixing.Load() {
					audioPlayoutMu.Lock()
					_, sink := callPlayerSink(call)
					if err := audioPlayout.Drain(sink); err != nil {
						log.Warn().Err(err).Msg("failed to drain direct audio before group playout")
					}
					groupMixing.Store(true)
					audioPlayoutMu.Unlock()
				}
			}
			if pool == nil {
				if !allocateSent {
					if err := allocateState.SendCurrent(func(packet []byte) error {
						_, sendErr := ch.Send(packet)
						return sendErr
					}); err != nil {
						return
					}
				}
				_, _ = ch.Send(ping[:])
				tickCount++
				e.c.diag.Emit("stun", map[string]any{
					"event": "keepalive", "tick": tickCount,
					"tx_id_hex": hex.EncodeToString(tx[:]), "ping_hex": hex.EncodeToString(ping[:]),
				})
			}
			// Source of truth: https://github.com/vinikjkkj/zapo/blob/bceb268c846763a2cd0b494da830a54aacdc3818/packages/voip-media/src/relay/WaSctpRelay.ts#L620-L655
			if pool != nil && e.callAccepted(callID) {
				if action, _ := watchdog.tick(time.Now()); action == downlinkReallocate {
					log.Warn().Str("call_id", callID).Dur("stalled", downlinkReallocateAfter).Int("open_legs", pool.OpenCount()).
						Msg("relay downlink stalled on the pool; subscriptions re-sent")
					e.c.diag.Emit("relay", map[string]any{"event": "downlink_stalled", "call_id": callID, "open_legs": pool.OpenCount(), "dropped": pool.Dropped()})
					pool.Resubscribe()
				}
			} else if !groupMode.Load() && e.callAccepted(callID) {
				switch action, attempt := watchdog.tick(time.Now()); action {
				case downlinkReallocate:
					log.Warn().Str("call_id", callID).Dur("stalled", downlinkReallocateAfter).Msg("relay downlink stalled; allocate keeps being re-sent, redial follows")
					e.c.diag.Emit("relay", map[string]any{"event": "downlink_stalled", "call_id": callID})
				case downlinkRedial:
					// The dial can block for the DTLS timeout; the keepalive must keep feeding
					// the current leg meanwhile, and one relay operation at a time is enough.
					if relayOpInFlight.CompareAndSwap(false, true) {
						go func(attempt int) {
							defer relayOpInFlight.Store(false)
							e.redialRelay(ctx, callID, currentEndpoint.Load(), ch, allocateState, attempt, log)
						}(attempt)
					}
				case downlinkSwitchEndpoint:
					if relayOpInFlight.CompareAndSwap(false, true) {
						go func() {
							defer relayOpInFlight.Store(false)
							ep, ok := e.switchRelayEndpoint(ctx, callID, rd, inbound, triedEndpoints, ch, allocateState, streamSsrcs, log)
							if !ok {
								if call != nil {
									if err := e.terminateCall(call, EndReasonDownlinkTimeout); err != nil {
										log.Warn().Err(err).Str("call_id", callID).Msg("terminate after exhausting relay endpoints failed")
									}
								}
								return
							}
							currentEndpoint.Store(ep)
							watchdog.reset()
						}()
					}
				}
			}
		}
	}()

	// Send loop: frame-paced from connect, NOT gated on the Player. WhatsApp starts media
	// on relay connection and the relay learns our SSRC from our FIRST RTP — it won't
	// bridge the peer's media until it sees our stream. So we send silence frames until the
	// Player has real audio (nextFrame() == nil means send silence).
	//
	// On the pool as the caller, no RTP goes out before the peer accepts: the web client
	// connects its relays at the offer ack but starts its send loop only once the call is
	// connecting, so the relay never sees a caller stream with no peer on the other side.
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/callmanager_relay.go#L29-L40
	holdUntilAccept := pool != nil && !inbound
	frameInterval := time.Duration(FrameSamples) * time.Second / SampleRate
	e.mu.Lock()
	audioFramesPerPkt := 1
	if m := e.calls[callID]; m != nil && m.audioFramesPerPkt > 1 {
		audioFramesPerPkt = m.audioFramesPerPkt
	}
	e.mu.Unlock()
	go func() {
		silence := make([]float32, FrameSamples)
		ticker := time.NewTicker(frameInterval)
		defer ticker.Stop()
		var txCount uint64
		var pending []byte
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if holdUntilAccept {
				if !e.callAccepted(callID) {
					continue
				}
				holdUntilAccept = false
				log.Info().Str("call_id", callID).Msg("peer accepted; starting outbound media")
				e.c.diag.Emit("meta", map[string]any{"event": "send_loop_released", "call_id": callID})
			}
			frame := silence
			if player, _ := callPlayerSink(call); player != nil {
				if f := player.nextFrame(); f != nil {
					frame = f
				}
			}
			payload, err := enc.Encode(frame)
			if err != nil {
				continue
			}
			// The official 1:1 client bundles two 60 ms frames per packet when rc.maxfpp allows;
			// the first frame waits one tick for its pair, and the packet's timestamp spans both.
			// Source of truth: https://github.com/vinikjkkj/zapo/blob/3c594911144e09951bd58f084f40162145bde9cc/packages/voip-media/src/call/WaCallMediaPlane.ts#L1307-L1352
			frameCount := uint32(1)
			firstFrame := payload
			if audioFramesPerPkt > 1 {
				if pending == nil {
					pending = payload
					continue
				}
				if bundled, packErr := mlow.PackMultiframe([][]byte{pending, payload}); packErr == nil {
					payload, firstFrame, frameCount = bundled, pending, 2
				} else {
					log.Debug().Err(packErr).Msg("audio frames not bundled; sending the pending frame alone")
					if single, protectErr := txPipe.ProtectAudio(pending); protectErr == nil {
						if _, sendErr := ch.Send(single); sendErr != nil {
							return
						}
					}
				}
				pending = nil
			}
			packet, err := txPipe.ProtectAudioBundle(payload, firstFrame, frameCount)
			if err != nil {
				continue
			}
			e.c.diag.Emit("media_out", map[string]any{
				"frame": txCount, "frame_samples": len(frame), "pcm_rms": rmsFloat32(frame),
				"payload_len": len(payload), "packet_len": len(packet),
			})
			if _, err := ch.Send(packet); err != nil {
				return
			}
			if txCount++; txCount == 1 {
				log.Info().Int("bytes", len(packet)).Msg("first RTP sent to relay, outbound media flowing")
				e.c.diag.Emit("meta", map[string]any{"event": "first_rtp_sent", "call_id": callID, "bytes": len(packet)})
			}
		}
	}()

	// Receive: DataChannel → classify. RTP → unprotect → decode → sink. A non-RTP STUN
	// binding request gets a binding-success reply (ICE consent freshness, RFC 7675);
	// without it the relay drops the binding and the peer's call fails.
	// Video receive uses participant-scoped WARP pipelines keyed on each video SSRC.
	//
	// NOT VALIDATED: no live video-RTP vector; assumes video shares the audio E2E keys and
	// WARP framing, and that the relay bridges the video SSRC.
	rekeyPeer := func(answeringPeer string) error {
		e.mu.Lock()
		var peerKey []byte
		if m := e.calls[callID]; m != nil {
			peerKey = append([]byte(nil), m.peerCallKey...)
		}
		e.mu.Unlock()
		if err := audioReceivers.RekeyFallbackWithKey(answeringPeer, peerKey); err != nil {
			return err
		}
		if pool != nil {
			pool.Resubscribe()
		}
		return nil
	}
	e.mu.Lock()
	currentPeer := peerLID
	var peerKey []byte
	if m := e.calls[callID]; m != nil {
		m.rekeyPeer = rekeyPeer
		currentPeer = m.peerLID
		peerKey = m.peerCallKey
		if pool != nil {
			m.resubscribe = pool.Resubscribe
		}
	}
	e.mu.Unlock()
	if pool != nil {
		// The peer's audio may arrive on an SSRC other than the derived one; the registry
		// follows it and the relay subscription must follow too.
		audioReceivers.onAdoptSSRC = func(adopted uint32) {
			e.mu.Lock()
			if m := e.calls[callID]; m != nil {
				m.peerAudioSSRC = adopted
			}
			e.mu.Unlock()
			e.c.diag.Emit("relay", map[string]any{"event": "peer_ssrc_adopted", "call_id": callID, "ssrc": adopted})
			pool.Resubscribe()
		}
	}
	if currentPeer != "" && (currentPeer != peerLID || peerKey != nil) {
		if err := rekeyPeer(currentPeer); err != nil {
			return fmt.Errorf("rekey media to answering device: %w", err)
		}
		peerLID = currentPeer
	}
	defer func() {
		e.mu.Lock()
		if m := e.calls[callID]; m != nil {
			m.rekeyPeer = nil
			m.resubscribe = nil
		}
		e.mu.Unlock()
	}()
	videoReceiveStates := make(map[*participantAudioReceiver]*videoReceiveState)
	appDataReceivers := make(map[*participantAudioReceiver]*appDataReceiver)
	lastVideoPLI := make(map[uint32]time.Time)
	var rosterGeneration uint64
	hasRosterGeneration := false
	var videoWirePacket, videoWireFrame uint64

	// Video send: a second WARP pipeline on our video SSRC, registered on the call so
	// Call.SendVideoFrame can push encoded H.264 to the relay. Cleared when the loop exits.
	txVideoPipe, err := NewMediaPipeline(callKey, selfLID, peerLID, videoSelfSsrc, FrameSamples, WithLogger(log))
	if err != nil {
		return err
	}
	if err = audioReceivers.attachSendPipeline(txVideoPipe); err != nil {
		return fmt.Errorf("attach video RTP sender: %w", err)
	}
	videoRtcp, err := newMediaSrtcpSender(callKey, selfLID, videoSelfSsrc, true)
	if err != nil {
		return err
	}
	if err = audioReceivers.attachSRTCPSender(videoRtcp); err != nil {
		return fmt.Errorf("attach video SRTCP sender: %w", err)
	}
	var videoEstimate rtp.ReceiverEstimate
	vsender := &videoSender{
		pipe: txVideoPipe, stream: rtp.NewVideoRtpStream(videoSelfSsrc, defaultVideoRtpStepSamples),
		ch: ch, ssrc: videoSelfSsrc, callID: callID, keyframeRequired: true,
		estimate: &videoEstimate, log: log, diag: e.c.diag,
	}
	txAppDataPipe, err := NewMediaPipeline(callKey, selfLID, peerLID, appDataSelfSsrc, FrameSamples, WithLogger(log))
	if err != nil {
		return err
	}
	if err = audioReceivers.attachSendPipeline(txAppDataPipe); err != nil {
		return fmt.Errorf("attach app-data RTP sender: %w", err)
	}
	appSender := newAppDataSender(txAppDataPipe, appDataSelfSsrc, func(packet []byte) (int, error) {
		if header, ok := rtp.ParseRtpHeader(packet); ok {
			e.c.diag.Emit("app_data", map[string]any{
				"event": "out", "ssrc": header.Ssrc, "seq": header.SequenceNumber,
				"ts": header.Timestamp, "pt": header.PayloadType, "bytes": len(packet),
			})
		}
		return ch.Send(packet)
	})
	rtcpIntervalMs := defaultRtcpIntervalMs
	e.mu.Lock()
	if m := e.calls[callID]; m != nil {
		vsender.active = m.localVideo
		vsender.sendGated = m.videoGate
		if m.localVideo && !m.videoGate {
			vsender.holdFor(videoStartHoldMax)
			if m.peerMuteSeen {
				vsender.releaseHoldIn(videoStartHoldAfterPeerMute)
			}
		}
		if m.rtcpIntervalMs > 0 {
			rtcpIntervalMs = m.rtcpIntervalMs
		}
		m.videoTx = vsender
		m.appDataTx = appSender
	}
	e.mu.Unlock()
	defer func() {
		appSender.close()
		vsender.mu.Lock()
		vsender.ch = nil
		vsender.mu.Unlock()
		e.mu.Lock()
		if m := e.calls[callID]; m != nil {
			m.videoTx = nil
			m.appDataTx = nil
		}
		e.mu.Unlock()
	}()

	var audioReception rtp.RtcpReceptionStatsSet
	var videoReception rtp.RtcpReceptionStatsSet
	if groupMode.Load() {
		e.mu.Lock()
		current := e.calls[callID]
		var update *groupCallUpdate
		if current != nil && current.groupUpdate != nil {
			cloned := cloneGroupCallUpdate(*current.groupUpdate)
			update = &cloned
		}
		e.mu.Unlock()
		if update == nil || update.Relay == nil {
			return fmt.Errorf("meowcaller: group media started without an authoritative relay snapshot")
		}
		var relayTx [12]byte
		if _, err := rand.Read(relayTx[:]); err != nil {
			return fmt.Errorf("generate group relay transaction ID: %w", err)
		}
		_, err = allocateState.ApplyWithSubscriptions(
			getMediaRelayEndpoint(rd, inbound),
			update.Relay,
			streamSsrcs,
			appDataSelfSsrc,
			connectedRemoteParticipantPIDs(*update, audioReceivers.selfID),
			relayTx,
			func(packet []byte) error {
				_, sendErr := ch.Send(packet)
				return sendErr
			},
		)
		if err != nil {
			return fmt.Errorf("send initial group relay allocation: %w", err)
		}
		audioReception.Retain(audioReceivers.ActiveAudioSSRCs())
		videoReception.Retain(audioReceivers.ActiveVideoSSRCs())
		activeParticipantIDs := audioReceivers.ActiveParticipantIDs()
		audioMixer.Retain(activeParticipantIDs)
		groupMixing.Store(shouldStartParticipantMixing(activeParticipantIDs))
	}

	// WhatsApp associates the RTP streams with an SRTCP session. Periodic compound
	// SR+SDES packets are required for the caller's video to start flowing to the
	// answerer, and give the peer a target for PLI/FIR recovery feedback.
	go func() {
		ticker := time.NewTicker(time.Duration(rtcpIntervalMs) * time.Millisecond)
		defer ticker.Stop()
		var sent uint64
		var audioEstimateBps uint32
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				nowMs := uint64(now.UnixMilli())
				e.mu.Lock()
				current := e.calls[callID]
				if current != nil && current.group {
					groupMode.Store(true)
				}
				// Source of truth: https://github.com/vinikjkkj/zapo/blob/87dd5b0cdd5e7e0c40b209b3bc7d47b0043d2349/packages/voip-media/src/call/WaCallMediaPlane.ts#L613-L627
				if current != nil && current.rtcpIntervalMs > 0 && current.rtcpIntervalMs != rtcpIntervalMs {
					rtcpIntervalMs = current.rtcpIntervalMs
					ticker.Reset(time.Duration(rtcpIntervalMs) * time.Millisecond)
				}
				e.mu.Unlock()
				if groupMode.Load() {
					audioReception.Retain(audioReceivers.ActiveAudioSSRCs())
					videoReception.Retain(audioReceivers.ActiveVideoSSRCs())
				}
				audioReports := audioReception.Reports(nowMs)
				_, err := sendMediaSrtcpReceptionReports(
					audioRtcp,
					txPipe.SenderStats(),
					nowMs,
					audioReports,
					groupMode.Load() && audioReceivers.HasCommittedGroupUpdate(),
					func(packet []byte) error {
						_, sendErr := ch.Send(packet)
						return sendErr
					},
				)
				if err != nil {
					return
				}
				// Source of truth: https://github.com/vinikjkkj/zapo/blob/3c594911144e09951bd58f084f40162145bde9cc/packages/voip-media/src/call/WaCallMediaPlane.ts#L2010-L2036
				if len(audioReports) > 0 && !groupMode.Load() {
					peerAudioSSRC := audioReports[0].Ssrc
					audioEstimateBps = rtp.NextAudioReceiverEstimate(audioEstimateBps, audioReception.TakeLossPercent(peerAudioSSRC))
					remb, rembErr := audioRtcp.receiverEstimatedMaxBitrate(peerAudioSSRC, audioEstimateBps)
					if rembErr != nil {
						log.Warn().Err(rembErr).Uint32("ssrc", peerAudioSSRC).Msg("audio REMB protect failed")
					} else {
						if _, rembErr = ch.Send(remb); rembErr != nil {
							return
						}
						e.c.diag.Emit("rtcp", map[string]any{"event": "audio_remb", "ssrc": peerAudioSSRC, "bps": audioEstimateBps})
					}
				}
				if ceiling := videoEstimate.Tick(nowMs, videoReception.CumulativeLossPercent); ceiling > 0 {
					e.c.diag.Emit("video", map[string]any{"event": "receiver_estimate", "bps": ceiling})
				}
				videoStats := txVideoPipe.SenderStats()
				if videoStats.PacketsSent > 0 {
					videoReports := videoReception.Reports(nowMs)
					_, err = sendMediaSrtcpReceptionReports(
						videoRtcp,
						videoStats,
						nowMs,
						videoReports,
						groupMode.Load() && audioReceivers.HasCommittedGroupUpdate(),
						func(packet []byte) error {
							_, sendErr := ch.Send(packet)
							return sendErr
						},
					)
					if err != nil {
						return
					}
				}
				sent++
				if sent == 1 {
					log.Info().Msg("started periodic SRTCP sender reports")
				}
				e.c.diag.Emit("rtcp", map[string]any{
					"event": "sender_reports", "tick": sent,
					"audio_packets": txPipe.SenderStats().PacketsSent,
					"video_packets": videoStats.PacketsSent,
				})
			}
		}
	}()

	buf := make([]byte, 1500)
	var rtpIn, rtpSeen, unprotectFail, rtpInspect, vidIn, appDataIn, appDataUnprotectFail, videoUnprotectFail, videoFrameIn, videoSinkMissing, rtcpIn, rtcpAuthFail, groupForwardingInvalid uint64
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, err := ch.Recv(buf)
		if err != nil {
			return fmt.Errorf("relay recv: %w", err)
		}
		currentRosterGeneration, activeReceivers := audioReceivers.ActiveReceiverSnapshot()
		if !hasRosterGeneration || currentRosterGeneration != rosterGeneration {
			for receiver, state := range videoReceiveStates {
				if _, active := activeReceivers[receiver]; active {
					continue
				}
				state.assembler = rtp.H264AccessUnitAssembler{}
				delete(lastVideoPLI, receiver.videoSSRC)
				delete(videoReceiveStates, receiver)
			}
			for receiver := range appDataReceivers {
				if _, active := activeReceivers[receiver]; !active {
					delete(appDataReceivers, receiver)
				}
			}
			rosterGeneration = currentRosterGeneration
			hasRosterGeneration = true
		}
		relayRx.Add(1)
		rawPkt := buf[:n]
		pkt, groupWrapped, groupValid := relay.UnwrapGroupForwardingPacket(rawPkt)
		if !groupValid {
			if groupForwardingInvalid++; groupForwardingInvalid == 1 {
				log.Warn().Int("packet_bytes", n).Msg("invalid group-forwarding relay packet")
			}
			continue
		}
		packetKind := relay.ClassifyRelayPacket(pkt)
		isRTP := packetKind == relay.RelayPacketRtp
		e.c.diag.Emit("relay", map[string]any{
			"event": "packet_in", "bytes": n, "is_rtp": isRTP,
			"group_wrapped": groupWrapped, "group_header_bytes": n - len(pkt),
		})
		switch packetKind {
		case relay.RelayPacketRtcp:
			senderSsrc, ok := rtp.ParseRtcpSenderSsrc(pkt)
			if !ok {
				continue
			}
			plain, index, ok := audioReceivers.UnprotectSRTCP(senderSsrc, pkt)
			if ok {
				watchdog.notePeerMedia()
			}
			if !ok {
				if rtcpAuthFail++; rtcpAuthFail == 1 {
					log.Warn().Uint32("ssrc", senderSsrc).Msg("peer SRTCP failed authentication")
				}
				e.c.diag.Emit("rtcp", map[string]any{
					"event": "auth_failed", "ssrc": senderSsrc, "bytes": n,
				})
				continue
			}
			if rtcpIn++; rtcpIn == 1 {
				log.Info().Uint32("ssrc", senderSsrc).Uint32("index", index).Msg("first authenticated peer SRTCP received")
			}
			keyframe := rtp.RtcpRequestsKeyframe(plain, videoSelfSsrc)
			if keyframe {
				vsender.requestKeyframe()
				if call != nil {
					call.requestVideoKeyframe()
				}
				log.Debug().Uint32("video_ssrc", videoSelfSsrc).Msg("peer requested a video keyframe")
			}
			if reportSsrc, ntpSeconds, ntpFraction, ok := rtp.ParseSenderReportTiming(plain); ok {
				nowMs := uint64(time.Now().UnixMilli())
				audioReception.ObserveSenderReport(reportSsrc, ntpSeconds, ntpFraction, nowMs)
				videoReception.ObserveSenderReport(reportSsrc, ntpSeconds, ntpFraction, nowMs)
			}
			e.c.diag.Emit("rtcp", map[string]any{
				"event": "in", "ssrc": senderSsrc, "index": index,
				"plain_bytes": len(plain), "requests_keyframe": keyframe,
			})
			continue
		case relay.RelayPacketStun:
			mt, isStun := stun.StunMessageType(pkt)
			// Source of truth: https://github.com/vinikjkkj/zapo/blob/3c594911144e09951bd58f084f40162145bde9cc/packages/voip/src/call/WaCallMediaSession.ts#L771-L780
			if isStun && mt == stun.MsgAllocateSuccess && !relayAnswered {
				e.c.diag.Emit("stun", map[string]any{"event": "allocate_success", "call_id": callID})
				relayAnswered = true
				if e.c.announceRelayLatency {
					relayAnswered = e.announceRelayLatency(callID)
				}
			}
			if isStun && mt == stun.MsgBindingRequest && pool != nil {
				// The web client ignores every STUN message that arrives inside the data
				// channel; answering the relay's binding requests there is something only our
				// single-leg transport did, and the relay's binding requests only ever showed
				// up on the calls we placed, the ones with no downlink.
				// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/callmanager_media.go#L163-L166
				e.c.diag.Emit("stun", map[string]any{"event": "binding_request_ignored", "bytes": len(pkt)})
				continue
			}
			if isStun && mt == stun.MsgBindingRequest {
				resp, answered, err := allocateState.SendBindingSuccess(pkt, func(packet []byte) error {
					_, sendErr := ch.Send(packet)
					return sendErr
				})
				if err != nil {
					return fmt.Errorf("relay send binding-success: %w", err)
				}
				if answered {
					e.c.diag.Emit("stun", map[string]any{
						"event": "binding_request_answered", "response_bytes": len(resp),
					})
				}
			}
			continue
		case relay.RelayPacketOther:
			continue
		}
		if rtpSeen++; rtpSeen == 1 {
			log.Info().Int("bytes", n).Msg("first RTP-classified packet from relay, relay is bridging the peer's media")
		}
		vh, vok := rtp.ParseRtpHeader(pkt)
		if vok {
			if rtpInspect < 20 || vh.PayloadType == rtp.RtpPayloadTypeH264 || vh.PayloadType == rtp.RtpPayloadTypeAppData {
				log.Debug().
					Uint8("payload_type", vh.PayloadType).
					Uint32("ssrc", vh.Ssrc).
					Uint16("seq", vh.SequenceNumber).
					Uint32("timestamp", vh.Timestamp).
					Bool("marker", vh.Marker).
					Int("bytes", n).
					Msg("relay RTP packet summary")
			}
			rtpInspect++
		}
		if !vok {
			continue
		}
		kind := classifyMediaPayload(vh)
		if kind == mediaPayloadAppData {
			media, ok := audioReceivers.UnprotectAppData(pkt)
			if ok {
				watchdog.notePeerMedia()
			}
			if !ok {
				if appDataUnprotectFail++; appDataUnprotectFail == 1 {
					log.Warn().Uint32("ssrc", vh.Ssrc).Uint16("seq", vh.SequenceNumber).Msg("app-data RTP arrived but failed to unprotect")
				}
				e.c.diag.Emit("app_data", map[string]any{"event": "unprotect_failed", "ssrc": vh.Ssrc, "seq": vh.SequenceNumber})
				continue
			}
			receiver := appDataReceivers[media.receiver]
			if receiver == nil {
				receiver = &appDataReceiver{}
				appDataReceivers[media.receiver] = receiver
			}
			handled, err := handleGroupAppDataReaction(call, receiver, media)
			if err != nil {
				log.Warn().Err(err).Uint32("ssrc", media.Header.Ssrc).Uint16("seq", media.Header.SequenceNumber).Msg("invalid RTC app-data payload")
				e.c.diag.Emit("app_data", map[string]any{
					"event": "decode_failed", "ssrc": media.Header.Ssrc, "seq": media.Header.SequenceNumber,
					"error": err.Error(),
				})
				continue
			}
			e.c.diag.Emit("app_data", map[string]any{
				"event": "in", "ssrc": media.Header.Ssrc, "seq": media.Header.SequenceNumber,
				"ts": media.Header.Timestamp, "handled": handled,
				"participant_id": media.ParticipantID,
			})
			if handled {
				if appDataIn++; appDataIn == 1 {
					log.Info().Uint32("ssrc", media.Header.Ssrc).Msg("first RTC call reaction received")
				}
			}
			continue
		}
		// Demux H.264 (PT 97) to video and emit Annex-B access units on the marker bit.
		// Source of truth: https://github.com/JotaDev66/WaCalls/blob/2d6a1f666426049a89ef9541414e771acdcf8a16/internal/voip/call/callmanager_video.go#L86-L126
		if kind == mediaPayloadVideo {
			media, vunok := audioReceivers.UnprotectVideo(pkt)
			if vunok {
				watchdog.notePeerMedia()
			}
			if !vunok {
				if videoUnprotectFail++; videoUnprotectFail == 1 {
					log.Warn().
						Uint32("ssrc", vh.Ssrc).
						Uint16("seq", vh.SequenceNumber).
						Msg("video RTP arrived but failed to unprotect")
				}
				e.c.diag.Emit("video", map[string]any{"event": "unprotect_failed", "ssrc": vh.Ssrc, "seq": vh.SequenceNumber})
				continue
			}
			vh = media.Header
			videoState := videoReceiveStates[media.receiver]
			if videoState == nil {
				videoState = &videoReceiveState{orientation: -1}
				videoReceiveStates[media.receiver] = videoState
			}
			videoReception.Observe(vh.Ssrc, vh.SequenceNumber, vh.Timestamp, uint64(time.Now().UnixMilli()), 90000)
			videoEstimate.Observe(vh.Ssrc, len(media.Payload), uint64(time.Now().UnixMilli()))
			if vh.VideoExtension != nil {
				orientation := vh.VideoExtension.DisplayOrientation()
				if orientation != videoState.orientation {
					videoState.orientation = orientation
					if sink, ok := callVideoSink(call).(VideoOrientationSink); ok {
						sink.SetOrientation(orientation)
					}
					log.Debug().
						Int("orientation", orientation).
						Uint8("media_frame_info", vh.VideoExtension.MediaFrameInfo).
						Msg("updated peer video orientation from RTP")
					e.c.diag.Emit("video", map[string]any{
						"event": "orientation", "orientation": orientation,
						"media_frame_info": vh.VideoExtension.MediaFrameInfo,
					})
				}
			}
			if videoWirePacket < videoWirePacketLimit {
				headerLen, _ := rtp.RtpHeaderByteLength(pkt)
				_, extension, _ := rtp.RtpExtensionProfileAndData(pkt)
				e.c.diag.Emit("video_wire", map[string]any{
					"event": "packet", "direction": "in", "call_id": callID,
					"packet": videoWirePacket, "frame": videoWireFrame,
					"ssrc": vh.Ssrc, "seq": vh.SequenceNumber, "rtp_ts": vh.Timestamp,
					"marker": vh.Marker, "header_hex": hex.EncodeToString(pkt[:headerLen]),
					"extension_hex": hex.EncodeToString(extension),
					"payload_bytes": len(media.Payload), "protected_bytes": len(pkt),
					"participant_id": media.ParticipantID,
				})
			}
			videoWirePacket++
			frame, complete, recoveryNeeded := videoState.assembler.Push(
				vh.SequenceNumber,
				vh.Marker,
				media.Payload,
			)
			if recoveryNeeded && shouldSendVideoPLI(lastVideoPLI, vh.Ssrc, time.Now()) {
				packet, feedbackErr := videoRtcp.pictureLossIndication(vh.Ssrc)
				if feedbackErr == nil {
					_, feedbackErr = ch.Send(packet)
				}
				if feedbackErr != nil {
					log.Warn().Err(feedbackErr).Uint32("ssrc", vh.Ssrc).Msg("failed to request video keyframe after RTP loss")
				}
			}
			if complete {
				if videoWireFrame < videoWireFrameLimit {
					e.c.diag.Emit("video_wire", map[string]any{
						"event": "access_unit", "direction": "in", "call_id": callID,
						"frame": videoWireFrame, "ssrc": vh.Ssrc, "rtp_ts": vh.Timestamp,
						"idr": rtp.AUHasIDR(frame), "bytes": len(frame),
					})
				}
				videoWireFrame++
				e.c.diag.Emit("video", map[string]any{"event": "frame", "ssrc": vh.Ssrc, "bytes": len(frame)})
				deliveredParticipantFrame := false
				if call != nil {
					deliveredParticipantFrame = call.dispatchParticipantVideoFrame(ParticipantVideoFrame{
						ParticipantID: media.ParticipantID,
						Sender:        media.UserJID,
						Device:        media.DeviceJID,
						PID:           media.PID,
						HasPID:        media.HasPID,
						SSRC:          vh.Ssrc,
						Orientation:   videoState.orientation,
						AccessUnit:    frame,
					})
				}
				if sink := callVideoSink(call); sink != nil {
					if err := sink.WriteVideo(frame); err != nil {
						log.Warn().Err(err).Uint32("ssrc", vh.Ssrc).Int("bytes", len(frame)).Msg("failed to write WhatsApp video frame to sink")
					} else {
						if videoFrameIn == 0 {
							log.Info().Uint32("ssrc", vh.Ssrc).Int("bytes", len(frame)).Msg("first WhatsApp video frame written to sink")
						}
						videoFrameIn++
					}
				} else if !deliveredParticipantFrame {
					if videoSinkMissing == 0 {
						log.Warn().Uint32("ssrc", vh.Ssrc).Int("bytes", len(frame)).Msg("WhatsApp video frame arrived with no sink attached")
					}
					videoSinkMissing++
				}
			}
			if vidIn++; vidIn == 1 {
				log.Info().Uint32("ssrc", vh.Ssrc).Msg("first video RTP demuxed from relay (NOT VALIDATED)")
				e.c.diag.Emit("meta", map[string]any{"event": "first_video_rtp_in", "call_id": callID, "ssrc": vh.Ssrc})
			}
			continue
		}
		if kind != mediaPayloadAudio {
			log.Debug().Uint8("payload_type", vh.PayloadType).Uint32("ssrc", vh.Ssrc).Msg("dropping unknown RTP payload")
			e.c.diag.Emit("rtp", map[string]any{
				"event": "unknown_payload", "pt": vh.PayloadType, "ssrc": vh.Ssrc,
				"seq": vh.SequenceNumber, "ts": vh.Timestamp,
			})
			continue
		}
		audio, ok := audioReceivers.DecodeAudio(pkt)
		if ok {
			watchdog.notePeerMedia()
		}
		if !ok {
			if unprotectFail++; unprotectFail == 1 {
				log.Warn().Uint32("ssrc", vh.Ssrc).Int("bytes", n).Msg("audio RTP did not match an authenticated active participant")
			}
			e.c.diag.Emit("srtp", map[string]any{"event": "unprotect_failed", "ssrc": vh.Ssrc, "bytes": n})
			continue
		}
		audioReception.Observe(audio.SSRC, vh.SequenceNumber, audio.Timestamp, uint64(time.Now().UnixMilli()), SampleRate)
		e.c.diag.Emit("rtp", map[string]any{
			"event": "in", "ssrc": audio.SSRC, "seq": vh.SequenceNumber,
			"ts": audio.Timestamp, "pt": vh.PayloadType, "marker": vh.Marker,
			"participant_id": audio.ParticipantID, "pid": audio.PID, "has_pid": audio.HasPID,
		})
		e.c.diag.Emit("srtp", map[string]any{
			"event": "frame_authenticated", "ssrc": audio.SSRC, "seq": vh.SequenceNumber,
			"participant_id": audio.ParticipantID, "pid": audio.PID, "has_pid": audio.HasPID,
		})
		e.c.diag.Emit("media_in", map[string]any{
			"seq": vh.SequenceNumber, "samples": len(audio.PCM),
			"pcm_rms": rmsFloat32(audio.PCM), "participant_id": audio.ParticipantID,
		})
		mixedMode := groupMixing.Load()
		playoutLocked := false
		if !mixedMode {
			audioPlayoutMu.Lock()
			playoutLocked = true
			mixedMode = groupMixing.Load()
		}
		if mixedMode {
			audioMixer.Add(audio.ParticipantID, audio.PCM)
		} else {
			_, sink := callPlayerSink(call)
			playoutStarted, playoutErr := audioPlayout.Push(audio.Timestamp, audio.PCM, sink)
			if playoutErr != nil {
				log.Warn().Err(playoutErr).Msg("failed to write timestamp-aligned WhatsApp audio")
			}
			if playoutStarted {
				log.Info().Int("prefill_ms", audioPlayoutPrefillSamples*1000/SampleRate).Msg("started timestamp-aligned inbound audio playout")
			}
		}
		if playoutLocked {
			audioPlayoutMu.Unlock()
		}
		if rtpIn++; rtpIn == 1 {
			log.Info().Msg("first RTP decoded from relay, inbound audio flowing")
			e.c.diag.Emit("meta", map[string]any{"event": "first_rtp_in", "call_id": callID})
			if call != nil {
				call.setPhase(CallPhaseActive)
				if fn := call.onReadyFn(); fn != nil {
					fn()
				}
			}
		}
	}
}

func prepareWasmRelayStreamSSRCs(
	streamSSRCs [9]uint32,
	appDataSSRC uint32,
	random io.Reader,
) ([9]uint32, error) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/0911f20e97b858506a55ee6aa4f6a1ad73f19798/datasheets/group-video-reactions.md#L51-L65
	if random == nil {
		return [9]uint32{}, fmt.Errorf("meowcaller: relay stream SSRC random source is nil")
	}
	used := make(map[uint32]struct{}, len(streamSSRCs)+1)
	for _, ssrc := range streamSSRCs[:6] {
		if ssrc != 0 {
			used[ssrc] = struct{}{}
		}
	}
	if appDataSSRC != 0 {
		used[appDataSSRC] = struct{}{}
	}
	for i := 6; i < len(streamSSRCs); i++ {
		var selected bool
		for range 64 {
			var encoded [4]byte
			if _, err := io.ReadFull(random, encoded[:]); err != nil {
				return [9]uint32{}, fmt.Errorf("meowcaller: generate auxiliary video SSRC: %w", err)
			}
			candidate := binary.LittleEndian.Uint32(encoded[:])
			if candidate == 0 {
				continue
			}
			if _, exists := used[candidate]; exists {
				continue
			}
			streamSSRCs[i] = candidate
			used[candidate] = struct{}{}
			selected = true
			break
		}
		if !selected {
			return [9]uint32{}, fmt.Errorf("meowcaller: generate unique auxiliary video SSRC")
		}
	}
	return streamSSRCs, nil
}

func sendMediaSrtcpReceptionReports(
	sender *mediaSrtcpSender,
	stats rtp.RtcpSenderStats,
	nowMs uint64,
	reports []*rtp.RtcpReceptionReport,
	groupMedia bool,
	send func([]byte) error,
) (int, error) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/bab582d4e799292478ccba2f8a86f2164d4737c3/datasheets/group-media-rtcp-feedback.md#L148-L156
	if sender == nil || send == nil {
		return 0, fmt.Errorf("meowcaller: SRTCP sender or send callback is nil")
	}
	if !groupMedia || len(reports) == 0 {
		var report *rtp.RtcpReceptionReport
		if len(reports) > 0 {
			report = reports[0]
		}
		packet, err := sender.senderReport(stats, nowMs, report)
		if err != nil {
			return 0, err
		}
		return 1, send(packet)
	}
	sent := 0
	for _, report := range reports {
		packet, err := sender.groupSenderReport(stats, nowMs, report)
		if err != nil {
			return sent, err
		}
		if err = send(packet); err != nil {
			return sent, err
		}
		sent++
	}
	return sent, nil
}

func handleGroupAppDataReaction(
	call *Call,
	receiver *appDataReceiver,
	media unprotectedParticipantMedia,
) (bool, error) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/36d54857c74e45ccb08f6444a32d2afa13f20be9/datasheets/group-video-reactions.md#L10-L19
	reaction, ok, err := receiver.receive(media.Payload)
	if err != nil || !ok || call == nil {
		return false, err
	}
	if fn := call.onReactionFn(); fn != nil {
		fn(CallReaction{
			Emoji: reaction.emoji, ParticipantID: media.ParticipantID,
			Sender: media.UserJID, Device: media.DeviceJID,
			PID: media.PID, HasPID: media.HasPID,
			Removed: reaction.emoji == "",
		})
	}
	return true, nil
}

// callPlayerSink returns a Call's current Player and sink, tolerating a nil Call (an
// outbound call may never have had one attached).
func callPlayerSink(call *Call) (*Player, AudioSink) {
	if call == nil {
		return nil, nil
	}
	return call.playerAndSink()
}

// callVideoSink returns a Call's inbound-video sink, tolerating a nil Call.
func callVideoSink(call *Call) VideoSink {
	if call == nil {
		return nil
	}
	return call.videoSinkRef()
}

const defaultVideoRtpStepSamples = 90000 / 30

const (
	videoWirePacketLimit = 120
	videoWireFrameLimit  = 30
)

func videoRtpDurationSamples(duration time.Duration) uint32 {
	if duration <= 0 {
		return defaultVideoRtpStepSamples
	}
	samples := uint32((duration.Nanoseconds()*90000 + int64(time.Second)/2) / int64(time.Second))
	if samples == 0 {
		return defaultVideoRtpStepSamples
	}
	return samples
}

// videoSender packetizes encoded H.264 access units (Annex-B) into PT-97 RTP, E2E-SRTP
// protects them with the video pipeline, and sends them to the relay. The send path is
// fed encoded H.264 (e.g. from the VideoBridge / WebCodecs), not raw frames.
//
// NOT VALIDATED: the video send media path is unproven.
type videoSender struct {
	mu               sync.Mutex
	pipe             *MediaPipeline
	stream           *rtp.VideoRtpStream
	ch               *relayLink
	ssrc             uint32
	callID           string
	frame            uint64
	logged           bool
	active           bool
	sendGated        bool
	keyframeRequired bool
	estimate         *rtp.ReceiverEstimate // inbound video bandwidth ceiling announced on each access unit; nil = none
	holdUntil        time.Time             // frames are dropped until this instant (zero = no hold)
	now              func() time.Time      // clock for the hold; nil = time.Now
	log              zerolog.Logger
	diag             *diag.Recorder
}

// Video send hold: our first video packet must not reach the peer before it has created
// the inbound stream for it, or the call runs on key frames alone.
const (
	videoStartHoldMax                = 2 * time.Second
	videoStartHoldAfterPeerMute      = 150 * time.Millisecond
	videoUpgradeHoldMax              = 3 * time.Second
	videoUpgradeHoldAfterPeerEnabled = 300 * time.Millisecond
)

// defaultRtcpIntervalMs is the sender-report cadence when voip_settings names none.
const defaultRtcpIntervalMs = 1500

func (vs *videoSender) clock() time.Time {
	if vs.now != nil {
		return vs.now()
	}
	return time.Now()
}

// holdFor drops outbound frames for at most max, then resumes on the next key frame.
func (vs *videoSender) holdFor(max time.Duration) {
	// Source of truth: https://github.com/vinikjkkj/zapo/commit/999bd439f8d7ffb1962604dc0f57b9c9a379d26a
	vs.mu.Lock()
	vs.holdUntil = vs.clock().Add(max)
	vs.keyframeRequired = true
	vs.mu.Unlock()
}

// releaseHoldIn shortens an active hold so it ends after d; a longer hold is never
// extended and no hold is created.
func (vs *videoSender) releaseHoldIn(d time.Duration) {
	// Source of truth: https://github.com/vinikjkkj/zapo/commit/999bd439f8d7ffb1962604dc0f57b9c9a379d26a
	vs.mu.Lock()
	defer vs.mu.Unlock()
	if vs.holdUntil.IsZero() {
		return
	}
	if release := vs.clock().Add(d); release.Before(vs.holdUntil) {
		vs.holdUntil = release
	}
}

type mediaSrtcpSender struct {
	mu      sync.Mutex
	keys    srtp.E2eSrtpKeys
	ssrc    uint32
	cname   [rtp.WhatsappRtcpCnameLen]byte
	profile bool
	index   uint32
}

type mediaSrtcpReceiver struct {
	mu   sync.Mutex
	keys srtp.E2eSrtpKeys
}

func newMediaSrtcpReceiver(callKey []byte, peerLID string) (*mediaSrtcpReceiver, error) {
	keys, err := srtp.DeriveE2eSrtcpKeys(callKey, rtp.FormatE2ESrtpParticipantID(peerLID))
	if err != nil {
		return nil, err
	}
	return &mediaSrtcpReceiver{keys: keys}, nil
}

func (r *mediaSrtcpReceiver) rekey(callKey []byte, peerLID string) error {
	keys, err := srtp.DeriveE2eSrtcpKeys(callKey, rtp.FormatE2ESrtpParticipantID(peerLID))
	if err != nil {
		return err
	}
	r.installKeys(keys)
	return nil
}

func (r *mediaSrtcpReceiver) installKeys(keys srtp.E2eSrtpKeys) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/e2e_srtp.rs#L34-L70
	r.mu.Lock()
	r.keys = keys
	r.mu.Unlock()
}

func (r *mediaSrtcpReceiver) unprotect(senderSSRC uint32, packet []byte) ([]byte, uint32, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return srtp.UnprotectSrtcp(&r.keys, senderSSRC, packet)
}

func newMediaSrtcpSender(callKey []byte, selfLID string, ssrc uint32, profile bool) (*mediaSrtcpSender, error) {
	keys, err := srtp.DeriveE2eSrtcpKeys(callKey, rtp.FormatE2ESrtpParticipantID(selfLID))
	if err != nil {
		return nil, err
	}
	var entropy [12]byte
	_, _ = rand.Read(entropy[:])
	return &mediaSrtcpSender{
		keys: keys, ssrc: ssrc, cname: rtp.BuildWhatsappRtcpCname(entropy),
		profile: profile, index: 1,
	}, nil
}

func (s *mediaSrtcpSender) installKeys(keys srtp.E2eSrtpKeys) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/e2e_srtp.rs#L34-L70
	s.mu.Lock()
	s.keys = keys
	s.mu.Unlock()
}

func (s *mediaSrtcpSender) senderReport(stats rtp.RtcpSenderStats, nowMs uint64, report *rtp.RtcpReceptionReport) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	plain := rtp.BuildSenderReportWithSdesAndReception(s.ssrc, &stats, nowMs, &s.cname, report, s.profile)
	packet, err := srtp.ProtectSrtcp(&s.keys, s.ssrc, s.index, plain)
	if err == nil {
		s.index++
	}
	return packet, err
}

func (s *mediaSrtcpSender) groupSenderReport(stats rtp.RtcpSenderStats, nowMs uint64, report *rtp.RtcpReceptionReport) ([]byte, error) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/6e202a6d6ec5a9384bae6ccbe621966edeee6592/datasheets/group-media-rtcp-feedback.md#L53-L75
	s.mu.Lock()
	defer s.mu.Unlock()
	plain := rtp.BuildGroupSenderReport(s.ssrc, &stats, nowMs, report, rtp.RTCPGroupReportExtension{})
	packet, err := srtp.ProtectSrtcp(&s.keys, s.ssrc, s.index, plain)
	if err == nil {
		s.index++
	}
	return packet, err
}

func shouldSendVideoPLI(lastSent map[uint32]time.Time, mediaSSRC uint32, now time.Time) bool {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/e2e_srtp.rs#L34-L70
	if lastSent == nil {
		return false
	}
	if previous, ok := lastSent[mediaSSRC]; ok && now.Sub(previous) < videoPLIInterval {
		return false
	}
	lastSent[mediaSSRC] = now
	return true
}

func (s *mediaSrtcpSender) pictureLossIndication(mediaSSRC uint32) ([]byte, error) {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/41095d4e6ba4610e054e9ede3af1d5e88a83faee/wacore/src/voip/e2e_srtp.rs#L34-L70
	s.mu.Lock()
	defer s.mu.Unlock()
	plain := rtp.BuildPictureLossIndication(s.ssrc, mediaSSRC, s.profile)
	packet, err := srtp.ProtectSrtcp(&s.keys, s.ssrc, s.index, plain[:])
	if err == nil {
		s.index++
	}
	return packet, err
}

func (s *mediaSrtcpSender) receiverEstimatedMaxBitrate(mediaSSRC, bps uint32) ([]byte, error) {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/3c594911144e09951bd58f084f40162145bde9cc/packages/voip-media/src/call/WaCallMediaPlane.ts#L2010-L2036
	s.mu.Lock()
	defer s.mu.Unlock()
	plain := rtp.BuildReceiverEstimatedMaxBitrate(s.ssrc, mediaSSRC, bps)
	packet, err := srtp.ProtectSrtcp(&s.keys, s.ssrc, s.index, plain[:])
	if err == nil {
		s.index++
	}
	return packet, err
}

// keyFrameHasSPSBeforeIDR reports whether an SPS precedes the first IDR slice.
func keyFrameHasSPSBeforeIDR(nalus [][]byte) bool {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/3c594911144e09951bd58f084f40162145bde9cc/packages/voip-media/src/media/h264.ts#L60-L68
	sps := false
	for _, n := range nalus {
		switch n[0] & 0x1f {
		case 7:
			sps = true
		case 5:
			return sps
		}
	}
	return false
}

func (vs *videoSender) protectAccessUnit(au []byte, duration time.Duration) [][]byte {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	return vs.protectAccessUnitLocked(au, duration)
}

func (vs *videoSender) protectAccessUnitLocked(au []byte, duration time.Duration) [][]byte {
	if !vs.active || vs.sendGated {
		return nil
	}
	if !vs.holdUntil.IsZero() {
		if vs.clock().Before(vs.holdUntil) {
			return nil
		}
		vs.holdUntil = time.Time{}
	}
	idr := rtp.AUHasIDR(au)
	if vs.keyframeRequired && !idr {
		return nil
	}
	nalus := rtp.SplitAnnexB(au)
	var packedAccessUnit []byte
	kept := make([][]byte, 0, len(nalus))
	for _, n := range nalus {
		if len(n) == 0 || n[0]&0x1f == 9 {
			continue
		}
		kept = append(kept, n)
		if len(packedAccessUnit) > 0 {
			packedAccessUnit = append(packedAccessUnit, 0, 0, 0, 1)
		}
		packedAccessUnit = append(packedAccessUnit, n...)
	}
	if len(packedAccessUnit) == 0 {
		return nil
	}
	// A key frame travels as one unit: every NAL unit in a STAP-A when it fits the payload
	// budget, else the complete Annex-B access unit fragmented as one RTP NAL unit (FU-A
	// typed SPS with the inner start codes kept).
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/3c594911144e09951bd58f084f40162145bde9cc/packages/voip-media/src/media/h264.ts#L22-L57
	var payloads [][]byte
	if idr && keyFrameHasSPSBeforeIDR(kept) {
		if stap := rtp.PackageH264STAPA(kept); stap != nil {
			payloads = [][]byte{stap}
		}
	}
	if payloads == nil {
		payloads = rtp.PackageH264NALU(packedAccessUnit)
	}
	captureWire := vs.frame < videoWireFrameLimit
	if captureWire {
		vs.diag.Emit("video_wire", map[string]any{
			"event": "access_unit", "direction": "out", "call_id": vs.callID,
			"frame": vs.frame, "ssrc": vs.ssrc, "idr": idr, "bytes": len(au),
			"duration_ms": duration.Milliseconds(),
		})
	}
	vs.stream.SetTimestampStride(videoRtpDurationSamples(duration))
	if vs.estimate != nil {
		vs.stream.SetReceiverEstimate(vs.estimate.Ceiling())
	}
	mediaFrameInfo := rtp.VideoMediaFrameInfoDelta
	if idr {
		mediaFrameInfo = rtp.VideoMediaFrameInfoIDR
	}
	packets := make([][]byte, 0, len(payloads))
	for i, payload := range payloads {
		header := vs.stream.NextPacket(i == len(payloads)-1, mediaFrameInfo)
		packet, err := vs.pipe.ProtectRTP(&header, payload)
		if err == nil {
			packets = append(packets, packet)
			if captureWire {
				headerBytes := rtp.EncodeRtpHeader(&header)
				_, extension, _ := rtp.RtpExtensionProfileAndData(headerBytes)
				vs.diag.Emit("video_wire", map[string]any{
					"event": "packet", "direction": "out", "call_id": vs.callID,
					"frame": vs.frame, "packet": i, "ssrc": header.Ssrc,
					"seq": header.SequenceNumber, "rtp_ts": header.Timestamp, "marker": header.Marker,
					"header_hex":    hex.EncodeToString(headerBytes),
					"extension_hex": hex.EncodeToString(extension),
					"payload_bytes": len(payload), "protected_bytes": len(packet),
				})
			}
		}
	}
	if len(packets) > 0 && idr {
		vs.keyframeRequired = false
	}
	return packets
}

func (vs *videoSender) enable(sendGated bool) {
	vs.mu.Lock()
	needsRecovery := !vs.active || (vs.sendGated && !sendGated)
	vs.active = true
	vs.sendGated = sendGated
	vs.keyframeRequired = vs.keyframeRequired || needsRecovery
	vs.mu.Unlock()
}

func (vs *videoSender) disable() {
	vs.mu.Lock()
	vs.active = false
	vs.sendGated = false
	vs.keyframeRequired = true
	vs.mu.Unlock()
}

func (vs *videoSender) requestKeyframe() {
	vs.mu.Lock()
	vs.keyframeRequired = true
	vs.mu.Unlock()
}

// send fragments one Annex-B access unit into PT-97 RTP packets (marker on the last) and
// sends them to the relay.
func (vs *videoSender) send(au []byte, duration time.Duration) {
	if vs == nil || len(au) == 0 {
		return
	}
	vs.mu.Lock()
	defer vs.mu.Unlock()
	if vs.ch == nil {
		return
	}
	packets := vs.protectAccessUnitLocked(au, duration)
	if len(packets) == 0 {
		return
	}
	sent := 0
	wireBytes := 0
	for _, pkt := range packets {
		if _, err := vs.ch.Send(pkt); err != nil {
			return
		}
		sent++
		wireBytes += len(pkt)
	}
	frame := vs.frame
	if sent > 0 {
		vs.frame++
		if frame < 10 || frame%30 == 0 {
			vs.diag.Emit("video_out", map[string]any{
				"event": "frame", "call_id": vs.callID, "frame": frame,
				"ssrc": vs.ssrc, "rtp_ts": vs.pipe.SenderStats().RtpTimestamp,
				"packets": sent, "access_unit_bytes": len(au),
				"wire_bytes": wireBytes, "duration_ms": duration.Milliseconds(),
				"duration_samples": videoRtpDurationSamples(duration),
			})
		}
	}
	if sent > 0 && !vs.logged {
		vs.logged = true
		vs.log.Info().
			Int("packets", sent).
			Uint32("ssrc", vs.ssrc).
			Msg("first video RTP sent to relay, outbound video flowing")
	}
}

// rmsFloat32 returns the root-mean-square level of a PCM frame, a cheap loudness
// metric for the media diagnostic streams (avoids inlining raw float32 PCM).
func rmsFloat32(f []float32) float64 {
	if len(f) == 0 {
		return 0
	}
	var sum float64
	for _, s := range f {
		sum += float64(s) * float64(s)
	}
	return math.Sqrt(sum / float64(len(f)))
}
