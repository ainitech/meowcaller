package meowcaller

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/purpshell/meowcaller/signaling"
	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// engine is the internal media + signaling engine behind Client/Call. It owns the
// whatsmeow event wiring (offer / preaccept / accept / relaylatency / mute_v2 / ack /
// terminate), the low-level <ack>/<call> node interception, the relay election and the
// per-frame media loop (encode a Player's frames out, decode the peer's frames into a
// sink). This is where the orchestration formerly hand-rolled in examples/cli has been
// lifted to; Client and Call are the public face over it.
type engine struct {
	c *Client

	mu              sync.Mutex
	calls           map[string]*engineCall // keyed by call-id
	sendCallNode    func(context.Context, waBinary.Node) error
	requestCallNode func(context.Context, waBinary.Node, string) (*waBinary.Node, error)
	rawCallHookErr  error
	// decryptCallKey decrypts a call <enc> node under our Signal session; tests replace it.
	decryptCallKey func(ctx context.Context, enc *waBinary.Node, from types.JID, ts time.Time) ([]byte, error)
}

// engineCall is the engine's per-call state: the public Call handle plus the inputs
// needed to bring media up (the decrypted callKey and the relay endpoint, both of
// which can arrive separately), the media goroutine cancel handle, and the deferred
// accept bookkeeping.
type engineCall struct {
	call    *Call
	callKey []byte
	relay   *relayData
	selfLID string
	peerLID string

	creator types.JID // call-creator JID (for accept/relaylatency)
	from    types.JID // the <call> "from" — where stanzas are addressed

	direction         CallDirection
	codec             AudioCodec                   // audio codec for this call, selected from voip_settings (MLow default)
	rtcpIntervalMs    int                          // server RTCP cadence from voip_settings; 0 = compiled default
	audioFramesPerPkt int                          // MLow frames bundled per outbound audio packet (voip_settings rc.maxfpp); 0 = one
	rtcpRembDisabled  bool                         // server turned REMB over RTCP off (voip_settings vid_rc.disable_rtcp_remb)
	peerMuteSeen      bool                         // the peer's first <mute_v2> arrived (it is ready to receive video)
	peerVideoPending  bool                         // we accepted the peer's upgrade; its <video state=1> is still to come
	relayAnnounced    bool                         // our one <relaylatency> naming the relay we are on has gone out
	preacceptSent     bool                         // the callee <preaccept> for this inbound call has gone out
	sentStanzas       map[string]string            // stanza id -> kind (offer/preaccept/accept/relaylatency/transport/terminate/mute_v2) for error acks
	peerDevices       []types.JID                  // the peer devices the outgoing offer was addressed to
	peerCallKey       []byte                       // the callKey the peer's <accept> echoed, when it differs from ours (receive side only)
	callerSignaled    bool                         // the caller-side transport/terminate/mute_v2 after the first peer accept went out
	peerAccepted      bool                         // a peer device accepted this outgoing call; its identity keys the media from here on
	peerAudioSSRC     uint32                       // the peer's audio SSRC learnt from its first packet when it differs from the derived one
	resubscribe       func()                       // re-sends the relay subscription on every open leg; set while the pool runs
	callerPreaccepted bool                         // the caller-side <preaccept> after the offer ack went out
	peerAcceptID      string                       // stanza id of the peer's <call><accept>, for the receipt
	localVideo        bool                         // this client is sending, or has requested to send, video
	videoCaps         *signaling.VideoCapabilities // <video> capability attributes for the offer/accept; nil = defaults
	remoteVideo       bool                         // the peer is sending video to this client
	videoGate         bool                         // outbound upgrade is waiting for peer acceptance
	peerVideoUpgrade  bool                         // the peer's inbound upgrade is waiting for local acceptance
	videoTx           *videoSender                 // video send pipeline, live while media runs
	appDataTx         *appDataSender
	rekeyPeer         func(string) error
	group             bool
	groupUpdate       *groupCallUpdate
	groupReceivers    *participantReceiveRegistry
	groupRawEpoch     []byte
	groupEpochTxID    uint32
	hasGroupEpoch     bool
	started           bool
	cancel            context.CancelFunc // tears down this call's media goroutine
	waitingRoomCancel context.CancelFunc
	inviteSelfDevice  groupCallDevice
	invitePeerDevice  groupCallDevice

	// acceptPending is set by Answer and cleared once the callee <accept> has gone out.
	acceptPending bool
}

// newEngine creates the engine for a Client.
func newEngine(c *Client) *engine {
	e := &engine{c: c, calls: map[string]*engineCall{}}
	if c != nil && c.wa != nil {
		e.sendCallNode = func(ctx context.Context, node waBinary.Node) error {
			return c.wa.DangerousInternals().SendNode(ctx, node)
		}
		e.requestCallNode = func(ctx context.Context, node waBinary.Node, requestID string) (*waBinary.Node, error) {
			di := c.wa.DangerousInternals()
			waiter := di.WaitResponse(requestID)
			defer di.CancelResponse(requestID, waiter)
			if err := di.SendNode(ctx, node); err != nil {
				return nil, err
			}
			select {
			case response := <-waiter:
				if response == nil {
					return nil, errors.New("meowcaller: call request returned no response")
				}
				return response, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return e
}

func (e *engine) requireRawCallAdapter() error {
	// Source of truth: https://github.com/tulir/whatsmeow/blob/e9a033b24933cc8d90fa5ff8991b1268ba80a140/client.go#L110-L120
	if e == nil {
		return errors.New("meowcaller: raw call adapter is unavailable")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.rawCallHookErr != nil {
		return fmt.Errorf("meowcaller: raw call adapter is unavailable: %w", e.rawCallHookErr)
	}
	return nil
}

// onEndFn returns the Call's OnEnd listener under its lock (the field is unexported
// and guarded by Call.mu; same-package engine code reads it through here).
func (c *Call) onEndFn() func(string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.onEnd
}

// onReadyFn returns the Call's OnReady listener under its lock.
func (c *Call) onReadyFn() func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.onReady
}

// playerAndSink returns the Call's current Player and sink under its lock (the engine's
// media loop reads them every frame so a later Subscribe/Receive takes effect live).
func (c *Call) playerAndSink() (*Player, AudioSink) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.player, c.sink
}

// install wires the whatsmeow call event handlers and the <ack>/<call> interception.
// Call before the whatsmeow client connects.
func (e *engine) install() {
	if err := e.installCallAckHook(); err != nil {
		e.mu.Lock()
		e.rawCallHookErr = err
		e.mu.Unlock()
		e.c.log.Error().Err(err).Msg("raw call adapter is unavailable")
	}
	e.c.wa.AddEventHandler(func(evt any) {
		switch ev := evt.(type) {
		case *events.CallOffer:
			e.onOffer(ev)
		case *events.CallPreAccept:
			e.onPreAccept(ev)
		case *events.CallAccept:
			e.onAccept(ev)
		case *events.CallRelayLatency:
			e.onRelay(ev.CallID, ev.Data)
			e.onRelayLatency(ev)
		case *events.CallTransport:
			e.onRelay(ev.CallID, ev.Data)
		case *events.CallTerminate:
			e.onTerminate(ev.CallID, ev.Reason)
		case *events.CallReject:
			e.onReject(ev)
		case *events.UnknownCallEvent:
			e.onUnknownCallEvent(ev.Node)
		}
	})
}

func (e *engine) sendReaction(callID, emoji string) error {
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil || m.call == nil || m.call.State() == CallPhaseEnded {
		e.mu.Unlock()
		return errors.New("meowcaller: call is not active")
	}
	sender := m.appDataTx
	e.mu.Unlock()
	if sender == nil {
		return errAppDataUnavailable
	}
	return sender.sendReaction(emoji)
}

// entry returns (creating if needed) the per-call state for callID.
func (e *engine) entry(callID string) *engineCall {
	if e.calls[callID] == nil {
		e.calls[callID] = &engineCall{}
	}
	return e.calls[callID]
}

// lookup returns the per-call state for callID, or nil.
func (e *engine) lookup(callID string) *engineCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls[callID]
}

func (e *engine) callIsVideo(callID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.calls[callID]
	return m != nil && (m.localVideo || m.remoteVideo)
}

func (e *engine) callIsSendingVideo(callID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls[callID] != nil && e.calls[callID].localVideo
}

func (e *engine) callIsReceivingVideo(callID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls[callID] != nil && e.calls[callID].remoteVideo
}

func (e *engine) transmitCallNode(ctx context.Context, node waBinary.Node) error {
	if e.sendCallNode == nil {
		return errors.New("meowcaller: call signaling is unavailable")
	}
	return e.sendCallNode(ctx, node)
}

// noteSentStanza remembers which call stanza an id belongs to, so an error <ack> can be
// read against the stanza it answers. The caller holds e.mu.
func (m *engineCall) noteSentStanza(id, kind string) {
	if id == "" {
		return
	}
	if m.sentStanzas == nil {
		m.sentStanzas = make(map[string]string)
	}
	m.sentStanzas[id] = kind
}

// essentialCallStanzas are the stanzas whose rejection by the server means the call cannot
// proceed; an error ack on any other stanza is logged and the call goes on.
var essentialCallStanzas = map[string]bool{"offer": true, "preaccept": true, "accept": true}

// nextRequestID is the stanza id for callee signaling (preaccept/accept): whatsmeow's
// request id when a client is attached, else a random id for tests.
func (e *engine) nextRequestID() string {
	if e.c != nil && e.c.wa != nil {
		return e.c.wa.DangerousInternals().GenerateRequestID()
	}
	return e.nextCallNodeID()
}

func (e *engine) nextCallNodeID() string {
	if e.c != nil && e.c.wa != nil {
		return e.c.wa.GenerateMessageID()
	}
	var id [8]byte
	_, _ = rand.Read(id[:])
	return strings.ToUpper(hex.EncodeToString(id[:]))
}

// sendVideoFrame packetizes one encoded H.264 access unit and sends it to the relay, if a
// video send pipeline is live for the call.
func (e *engine) sendVideoFrame(callID string, au []byte, duration time.Duration) error {
	e.mu.Lock()
	var vs *videoSender
	if m := e.calls[callID]; m != nil {
		vs = m.videoTx
	}
	e.mu.Unlock()
	if vs == nil {
		return errors.New("meowcaller: call has no active video media")
	}
	vs.send(au, duration)
	return nil
}

func (e *engine) transitionVideo(callID string, transition int) error {
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil || m.call == nil || m.call.State() == CallPhaseEnded {
		e.mu.Unlock()
		return errors.New("meowcaller: call is not active")
	}
	to, creator, sender := m.from, m.creator, m.videoTx
	localVideoActive := m.localVideo
	switch transition {
	case signaling.VideoStateUpgradeRequestV2:
		m.localVideo = true
		m.videoGate = true
	case signaling.VideoStateUpgradeAccept:
		if !m.peerVideoUpgrade {
			e.mu.Unlock()
			return errors.New("meowcaller: no pending peer video upgrade")
		}
		m.peerVideoUpgrade = false
		m.peerVideoPending = true
	case signaling.VideoStateStopped:
		m.localVideo = false
		m.videoGate = false
	default:
		e.mu.Unlock()
		return fmt.Errorf("meowcaller: unsupported local video transition %d", transition)
	}
	e.mu.Unlock()
	if sender != nil {
		switch {
		case transition == signaling.VideoStateStopped:
			sender.disable()
		case transition == signaling.VideoStateUpgradeRequestV2:
			sender.enable(true)
		case transition == signaling.VideoStateUpgradeAccept && localVideoActive:
			sender.holdFor(videoUpgradeHoldMax)
		}
	}

	build := func(state int, dec string, orientation *int) waBinary.Node {
		return signaling.BuildVideoStateWithParams(signaling.VideoStateParams{
			CallID: callID, To: to, CallCreator: creator, WrapperID: e.nextCallNodeID(),
			State: state, Dec: dec, DeviceOrientation: orientation,
		})
	}
	send := func(state int, dec string, orientation *int) error {
		return e.transmitCallNode(context.Background(), build(state, dec, orientation))
	}

	var err error
	switch transition {
	case signaling.VideoStateUpgradeRequestV2:
		orientation := 0
		err = send(transition, signaling.VideoDecRequest, &orientation)
	case signaling.VideoStateUpgradeAccept:
		if !localVideoActive {
			orientation := 0
			err = send(signaling.VideoStateStopped, "", &orientation)
		}
		if err == nil {
			err = send(transition, signaling.VideoDecAccept, nil)
		}
	case signaling.VideoStateStopped:
		orientation := 0
		err = send(transition, "", &orientation)
	}
	if err == nil || transition == signaling.VideoStateStopped {
		return err
	}

	e.mu.Lock()
	var currentSender *videoSender
	if current := e.calls[callID]; current == m {
		if transition == signaling.VideoStateUpgradeAccept {
			current.peerVideoUpgrade = true
			current.peerVideoPending = false
		} else {
			current.localVideo = false
			current.videoGate = false
			currentSender = current.videoTx
		}
	}
	e.mu.Unlock()
	if currentSender != nil {
		currentSender.disable()
	}
	return err
}

func (e *engine) setVideoEnabled(callID string, enabled bool) error {
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil || m.call == nil || m.call.State() == CallPhaseEnded {
		e.mu.Unlock()
		return errors.New("meowcaller: call is not active")
	}
	m.localVideo = enabled
	m.videoGate = false
	to, creator, sender := m.from, m.creator, m.videoTx
	peerVideoPending := m.peerVideoPending
	e.mu.Unlock()

	if sender != nil {
		if enabled {
			sender.enable(false)
			if peerVideoPending {
				sender.holdFor(videoUpgradeHoldMax)
			}
		} else {
			sender.disable()
		}
	}
	state, dec := signaling.VideoStateDisabled, ""
	if enabled {
		state, dec = signaling.VideoStateEnabled, signaling.VideoStateDecH264
	}
	node := signaling.BuildVideoStateWithParams(signaling.VideoStateParams{
		CallID: callID, To: to, CallCreator: creator, WrapperID: e.nextCallNodeID(),
		State: state, Dec: dec,
	})
	err := e.transmitCallNode(context.Background(), node)
	if err == nil || !enabled {
		return err
	}

	e.mu.Lock()
	if current := e.calls[callID]; current == m {
		current.localVideo = false
	}
	e.mu.Unlock()
	if sender != nil {
		sender.disable()
	}
	return err
}

func (e *engine) setVideoOrientation(callID string, orientation int) error {
	if orientation < 0 || orientation > 3 {
		return fmt.Errorf("meowcaller: video orientation %d is outside 0..3", orientation)
	}
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil || m.call == nil || m.call.State() == CallPhaseEnded || !m.localVideo {
		e.mu.Unlock()
		return errors.New("meowcaller: call has no active video media")
	}
	to, creator := m.from, m.creator
	e.mu.Unlock()
	node := signaling.BuildVideoStateWithParams(signaling.VideoStateParams{
		CallID: callID, To: to, CallCreator: creator, WrapperID: e.nextCallNodeID(),
		State: signaling.VideoStateEnabled, DeviceOrientation: &orientation,
	})
	return e.transmitCallNode(context.Background(), node)
}

// placeCall resolves target to a LID, builds and sends the <offer>, registers the Call,
// and returns it; media starts when the peer answers and the relay endpoint arrives.
func (e *engine) placeCall(ctx context.Context, target string, opts CallOptions) (*Call, error) {
	cli := e.c.wa
	self := cli.Store.GetLID()
	if self.IsEmpty() {
		return nil, errors.New("meowcaller: no own LID on this session")
	}
	peerLID, err := resolvePeerLID(ctx, cli, target)
	if err != nil {
		return nil, err
	}
	e.c.log.Info().Str("peer_lid", peerLID.String()).Str("self_lid", self.String()).Msg("resolved peer LID")

	devices, err := cli.GetUserDevices(ctx, []types.JID{peerLID})
	if err != nil {
		return nil, fmt.Errorf("device discovery: %w", err)
	}
	if len(devices) == 0 {
		return nil, fmt.Errorf("peer %s has no devices (unreachable / not on WhatsApp)", peerLID)
	}

	var callKey [32]byte
	if _, err := rand.Read(callKey[:]); err != nil {
		return nil, err
	}
	// A device whose Signal session cannot be set up is left out of the offer and the
	// call goes to the rest, as whatsmeow does for messages; only no device at all fails.
	// Source of truth: https://github.com/tulir/whatsmeow/blob/e9a033b24933cc8d90fa5ff8991b1268ba80a140/send.go#L1326-L1345
	deviceKeys := make([]signaling.OfferDeviceKey, 0, len(devices))
	offered := make([]types.JID, 0, len(devices))
	needIdentity := false
	for _, dev := range devices {
		ct, encType, ni, err := encryptCallKeyForDevice(ctx, cli, dev, callKey[:])
		if err != nil {
			e.c.log.Warn().Err(err).Str("device", dev.String()).Msg("offer: callKey encryption failed for a peer device; leaving it out")
			e.c.diag.Emit("meta", map[string]any{"event": "offer_device_skipped", "device": dev.String(), "error": err.Error()})
			continue
		}
		needIdentity = needIdentity || ni
		deviceKeys = append(deviceKeys, signaling.OfferDeviceKey{DeviceJid: dev, Ciphertext: ct, EncType: encType})
		offered = append(offered, dev)
	}
	if len(deviceKeys) == 0 {
		return nil, fmt.Errorf("encrypt callKey: no peer device of %s could be addressed", peerLID)
	}
	devices = offered

	// pkmsg offers must carry our signed device identity so the peer can verify the new
	// session; the server drops the offer (no ack) otherwise.
	var deviceIdentity []byte
	if needIdentity {
		deviceIdentity, err = proto.Marshal(cli.Store.Account)
		if err != nil {
			return nil, fmt.Errorf("marshal device identity: %w", err)
		}
	}

	// No trust-contact token in the offer: the working web client sends none, and the one
	// build that sent ours as <tctoken> never rang on the peer.
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/wa/socket.go#L94-L96
	callID := newCallID()
	offer := signaling.BuildOffer(&signaling.OfferParams{
		CallID:         callID,
		To:             peerLID,
		CallCreator:    self,
		DeviceKeys:     deviceKeys,
		Capability:     signaling.CapabilityOffer,
		DeviceIdentity: deviceIdentity,
		Video:          opts.Video,
		VideoCaps:      opts.VideoCaps,
	})
	// The builder leaves the <call> stanza id to the I/O layer; without it the server
	// can't route/ack the offer, so it never reaches the callee.
	offerID := cli.GenerateMessageID()
	offer.Attrs["id"] = offerID

	call := &Call{eng: e, id: callID, peer: peerLID, phase: CallPhaseCalling}

	e.mu.Lock()
	m := e.entry(callID)
	m.call = call
	m.callKey = callKey[:]
	m.selfLID = self.String()
	m.peerLID = peerLID.String()
	m.creator = self
	m.from = peerLID
	m.peerDevices = append([]types.JID(nil), devices...)
	m.direction = CallDirectionOutgoing
	m.noteSentStanza(offerID, "offer")
	m.localVideo = opts.Video
	m.remoteVideo = opts.Video
	m.videoCaps = opts.VideoCaps
	m.inviteSelfDevice = groupCallDevice{
		JID: self, CapabilityVersion: 1,
		Capability: append([]byte(nil), signaling.CapabilityOffer...),
	}
	e.mu.Unlock()

	e.c.diag.Emit("keying", map[string]any{
		"call_id": callID, "direction": "out", "self_lid": self.String(),
		"peer_lid": peerLID.String(), "device_count": len(deviceKeys),
		"call_key_hex": hex.EncodeToString(callKey[:]),
	})

	if err := cli.DangerousInternals().SendNode(ctx, offer); err != nil {
		return nil, fmt.Errorf("send offer: %w", err)
	}
	e.c.log.Info().Str("call_id", callID).Bool("video", opts.Video).Msg("offer sent; media starts when the relay endpoint arrives")
	e.c.diag.Emit("meta", map[string]any{"event": "offer_sent", "call_id": callID, "peer_lid": peerLID.String(), "direction": "out", "video": opts.Video})
	return call, nil
}

// onOffer handles an inbound <offer> event: it decrypts the callKey, captures any relay
// data, registers the Call in the Ringing phase, sends the <preaccept> eagerly (a
// preparation step, independent of the later Answer/Reject), and fires the
// OnIncomingCall listener. Only the <accept> waits for Answer.
func (e *engine) onOffer(ev *events.CallOffer) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/33854919e64bdd4b053054ac9764d8fc63027b57/datasheets/voip-group-invite-accept.md#L28-L40
	groupSnapshot, isGroup, groupErr := signaling.ParseGroupInviteSnapshot(ev.Data)
	if groupErr != nil {
		e.c.log.Warn().Err(groupErr).Str("call_id", ev.CallID).Msg("parse inbound group offer failed")
		return
	}
	if isGroup {
		e.onGroupOffer(ev, groupCallUpdateFromSignaling(*groupSnapshot))
		return
	}

	// A "call ended" notification arrives offer-shaped, carrying is_call_ended/
	// terminate_reason (e.g. accepted_elsewhere). It is not a live call — engaging it
	// (preaccept/accept) just earns an "accept error 500". Ignore it.
	oag := ev.Data.AttrGetter()
	if oag.OptionalString("is_call_ended") == "1" || oag.OptionalString("terminate_reason") != "" {
		e.c.log.Warn().Str("call_id", ev.CallID).Msg("ignoring already-ended offer; not a live call")
		return
	}

	callKey, err := decryptInboundCallKey(context.Background(), e.c.wa, ev)
	if err != nil {
		e.c.log.Warn().Err(err).Str("call_id", ev.CallID).Msg("decrypt callKey failed")
		return
	}
	e.c.log.Info().Int("key_bytes", len(callKey)).Str("call_id", ev.CallID).Msg("decrypted inbound callKey")
	e.c.diag.Emit("keying", map[string]any{
		"call_id": ev.CallID, "direction": "in", "from": ev.From.String(),
		"call_key_hex": hex.EncodeToString(callKey),
	})

	peer := ev.CallCreator
	if peer.IsEmpty() {
		peer = ev.From
	}
	e.c.diag.Emit("meta", map[string]any{
		"event": "offer_received", "call_id": ev.CallID,
		"from": ev.From.String(), "peer": peer.String(),
	})
	call := &Call{eng: e, id: ev.CallID, peer: peer, phase: CallPhaseRinging}

	e.mu.Lock()
	m := e.entry(ev.CallID)
	m.call = call
	m.callKey = callKey
	m.selfLID = e.c.wa.Store.GetLID().String()
	m.peerLID = peer.String()
	m.creator = ev.CallCreator
	m.from = ev.From
	m.direction = CallDirectionIncoming
	// A <video> child marks a call that starts with both video directions enabled.
	isVideo := signaling.OfferHasVideo(ev.Data)
	m.localVideo = isVideo
	m.remoteVideo = isVideo
	m.inviteSelfDevice = groupCallDevice{
		JID: e.c.wa.Store.GetLID(), CapabilityVersion: 1,
		Capability: append([]byte(nil), signaling.CapabilityOffer...),
	}
	if device, ok := inviteDeviceCapability(ev.From, ev.Data); ok {
		m.invitePeerDevice = device
	}
	if r := findRelay(ev.Data); r != nil {
		m.relay = parseRelayData(r)
		if !m.relay.peerJID.IsEmpty() {
			m.peerLID = m.relay.peerJID.String()
		}
	}
	e.applyVoipSettingsCodec(m, ev.Data, ev.CallID)
	e.mu.Unlock()
	if isVideo {
		e.c.log.Info().Str("call_id", ev.CallID).Msg("inbound call advertises video")
	}

	// Preaccept eagerly: it is a preparation step, done independently of the later
	// Answer/Reject decision. It keeps the offer alive and joins the relay election while
	// the integrator decides — even a call the user goes on to decline has usually already
	// been preaccepted.
	if err := e.sendPreaccept(ev.CallID, ev.From, ev.CallCreator, isVideo); err != nil {
		e.c.log.Warn().Err(err).Str("call_id", ev.CallID).Msg("preaccept failed")
	}

	if fn := e.c.incomingCallHandler(); fn != nil {
		fn(call)
	}
}

func (e *engine) onGroupOffer(ev *events.CallOffer, update groupCallUpdate) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/33854919e64bdd4b053054ac9764d8fc63027b57/datasheets/voip-group-invite-accept.md#L28-L40
	peer := ev.CallCreator
	if peer.IsEmpty() {
		peer = ev.From
	}
	call := &Call{eng: e, id: ev.CallID, peer: peer, phase: CallPhaseRinging}
	isVideo := signaling.OfferHasVideo(ev.Data)
	e.mu.Lock()
	m := e.entry(ev.CallID)
	m.call = call
	m.selfLID = e.c.wa.Store.GetLID().String()
	m.peerLID = peer.String()
	m.creator = ev.CallCreator
	if m.creator.IsEmpty() {
		m.creator = peer
	}
	m.from = types.NewJID(ev.CallID, "call")
	m.direction = CallDirectionIncoming
	m.group = true
	m.localVideo = isVideo
	m.remoteVideo = isVideo
	creator := m.creator
	e.mu.Unlock()
	e.applyGroupUpdate(update)

	preaccept, err := signaling.BuildActiveGroupPreaccept(
		ev.CallID,
		creator,
		e.nextCallNodeID(),
		isVideo,
	)
	if err != nil {
		e.c.log.Warn().Err(err).Str("call_id", ev.CallID).Msg("build group preaccept failed")
		return
	}
	if err = e.transmitCallNode(context.Background(), preaccept); err != nil {
		e.c.log.Warn().Err(err).Str("call_id", ev.CallID).Msg("send group preaccept failed")
		return
	}
	e.c.log.Info().Str("call_id", ev.CallID).Bool("video", isVideo).Msg("active group invite preaccepted")
	if fn := e.c.incomingCallHandler(); fn != nil {
		fn(call)
	}
}

// sendPreaccept sends the <preaccept> for an inbound call — a preparation step done
// eagerly when the offer arrives (see onOffer), independent of the later Answer/Reject
// decision. Video calls also advertise the H.264 decoder before the final accept.
func (e *engine) sendPreaccept(callID string, to, creator types.JID, video bool) error {
	wrapperID := e.nextRequestID()
	pre := signaling.BuildPreaccept(
		callID,
		to,
		creator,
		wrapperID,
		[]string{"16000"},
		video,
	)
	if err := e.transmitCallNode(context.Background(), pre); err != nil {
		return fmt.Errorf("send preaccept: %w", err)
	}
	e.mu.Lock()
	if m := e.calls[callID]; m != nil {
		m.preacceptSent = true
		m.noteSentStanza(wrapperID, "preaccept")
	}
	e.mu.Unlock()
	e.c.log.Info().Str("call_id", callID).Msg("preaccept sent")
	return nil
}

// preaccept sends the callee <preaccept> for an inbound call that has not yet been
// answered, once. The engine already sends it when the offer arrives; this covers a send
// that failed then, and lets an integrator assert the device is ringing before deciding.
func (e *engine) preaccept(c *Call) error {
	m := e.lookup(c.id)
	if m == nil {
		return fmt.Errorf("meowcaller: unknown call %s", c.id)
	}
	e.mu.Lock()
	sent := m.preacceptSent
	direction, to, creator, video := m.direction, m.from, m.creator, m.localVideo || m.remoteVideo
	e.mu.Unlock()
	if sent {
		return nil
	}
	if direction != CallDirectionIncoming {
		return errors.New("meowcaller: preaccept is for inbound calls")
	}
	if phase := c.State(); phase != CallPhaseRinging {
		return fmt.Errorf("meowcaller: cannot preaccept a call in phase %v", phase)
	}
	return e.sendPreaccept(c.id, to, creator, video)
}

// answer accepts an inbound call: it sends the <accept> at once and brings media up. The
// <preaccept> was already sent eagerly when the offer arrived. The server answers the
// accept with <transport> and <mute_v2>; an accept sent after the caller's first mute_v2
// is refused with error 500, so the accept never waits for that stanza. Media comes up
// once callKey+relay are both known.
func (e *engine) answer(c *Call, opts AnswerOptions) error {
	m := e.lookup(c.id)
	if m == nil {
		return fmt.Errorf("meowcaller: unknown call %s", c.id)
	}
	if m.group {
		// Source of truth: https://github.com/purpshell/meowcaller/blob/676ebee3eca513b5348fab36cae5c560cc791238/datasheets/voip-group-invite-accept.md#L26-L45
		accept, err := signaling.BuildActiveGroupAccept(c.id, m.creator, e.nextCallNodeID())
		if err != nil {
			return err
		}
		if err = e.transmitCallNode(context.Background(), accept); err != nil {
			return fmt.Errorf("meowcaller: send group accept: %w", err)
		}
		c.setPhase(CallPhaseConnecting)
		e.maybeStartMedia(c.id)
		return nil
	}
	e.mu.Lock()
	m.acceptPending = true
	m.videoCaps = opts.VideoCaps
	to, creator := m.from, m.creator
	e.mu.Unlock()

	c.setPhase(CallPhaseConnecting)
	// Source of truth: AstraCalls wire trace, 2026-12-06 (accept at +3050 ms, before the
	// caller's mute_v2 at +3876 ms; the server answers the accept with transport+mute_v2).
	e.sendAccept(c.id, to, creator)
	e.maybeStartMedia(c.id)
	return nil
}

// sendAccept sends the callee <accept> (once): a single audio rate, the callKey echoed
// back encrypted for the caller's device, and no capability (capability+both-rates fails).
// The WA Web metadata (abtest bucket list) is left out, as the callee trace that connects
// on a Cloud API coexistence number has none.
func (e *engine) sendAccept(callID string, to, creator types.JID) {
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil || !m.acceptPending {
		e.mu.Unlock()
		return
	}
	isVideo := m.localVideo || m.remoteVideo
	videoCaps := m.videoCaps
	callKey := append([]byte(nil), m.callKey...)
	m.acceptPending = false
	e.mu.Unlock()

	// Echo the callKey to the caller's device, encrypted as in the offer: the server
	// refused an accept without it with error 500 on a Cloud API coexistence number.
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/main/internal/voip/signaling/signaling_build.go
	var deviceKey *signaling.OfferDeviceKey
	var deviceIdentity []byte
	if e.c.wa != nil && len(callKey) > 0 {
		target := to
		if target.IsEmpty() {
			target = creator
		}
		ciphertext, encType, needIdentity, err := encryptCallKeyForDevice(context.Background(), e.c.wa, target, callKey)
		switch {
		case err != nil:
			// The accept still goes out, without the echo, rather than never.
			e.c.log.Warn().Err(err).Str("call_id", callID).Msg("accept: encrypting the callKey echo failed; sending without it")
		default:
			deviceKey = &signaling.OfferDeviceKey{DeviceJid: target, Ciphertext: ciphertext, EncType: encType}
			if needIdentity {
				deviceIdentity, err = proto.Marshal(e.c.wa.Store.Account)
				if err != nil {
					e.c.log.Warn().Err(err).Str("call_id", callID).Msg("accept: marshal device identity failed; sending without it")
					deviceIdentity = nil
				}
			}
		}
	}

	accept := signaling.BuildAccept(&signaling.AcceptParams{
		CallID: callID, To: to, CallCreator: creator,
		AudioRates:     []string{"16000"},
		Video:          isVideo,
		VideoCaps:      videoCaps,
		DeviceKey:      deviceKey,
		DeviceIdentity: deviceIdentity,
	})
	acceptID := e.nextRequestID()
	accept.Attrs["id"] = acceptID
	e.mu.Lock()
	if current := e.calls[callID]; current != nil {
		current.noteSentStanza(acceptID, "accept")
	}
	e.mu.Unlock()
	if err := e.transmitCallNode(context.Background(), accept); err != nil {
		e.c.log.Error().Err(err).Str("call_id", callID).Msg("send accept failed")
		return
	}
	e.c.log.Info().Str("call_id", callID).Bool("video", isVideo).Msg("accepted")

	// The official clients announce their microphone state right after the accept; the
	// peer acts on it and treats the device as ready to receive audio.
	// Source of truth: https://github.com/vinikjkkj/zapo/commit/79148618ca3469474fe4773ee677c8fa99b17d58
	mute := signaling.BuildMuteV2(callID, to, creator, "0")
	muteID := e.nextCallNodeID()
	mute.Attrs["id"] = muteID
	e.mu.Lock()
	if current := e.calls[callID]; current != nil {
		current.noteSentStanza(muteID, "mute_v2")
	}
	e.mu.Unlock()
	if err := e.transmitCallNode(context.Background(), mute); err != nil {
		e.c.log.Warn().Err(err).Str("call_id", callID).Msg("post-accept mute_v2 failed")
	}
}

// callerPostAccept is what the caller tells the network right after the peer's first accept.
type callerPostAccept struct {
	callID       string
	to           types.JID // the device that accepted
	peer         types.JID // the peer's bare user JID (the terminate's <call to>)
	creator      types.JID
	accepting    types.JID   // the accepting device as a LID, when it could be told apart
	otherDevices []types.JID // offer destinations that did not accept
	acceptID     string      // stanza id of the peer's <accept>; empty = no receipt
	// otherDevicesKnown is false when the accepting device could not be matched against
	// the offer's device list; then no accepted_elsewhere goes out at all.
	otherDevicesKnown bool
}

// nonAnsweringDevices returns the offer's devices other than the one that accepted. Two
// JIDs are the same device when user and device number match; the server form (@lid or
// @s.whatsapp.net) is not compared, so the caller resolves a phone-form accept to its LID
// first. ok is false when the accepting device is empty or is not in the list: the caller
// then cannot tell the accepting device apart and must not send the terminate, since a
// terminate that reaches the accepting device ends the call on Android and silences the
// media on iPhone.
func nonAnsweringDevices(devices []types.JID, accepting types.JID) (others []types.JID, ok bool) {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/callmanager_signaling.go#L145-L156
	if accepting.IsEmpty() {
		return nil, false
	}
	found := false
	for _, device := range devices {
		if device.User == accepting.User && device.Device == accepting.Device {
			found = true
			continue
		}
		others = append(others, device)
	}
	if !found {
		return nil, false
	}
	return others, true
}

// resolvePeerDeviceLID maps a phone-form (@s.whatsapp.net) device JID to its LID through
// the session's LID store, keeping the device number; a LID, or a JID without a mapping,
// comes back unchanged.
func (e *engine) resolvePeerDeviceLID(jid types.JID) types.JID {
	if jid.Server != types.DefaultUserServer || e.c == nil || e.c.wa == nil || e.c.wa.Store == nil || e.c.wa.Store.LIDs == nil {
		return jid
	}
	lid, err := e.c.wa.Store.LIDs.GetLIDForPN(context.Background(), jid.ToNonAD())
	if err != nil || lid.IsEmpty() {
		e.c.log.Debug().Err(err).Msg("no LID mapping for the accepting phone JID")
		return jid
	}
	lid.Device = jid.Device
	return lid
}

// sendCallerPostAccept sends the caller-side stanzas the official clients emit the moment
// the peer accepts: <terminate reason="accepted_elsewhere"> to the peer's other devices so
// they stop ringing, <transport transport-message-type="1" p2p-cand-round="1"> with
// <net medium="2" protocol="0"/> telling the server this call stays on the relay with no
// p2p round, <mute_v2 mute-state="0"> for the microphone, and a <receipt> for the accept
// stanza itself. Without the transport the
// server never forwarded the peer's media to a meowcaller caller: an A/B against AstraCalls
// from the same number to the same peers had meowcaller mute 4/4 and AstraCalls with voice.
func (e *engine) sendCallerPostAccept(p *callerPostAccept) {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/callmanager_signaling.go#L145-L187
	switch {
	case !p.otherDevicesKnown:
		e.c.log.Warn().Str("call_id", p.callID).Str("accept_from", p.to.String()).
			Msg("accepting device not in the offer device list; skipping accepted_elsewhere")
		e.c.diag.Emit("meta", map[string]any{
			"event": "accepted_elsewhere_skipped", "call_id": p.callID,
			"reason": "accepting_device_unknown", "accept_from": p.to.String(),
		})
	case p.accepting.Device == 0:
		// The primary answered. Every traced call without the peer's audio was one where the
		// primary answered and this terminate went out to its companions; the receiving side
		// of the phone kept working, its sending side did not. Until a trace shows otherwise,
		// the companions are left to the server's own timeout.
		e.c.log.Info().Str("call_id", p.callID).Int("companions", len(p.otherDevices)).
			Msg("primary device answered; skipping accepted_elsewhere")
		e.c.diag.Emit("meta", map[string]any{
			"event": "accepted_elsewhere_skipped", "call_id": p.callID,
			"reason": "primary_answered", "accepting_device": p.accepting.String(), "companions": len(p.otherDevices),
		})
	case len(p.otherDevices) == 0:
		e.c.diag.Emit("meta", map[string]any{
			"event": "accepted_elsewhere_skipped", "call_id": p.callID,
			"reason": "single_device", "accepting_device": p.accepting.String(),
		})
	default:
		// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/signaling/signaling_build.go#L171-L182
		reason := "accepted_elsewhere"
		to := p.peer
		if to.IsEmpty() {
			to = p.to.ToNonAD()
		}
		term := signaling.BuildTerminate(&signaling.TerminateParams{
			CallID: p.callID, To: to, CallCreator: p.creator,
			Reason: &reason, TargetDevices: p.otherDevices,
		})
		if e.sendCallerStanza(p.callID, "terminate", term) {
			nonAnswering := make([]string, 0, len(p.otherDevices))
			for _, d := range p.otherDevices {
				nonAnswering = append(nonAnswering, d.String())
			}
			e.c.diag.Emit("meta", map[string]any{
				"event": "accepted_elsewhere_sent", "call_id": p.callID,
				"accepting_device": p.accepting.String(), "non_answering": nonAnswering,
			})
		}
	}

	round, msgType := "1", "1"
	transport := signaling.BuildTransport(&signaling.TransportParams{
		CallID: p.callID, To: p.to, CallCreator: p.creator,
		P2PCandRound: &round, TransportMessageType: &msgType,
	})
	if e.sendCallerStanza(p.callID, "transport", transport) {
		e.c.diag.Emit("meta", map[string]any{"event": "caller_transport_sent", "call_id": p.callID})
	}

	mute := signaling.BuildMuteV2(p.callID, p.to, p.creator, "0")
	e.sendCallerStanza(p.callID, "mute_v2", mute)

	if p.acceptID != "" {
		// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/callmanager_signaling.go#L188-L195
		receipt := signaling.BuildAcceptReceipt(p.to, p.acceptID, p.callID, p.creator, p.creator)
		if err := e.transmitCallNode(context.Background(), receipt); err != nil {
			e.c.log.Warn().Err(err).Str("call_id", p.callID).Msg("accept receipt failed")
		} else {
			e.c.diag.Emit("meta", map[string]any{"event": "accept_receipt_sent", "call_id": p.callID})
		}
	}
}

// sendCallerStanza gives a post-accept caller stanza its id, records it for error acks and
// transmits it; a failure is logged, since none of these stanzas is essential to the call.
func (e *engine) sendCallerStanza(callID, kind string, node waBinary.Node) bool {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/callmanager_signaling.go#L163-L187
	id := e.nextCallNodeID()
	node.Attrs["id"] = id
	e.mu.Lock()
	if current := e.calls[callID]; current != nil {
		current.noteSentStanza(id, kind)
	}
	e.mu.Unlock()
	if err := e.transmitCallNode(context.Background(), node); err != nil {
		e.c.log.Warn().Err(err).Str("call_id", callID).Str("stanza", kind).Msg("post-accept caller stanza failed")
		return false
	}
	e.c.log.Info().Str("call_id", callID).Str("stanza", kind).Msg("sent post-accept caller stanza")
	return true
}

// reject declines an inbound call.
func (e *engine) reject(c *Call) error {
	m := e.lookup(c.id)
	to, creator := c.peer, c.peer
	if m != nil {
		to, creator = m.from, m.creator
	}
	rej := signaling.BuildReject(c.id, to, creator)
	rej.Attrs["id"] = e.nextCallNodeID()
	e.finishCall(c.id, "rejected")
	if err := e.transmitCallNode(context.Background(), rej); err != nil {
		return fmt.Errorf("send reject: %w", err)
	}
	return nil
}

// hangup ends a call (either direction) and tears down its media.
func (e *engine) hangup(c *Call) error {
	return e.terminateCall(c, "hangup")
}

// terminateCall ends the call locally with reason and tells the peer with a <terminate>.
func (e *engine) terminateCall(c *Call, reason string) error {
	m := e.lookup(c.id)
	to, creator := c.peer, c.peer
	if m != nil {
		to, creator = m.from, m.creator
	}
	term := signaling.BuildTerminate(&signaling.TerminateParams{CallID: c.id, To: to, CallCreator: creator})
	term.Attrs["id"] = e.nextCallNodeID()
	e.finishCall(c.id, reason)
	if err := e.transmitCallNode(context.Background(), term); err != nil {
		return fmt.Errorf("send terminate: %w", err)
	}
	return nil
}

// onRelay records relay data from a relaylatency/transport/ack stanza and starts media
// once both the callKey and the relay endpoint are known.
func (e *engine) onRelay(callID string, data *waBinary.Node) {
	r := findRelay(data)
	if r == nil {
		return
	}
	rd := parseRelayData(r)
	var rekeyPeer func(string) error
	var peerLID string
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil {
		e.mu.Unlock()
		return
	}
	m.relay = rd
	selfDevice, peerDevice := relayParticipantDevices(rd, m.selfLID)
	if !selfDevice.IsEmpty() && selfDevice.String() != m.selfLID && !m.started {
		e.c.log.Info().Str("call_id", callID).Str("self_lid", m.selfLID).Str("announced_self", selfDevice.String()).
			Msg("relay ack names our device differently; deriving our SSRCs from the announced device")
		m.selfLID = selfDevice.String()
	}
	if !peerDevice.IsEmpty() && !m.peerAccepted {
		peerLID = peerDevice.String()
		if peerLID != m.peerLID {
			m.peerLID = peerLID
			rekeyPeer = m.rekeyPeer
		}
	}
	selfLID := m.selfLID
	e.mu.Unlock()
	participants := make([]string, 0, len(rd.participants))
	for _, p := range rd.participants {
		participants = append(participants, p.String())
	}
	e.c.diag.Emit("meta", map[string]any{
		"event": "relay_participants", "call_id": callID, "participants": participants,
		"participant_count": len(participants),
		"self_pid_jid":      rd.selfJID.String(), "peer_pid_jid": rd.peerJID.String(),
		"self_lid": selfLID, "peer_lid": peerLID,
	})
	if rekeyPeer != nil {
		if err := rekeyPeer(peerLID); err != nil {
			e.c.log.Warn().Err(err).Str("call_id", callID).Str("peer_lid", peerLID).
				Msg("failed to rekey media to relay-elected peer")
		} else {
			e.c.log.Info().Str("call_id", callID).Str("peer_lid", peerLID).
				Msg("rekeyed media to relay-elected peer")
			e.c.diag.Emit("meta", map[string]any{"event": "relay_peer_rekey", "call_id": callID, "peer_lid": peerLID})
		}
	}
	e.maybeStartMedia(callID)
}

// onRelayLatency records the caller's relay latency report. Nothing is answered:
// WhatsApp reads a received report to feed its relay election and never replies to one,
// and two clients that both answered looped for the whole call. Our own report goes out
// once, from announceRelayLatency, after the relay we dial answers our allocate.
func (e *engine) onRelayLatency(ev *events.CallRelayLatency) {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/3c594911144e09951bd58f084f40162145bde9cc/packages/voip/src/call/WaCallMediaSession.ts#L1150-L1172
	rl := findChild(ev.Data, "relaylatency")
	if rl == nil {
		return
	}
	kids := rl.GetChildren()
	names := make([]string, 0, len(kids))
	for i := range kids {
		if kids[i].Tag == "te" {
			names = append(names, kids[i].AttrGetter().String("relay_name"))
		}
	}
	e.c.log.Debug().Str("call_id", ev.CallID).Strs("relay_names", names).Msg("peer relay latency report recorded; not answered")
}

// announceRelayLatency sends our one <relaylatency> for an inbound call, naming the relay
// this client dials with the server-measured c2r_rtt, once the relay has answered our
// allocate. Naming a relay we never reached makes the caller elect one we are not on. It
// returns false only when a send failed, so the caller may try again on the next answer.
func (e *engine) announceRelayLatency(callID string) bool {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/3c594911144e09951bd58f084f40162145bde9cc/packages/voip/src/call/WaCallMediaSession.ts#L719-L780
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil || m.direction != CallDirectionIncoming || m.relayAnnounced {
		e.mu.Unlock()
		return true
	}
	own, ok := ownRelayLatency(m.relay, true)
	if !ok {
		e.mu.Unlock()
		return true
	}
	m.relayAnnounced = true
	to, creator := m.from, m.creator
	e.mu.Unlock()

	node := signaling.BuildRelayLatency(&signaling.RelayLatencyParams{
		CallID:       callID,
		To:           to,
		CallCreator:  creator,
		LatencyMs:    own.latency,
		RelayName:    own.relayName,
		AddressBytes: own.addr,
	})
	announceID := e.nextCallNodeID()
	node.Attrs["id"] = announceID
	e.mu.Lock()
	if current := e.calls[callID]; current == m {
		current.noteSentStanza(announceID, "relaylatency")
	}
	e.mu.Unlock()
	if err := e.transmitCallNode(context.Background(), node); err != nil {
		e.mu.Lock()
		if current := e.calls[callID]; current == m {
			current.relayAnnounced = false
		}
		e.mu.Unlock()
		e.c.log.Error().Err(err).Str("call_id", callID).Msg("send relaylatency failed")
		return false
	}
	e.c.log.Info().Str("call_id", callID).Str("relay_name", own.relayName).Uint32("c2r_rtt_ms", own.latency).Msg("announced relay latency for the relay we are on")
	return true
}

// onPreAccept records that the peer's device received and started preparing an outgoing call.
func (e *engine) onPreAccept(ev *events.CallPreAccept) {
	m := e.lookup(ev.CallID)
	if m == nil || m.direction != CallDirectionOutgoing {
		return
	}
	if m.call != nil && m.call.State() == CallPhaseCalling {
		m.call.setPhase(CallPhaseRinging)
	}
	if device, ok := inviteDeviceCapability(ev.From, ev.Data); ok {
		e.mu.Lock()
		if current := e.calls[ev.CallID]; current != nil {
			current.invitePeerDevice = device
		}
		e.mu.Unlock()
	}
	e.c.log.Info().
		Str("call_id", ev.CallID).
		Str("from", ev.From.String()).
		Str("platform", ev.RemotePlatform).
		Msg("peer preaccepted outgoing call")
	e.c.diag.Emit("meta", map[string]any{
		"event": "peer_preaccept", "call_id": ev.CallID,
		"from": ev.From.String(), "platform": ev.RemotePlatform,
	})
}

// acceptedCallKey decrypts the callKey the peer's <accept> echoes in its <enc>, or returns
// nil when the accept carries none or it cannot be read. A key that differs from the one we
// offered means the peer encrypts its media under its own copy, so the receive side must
// follow it; the send side keeps ours.
func (e *engine) acceptedCallKey(ev *events.CallAccept) []byte {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/callmanager_signaling.go#L120-L128
	if ev.Data == nil || ev.From.IsEmpty() {
		return nil
	}
	enc := encChild(ev.Data)
	if enc == nil {
		return nil
	}
	decrypt := e.decryptCallKey
	if decrypt == nil {
		if e.c == nil || e.c.wa == nil {
			return nil
		}
		cli := e.c.wa
		decrypt = func(ctx context.Context, enc *waBinary.Node, from types.JID, ts time.Time) ([]byte, error) {
			return decryptCallKeyEnc(ctx, cli, enc, from, ts)
		}
	}
	key, err := decrypt(context.Background(), enc, ev.From, ev.Timestamp)
	if err != nil {
		e.c.log.Debug().Err(err).Str("call_id", ev.CallID).Str("from", ev.From.String()).Msg("accept enc did not decrypt; keeping the offered callKey")
		return nil
	}
	return key
}

// onAccept records that the peer answered an outgoing call. Media may already be running
// from relay allocation, but inbound RTP is still what marks the call ready/active.
func (e *engine) onAccept(ev *events.CallAccept) {
	m := e.lookup(ev.CallID)
	if m == nil || m.direction != CallDirectionOutgoing {
		return
	}
	if m.call != nil && m.call.State() == CallPhaseEnded {
		return
	}
	if m.group {
		// Source of truth: https://github.com/purpshell/meowcaller/blob/676ebee3eca513b5348fab36cae5c560cc791238/datasheets/voip-group-invite-accept.md#L26-L45
		if m.call != nil && m.call.State() < CallPhaseConnecting {
			m.call.setPhase(CallPhaseConnecting)
		}
		if m.call != nil {
			m.call.markPeerAccepted()
		}
		e.c.log.Info().Str("call_id", ev.CallID).Str("from", ev.From.String()).Msg("participant accepted group call")
		e.maybeStartMedia(ev.CallID)
		return
	}
	peerKey := e.acceptedCallKey(ev)
	e.mu.Lock()
	var rekeyPeer func(string) error
	answeringPeer := ev.From.String()
	if current := e.calls[ev.CallID]; current != nil {
		if device, ok := inviteDeviceCapability(ev.From, ev.Data); ok {
			current.invitePeerDevice = device
		}
		e.applyVoipSettingsCodec(current, ev.Data, ev.CallID)
		// The device that accepted is the one that will send media, whatever device the
		// relay ack elected: with a companion connected the ack can name the companion
		// while the primary answers as the bare JID, and keeping the companion left every
		// inbound packet failing authentication (mute as long as the companion stayed
		// paired). First accept wins; later accepts do not move the keys.
		// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/callmanager_signaling.go#L100-L134
		electedPeer := current.peerLID
		switch {
		case ev.From.IsEmpty():
			answeringPeer = current.peerLID
		case current.peerAccepted:
			answeringPeer = current.peerLID
		default:
			current.from = ev.From
			current.peerAccepted = true
		}
		if answeringPeer != "" && answeringPeer != current.peerLID {
			current.peerLID = answeringPeer
			rekeyPeer = current.rekeyPeer
		}
		if peerKey != nil && !bytes.Equal(peerKey, current.callKey) && !bytes.Equal(peerKey, current.peerCallKey) {
			current.peerCallKey = peerKey
			rekeyPeer = current.rekeyPeer
			if answeringPeer == "" {
				answeringPeer = current.peerLID
			}
			e.c.log.Warn().Str("call_id", ev.CallID).Str("from", ev.From.String()).
				Msg("accept echoed a different callKey; the receive side will use the peer's key")
			e.c.diag.Emit("meta", map[string]any{"event": "accept_callkey_differs", "call_id": ev.CallID, "from": ev.From.String()})
		}
		e.c.diag.Emit("meta", map[string]any{
			"event": "accept_peer_election", "call_id": ev.CallID, "accept_from": ev.From.String(),
			"relay_elected": electedPeer, "media_peer": current.peerLID, "rekey": rekeyPeer != nil,
		})
	}
	e.mu.Unlock()
	if rekeyPeer != nil {
		if err := rekeyPeer(answeringPeer); err != nil {
			e.c.log.Warn().Err(err).Str("call_id", ev.CallID).Str("peer_lid", answeringPeer).Msg("failed to rekey media to answering device")
		} else {
			e.c.log.Info().Str("call_id", ev.CallID).Str("peer_lid", answeringPeer).Msg("rekeyed media to answering device")
		}
	} else {
		// The web client re-registers on the relays at every accept, whether or not the
		// device changed: the peer's stream only exists from now on.
		// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/callmanager_signaling.go#L161
		e.mu.Lock()
		var resubscribe func()
		if current := e.calls[ev.CallID]; current != nil {
			resubscribe = current.resubscribe
		}
		e.mu.Unlock()
		if resubscribe != nil {
			resubscribe()
		}
	}
	if m.call != nil && m.call.State() < CallPhaseConnecting {
		m.call.setPhase(CallPhaseConnecting)
	}
	if m.call != nil {
		m.call.markPeerAccepted()
	}
	accepting := e.resolvePeerDeviceLID(ev.From)
	e.mu.Lock()
	var post *callerPostAccept
	if current := e.calls[ev.CallID]; current != nil && !current.callerSignaled {
		current.callerSignaled = true
		post = &callerPostAccept{callID: ev.CallID, to: current.from, creator: current.creator, accepting: accepting, acceptID: current.peerAcceptID}
		if m.call != nil {
			post.peer = m.call.peer
		}
		post.otherDevices, post.otherDevicesKnown = nonAnsweringDevices(current.peerDevices, accepting)
	}
	e.mu.Unlock()
	if post != nil {
		e.sendCallerPostAccept(post)
	}
	e.mu.Lock()
	var holdSender *videoSender
	if current := e.calls[ev.CallID]; current != nil && current.localVideo && !current.videoGate && !current.peerMuteSeen {
		holdSender = current.videoTx
	}
	e.mu.Unlock()
	if holdSender != nil {
		holdSender.holdFor(videoStartHoldMax)
	}
	e.c.log.Info().
		Str("call_id", ev.CallID).
		Str("from", ev.From.String()).
		Str("platform", ev.RemotePlatform).
		Bool("video", m.localVideo || m.remoteVideo).
		Msg("peer accepted outgoing call")
	e.c.diag.Emit("meta", map[string]any{
		"event": "peer_accept", "call_id": ev.CallID,
		"from": ev.From.String(), "platform": ev.RemotePlatform, "video": m.localVideo || m.remoteVideo,
	})
	e.maybeStartMedia(ev.CallID)
}

func inviteDeviceCapability(device types.JID, node *waBinary.Node) (groupCallDevice, bool) {
	// Source of truth: https://github.com/purpshell/meowcaller/blob/1ebd064663ac336ff3d1fc65d9baa974148fe73e/datasheets/voip-group-participant-invite.md#L36-L72
	if device.IsEmpty() {
		return groupCallDevice{}, false
	}
	capability := findChild(node, "capability")
	if capability == nil {
		return groupCallDevice{}, false
	}
	value, ok := capability.Content.([]byte)
	if !ok || len(value) == 0 {
		return groupCallDevice{}, false
	}
	version, err := strconv.ParseUint(capability.AttrGetter().String("ver"), 10, 32)
	if err != nil {
		return groupCallDevice{}, false
	}
	return groupCallDevice{
		JID: device, CapabilityVersion: uint32(version),
		Capability: append([]byte(nil), value...),
	}, true
}

// onReject handles a <reject>. On an inbound call a reject from another device of this
// account (a hosted business device declines every call it is not meant to answer, a
// companion the user dismissed) only says that endpoint declined: the offer keeps ringing
// here until an accept, the caller's terminate or the timeout, so the Call stays
// answerable. Our own reject, and any reject on an outgoing call, end the call as before.
func (e *engine) onReject(ev *events.CallReject) {
	m := e.lookup(ev.CallID)
	if m == nil {
		return
	}
	final := true
	if m.direction == CallDirectionIncoming && e.c.isOwnAccountJID(ev.From) && !e.c.isSelfDevice(ev.From) {
		final = false
	}
	event := &CallRejectEvent{CallID: ev.CallID, From: ev.From, Device: rejectDeviceLabel(ev.From), Final: final}
	e.c.log.Info().
		Str("call_id", ev.CallID).
		Str("from", ev.From.String()).
		Str("device", event.Device).
		Bool("final", final).
		Msg("call reject received")
	e.c.diag.Emit("meta", map[string]any{
		"event": "peer_reject", "call_id": ev.CallID, "from": ev.From.String(), "device": event.Device, "final": final,
	})
	if fn := e.c.callRejectHandler(); fn != nil {
		fn(event)
	}
	if !final {
		return
	}
	e.finishCall(ev.CallID, "rejected")
}

// rlProbe is one relay entry of a relaylatency report.
type rlProbe struct {
	latency   uint32
	relayName string
	addr      []byte
}

// ownRelayLatency is the <te> this client may report: the relay it dials, with the
// server-measured c2r_rtt and that endpoint's own address bytes.
func ownRelayLatency(rd *relayData, inbound bool) (rlProbe, bool) {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/3c594911144e09951bd58f084f40162145bde9cc/packages/voip/src/call/WaCallMediaSession.ts#L755-L769
	if rd == nil {
		return rlProbe{}, false
	}
	ep := getMediaRelayEndpoint(rd, inbound)
	if ep == nil || ep.relayName == "" || len(ep.addrBytes) == 0 {
		return rlProbe{}, false
	}
	return rlProbe{latency: ep.c2rRTTMs, relayName: ep.relayName, addr: ep.addrBytes}, true
}

// applyVoipSettingsCodec finds the <voip_settings> blob under node (an inbound
// <offer> or an outbound call <ack>), parses it, and records the selected audio
// codec on the call. Absent or unparseable settings leave the call on MLow. The
// caller holds e.mu.
func (e *engine) applyVoipSettingsCodec(m *engineCall, node *waBinary.Node, callID string) {
	vsNode := findChild(node, "voip_settings")
	if vsNode == nil {
		return
	}
	content, _ := vsNode.Content.([]byte)
	vs, err := signaling.ParseVoipSettings(content, e.c.log)
	if err != nil {
		e.c.log.Debug().Err(err).Str("call_id", callID).Msg("voip_settings parse failed; keeping mlow")
		return
	}
	m.codec = selectAudioCodec(vs)
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/87dd5b0cdd5e7e0c40b209b3bc7d47b0043d2349/packages/voip-media/src/call/WaCallMediaPlane.ts#L613-L627
	m.rtcpIntervalMs = vs.RtcpIntervalMs
	m.rtcpRembDisabled = vs.DisableRtcpRemb
	m.audioFramesPerPkt = audioFramesPerPacket(vs)
	e.c.log.Info().
		Str("call_id", callID).
		Str("codec", m.codec.String()).
		Bool("use_mlow_codec_v1", vs.UseMlowCodecV1).
		Int("rtcp_interval_ms", vs.RtcpIntervalMs).
		Bool("disable_rtcp_remb", vs.DisableRtcpRemb).
		Int("audio_frames_per_packet", m.audioFramesPerPkt).
		Msg("applied voip_settings")
}

// maxAudioFramesPerPacket is the bundle the official 1:1 client sends at maxfpp 2; more is not sent.
const maxAudioFramesPerPacket = 2

// audioFramesPerPacket is rc.maxfpp capped at two, and one unless frame_ms is our 60 ms.
func audioFramesPerPacket(vs *signaling.VoipSettings) int {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/3c594911144e09951bd58f084f40162145bde9cc/packages/voip/src/call/WaCallMediaSession.ts#L122-L125
	if vs == nil || vs.MaxFramesPerPacket < 2 || vs.FrameMs != 60 {
		return 1
	}
	return maxAudioFramesPerPacket
}

// onCallAck handles an <ack class="call"> node. For an outbound offer the relay
// allocation arrives here (whatsmeow otherwise drops the ack), which is what lets the
// caller bring up media. An error ack tears the call down.
func (e *engine) onCallAck(ack *waBinary.Node) {
	if errCode := ack.AttrGetter().String("error"); errCode != "" {
		e.onCallErrorAck(ack, errCode)
		return
	}
	groupUpdate, isGroup, groupErr := signaling.ParseInitialGroupCallAck(ack)
	if groupErr != nil {
		e.c.log.Warn().Err(groupErr).Msg("parse initial group call ack failed")
		return
	}
	if isGroup {
		// Source of truth: https://github.com/purpshell/meowcaller/blob/7cb6045001dafd2514f53e85cd8c3e419c13adbe/datasheets/voip-initial-group-call.md#L27-L33
		e.applyGroupUpdate(groupCallUpdateFromSignaling(*groupUpdate))
		return
	}
	r := findRelay(ack)
	if r == nil {
		return
	}
	callID := r.AttrGetter().String("call-id")
	if callID == "" {
		return
	}
	e.c.log.Info().Str("call_id", callID).Msg("relay allocation arrived in call ack")
	var preaccept *callerPreaccept
	e.mu.Lock()
	if m := e.calls[callID]; m != nil {
		e.applyVoipSettingsCodec(m, ack, callID)
		if m.direction == CallDirectionOutgoing && !m.group && !m.callerPreaccepted {
			m.callerPreaccepted = true
			preaccept = &callerPreaccept{to: m.from, creator: m.creator, video: m.localVideo || m.remoteVideo}
		}
	}
	e.mu.Unlock()
	if preaccept != nil {
		e.sendCallerPreaccept(callID, preaccept)
	}
	e.onRelay(callID, ack)
}

// callerPreaccept is the caller-side <preaccept> the offer ack triggers.
type callerPreaccept struct {
	to, creator types.JID
	video       bool
}

// sendCallerPreaccept sends the caller's own <preaccept> to the peer right after the offer
// ack, as the official web client does: the peer's device learns the caller is ready before
// it answers. Sent once per call.
func (e *engine) sendCallerPreaccept(callID string, p *callerPreaccept) {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/callmanager_signaling.go#L277-L289
	if err := e.sendPreaccept(callID, p.to, p.creator, p.video); err != nil {
		e.c.log.Warn().Err(err).Str("call_id", callID).Msg("caller preaccept after offer ack failed")
		return
	}
	e.c.diag.Emit("meta", map[string]any{"event": "caller_preaccept_sent", "call_id": callID})
}

// onCallErrorAck handles an <ack class="call" error=…>. The ack id names the stanza it
// answers: an error on the offer, preaccept or accept ends the call, as the server will
// not carry it; an error on anything else (relaylatency, mute_v2, …) is logged with the
// stanza it hit and the call goes on.
func (e *engine) onCallErrorAck(ack *waBinary.Node, errCode string) {
	ag := ack.AttrGetter()
	ackID := ag.String("id")
	callID := ""
	errorAttrs := map[string]any{}
	if en := findChild(ack, "error"); en != nil {
		callID = en.AttrGetter().String("call-id")
		for k, v := range en.Attrs {
			errorAttrs[k] = fmt.Sprint(v)
		}
	}
	kind := ""
	e.mu.Lock()
	if callID == "" {
		for id, m := range e.calls {
			if _, ok := m.sentStanzas[ackID]; ok {
				callID = id
				break
			}
		}
	}
	if m := e.calls[callID]; m != nil {
		kind = m.sentStanzas[ackID]
	}
	e.mu.Unlock()
	event := e.c.log.Warn().
		Str("call_id", callID).
		Str("error_code", errCode).
		Str("ack_id", ackID).
		Str("stanza", kind).
		Interface("error_attrs", errorAttrs)
	e.c.diag.Emit("meta", map[string]any{
		"event": "server_error_ack", "call_id": callID, "error_code": errCode,
		"ack_id": ackID, "stanza": kind, "error_attrs": errorAttrs,
	})
	if kind != "" && !essentialCallStanzas[kind] {
		event.Msg("server rejected a non-essential call stanza; call continues")
		return
	}
	event.Msg("call rejected by server")
	e.finishCall(callID, "server:"+errCode)
}

// onCallRaw sees every raw <call> node before whatsmeow processes it. The caller's
// <mute_v2> is observed here (whatsmeow surfaces no mute event): it releases the video
// send hold and feeds the Call's mute-state listener.
// onCallRaw inspects a raw <call> node before whatsmeow processes it. It returns true when
// it has fully handled the node (including sending the appropriate ack), so the caller skips
// whatsmeow's generic typeless ack.
func (e *engine) onCallRaw(callNode *waBinary.Node) bool {
	kids := callNode.GetChildren()
	if len(kids) == 0 {
		return false
	}
	switch kids[0].Tag {
	case "group_update", "enc_rekey", "waiting_room_update", "user_action", "screen_share":
		// Source of truth: https://github.com/purpshell/meowcaller/blob/36d54857c74e45ccb08f6444a32d2afa13f20be9/datasheets/group-video-reactions.md#L31-L56
		ack, ok := signaling.BuildCallControlAck(callNode, kids[0].Tag)
		if !ok {
			e.c.log.Warn().
				Str("action", kids[0].Tag).
				Msg("call control ack: missing id/from")
		} else if err := e.transmitCallNode(context.Background(), ack); err != nil {
			e.c.log.Warn().
				Err(err).
				Str("action", kids[0].Tag).
				Str("id", ack.AttrGetter().String("id")).
				Msg("send typed call control ack failed")
		}
		e.onUnknownCallEvent(callNode)
		return true
	case "accept":
		// The CallAccept event drops the <call> stanza id; the receipt answering the
		// accept needs it.
		// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/callmanager_signaling.go#L188-L195
		callID := kids[0].AttrGetter().String("call-id")
		acceptID := callNode.AttrGetter().String("id")
		if callID != "" && acceptID != "" {
			e.mu.Lock()
			if m := e.calls[callID]; m != nil && m.direction == CallDirectionOutgoing {
				m.peerAcceptID = acceptID
			}
			e.mu.Unlock()
		}
		return false
	case "mute_v2":
		mv := kids[0].AttrGetter()
		callID := mv.String("call-id")
		if callID == "" {
			return false
		}
		muteState := mv.String("mute-state")
		muted := muteState == "1"
		// The first mute_v2 arrives right after the relaylatency/transport; later ones are
		// in-call mute-state changes (e.g. 1→0).
		e.mu.Lock()
		m := e.calls[callID]
		var holdSender *videoSender
		if m != nil && !m.peerMuteSeen {
			m.peerMuteSeen = true
			holdSender = m.videoTx
		}
		e.mu.Unlock()
		if holdSender != nil {
			holdSender.releaseHoldIn(videoStartHoldAfterPeerMute)
		}
		if m != nil && m.call != nil {
			if fn := m.call.onMuteStateFn(); fn != nil {
				fn(muted)
			}
		}
		e.c.log.Debug().
			Str("call_id", callID).
			Str("mute_state", muteState).
			Bool("muted", muted).
			Msg("mute_v2 observed")
		return false
	case "video":
		// Acknowledge the <video> stanza with type="video" — the mid-call video-upgrade
		// (state=11) acceptance signal. whatsmeow's generic typeless ack does not satisfy the
		// sender, which then cancels the upgrade after ~5s before streaming any video.
		e.ackVideoStanza(callNode)
		e.onVideoStanza(&kids[0])
		return true
	}
	return false
}

// ackVideoStanza sends the typed <ack class="call" type="video"> for an inbound <video>
// <call> node (replicating the real WhatsApp client; whatsmeow would otherwise send a bare
// typeless ack that the peer treats as non-acceptance of a video upgrade).
func (e *engine) ackVideoStanza(callNode *waBinary.Node) {
	ack, ok := signaling.BuildVideoAck(callNode)
	if !ok {
		e.c.log.Warn().Msg("video ack: missing id/from, not acking")
		return
	}
	if err := e.c.wa.DangerousInternals().SendNode(context.Background(), ack); err != nil {
		e.c.log.Warn().Err(err).Str("id", ack.AttrGetter().String("id")).Msg("send video ack failed")
		return
	}
	e.c.log.Debug().Str("id", ack.AttrGetter().String("id")).Msg("sent type=video ack")
}

// onVideoStanza handles an inbound standalone <video> state stanza — the peer's video
// on/off and device orientation — and fires the Call's OnVideoState listener. whatsmeow
// surfaces no event for it (same as mute_v2), so it is intercepted here.
func (e *engine) onVideoStanza(v *waBinary.Node) {
	ag := v.AttrGetter()
	callID := ag.String("call-id")
	if callID == "" {
		return
	}
	state, _ := strconv.Atoi(ag.OptionalString("state"))
	orientation, _ := strconv.Atoi(ag.OptionalString("device_orientation"))
	e.c.log.Debug().Str("call_id", callID).Int("state", state).Int("orientation", orientation).Msg("inbound video state")
	e.mu.Lock()
	m := e.calls[callID]
	if m == nil {
		e.mu.Unlock()
		return
	}
	sender := m.videoTx
	call := m.call
	to, creator := m.from, m.creator
	requestKeyframe := false
	disableSender := false
	enableSender := false
	announceEnabled := false
	releaseHold := false
	switch state {
	case signaling.VideoStateUpgradeRequest, signaling.VideoStateUpgradeRequestV2:
		m.peerVideoUpgrade = true
	case signaling.VideoStateEnabled:
		m.remoteVideo = true
		releaseHold = m.peerVideoPending
		m.peerVideoPending = false
		if m.localVideo && m.videoGate {
			m.videoGate = false
			enableSender = true
			requestKeyframe = true
		}
	case signaling.VideoStateDisabled, signaling.VideoStateStopped:
		m.remoteVideo = false
	case signaling.VideoStateUpgradeAccept:
		m.localVideo = true
		m.videoGate = false
		announceEnabled = true
	case signaling.VideoStateUpgradeReject, signaling.VideoStateUpgradeCancel:
		m.peerVideoUpgrade = false
		if m.videoGate {
			m.localVideo = false
			m.videoGate = false
			disableSender = true
		}
	}
	e.mu.Unlock()
	if announceEnabled {
		orientation := 0
		node := signaling.BuildVideoStateWithParams(signaling.VideoStateParams{
			CallID: callID, To: to, CallCreator: creator, WrapperID: e.nextCallNodeID(),
			State: signaling.VideoStateEnabled, DeviceOrientation: &orientation,
		})
		if err := e.transmitCallNode(context.Background(), node); err != nil {
			e.mu.Lock()
			if current := e.calls[callID]; current == m {
				current.localVideo = false
				current.videoGate = false
			}
			e.mu.Unlock()
			disableSender = true
			announceEnabled = false
			if e.c != nil {
				e.c.log.Warn().Err(err).Str("call_id", callID).Msg("video enabled announcement failed")
			}
		} else {
			enableSender = true
			requestKeyframe = true
		}
	}
	if sender != nil && releaseHold {
		sender.releaseHoldIn(videoUpgradeHoldAfterPeerEnabled)
	}
	if sender != nil {
		if enableSender {
			sender.enable(false)
		} else if disableSender {
			sender.disable()
		}
	}
	if requestKeyframe && call != nil {
		call.requestVideoKeyframe()
	}
	if call != nil {
		if fn := call.onVideoStateFn(); fn != nil {
			fn(VideoState{
				Active:      state == signaling.VideoStateEnabled,
				Upgrade:     state == signaling.VideoStateUpgradeRequest || state == signaling.VideoStateUpgradeRequestV2,
				Orientation: orientation,
				Raw:         state,
			})
		}
	}
}

// onTerminate tears down a call's media and fires the Call's OnEnd listener.
func (e *engine) onTerminate(callID, reason string) {
	e.c.log.Info().Str("call_id", callID).Str("reason", reason).Msg("call terminated")
	e.finishCall(callID, reason)
}

func (e *engine) finishCall(callID, reason string) {
	if callID == "" {
		return
	}
	e.mu.Lock()
	m := e.calls[callID]
	if m != nil {
		delete(e.calls, callID)
	}
	var cancel, waitingRoomCancel context.CancelFunc
	var call *Call
	var receivers *participantReceiveRegistry
	if m != nil {
		cancel = m.cancel
		m.cancel = nil
		waitingRoomCancel = m.waitingRoomCancel
		m.waitingRoomCancel = nil
		clear(m.groupRawEpoch)
		m.groupRawEpoch = nil
		receivers = m.groupReceivers
		m.groupReceivers = nil
		call = m.call
	}
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if receivers != nil {
		receivers.clear()
	}
	if waitingRoomCancel != nil {
		waitingRoomCancel()
	}
	if call == nil || call.State() == CallPhaseEnded {
		return
	}
	call.mu.Lock()
	player := call.player
	call.player = nil
	sink := call.sink
	call.sink = nil
	call.mu.Unlock()
	if player != nil {
		player.Stop()
	}
	if sink != nil {
		if err := sink.Close(); err != nil {
			e.c.log.Warn().Err(err).Str("call_id", callID).Msg("close call audio sink failed")
		}
	}
	call.setPhase(CallPhaseEnded)
	if fn := call.onEndFn(); fn != nil {
		fn(reason)
	}
}

// installCallAckHook injects an "ack" entry into whatsmeow's unexported nodeHandlers map
// and wraps the "call" handler so the engine also sees the raw <call> node (with its
// stanza id, which the CallOffer event drops). whatsmeow has no <ack> handler — it
// silently drops <ack> nodes — but an outbound call's relay allocation arrives only
// inside <ack class="call" type="offer">, so without intercepting it the caller never
// learns the relay endpoint and media never starts. Called before Connect so the map
// write never races the receive loop.
//
// NOT VALIDATED: reaches into the client's unexported nodeHandlers via reflection +
// unsafe; covered only by a live call against the real relay.
func (e *engine) installCallAckHook() error {
	// Source of truth: https://github.com/tulir/whatsmeow/blob/e9a033b24933cc8d90fa5ff8991b1268ba80a140/client.go#L110-L120
	cli := e.c.wa
	if cli == nil {
		return errors.New("meowcaller: raw call adapter has no whatsmeow client")
	}
	if cli.IsConnected() {
		return errors.New("meowcaller: construct the client before connecting whatsmeow")
	}
	clientValue := reflect.ValueOf(cli)
	if clientValue.Kind() != reflect.Pointer || clientValue.IsNil() {
		return errors.New("meowcaller: raw call adapter received an invalid whatsmeow client")
	}
	clientValue = clientValue.Elem()
	if !clientValue.IsValid() || clientValue.Kind() != reflect.Struct {
		return errors.New("meowcaller: raw call adapter cannot inspect whatsmeow client")
	}
	field := clientValue.FieldByName("nodeHandlers")
	contextType := reflect.TypeOf((*context.Context)(nil)).Elem()
	nodeType := reflect.TypeOf((*waBinary.Node)(nil))
	if !field.IsValid() ||
		!field.CanAddr() ||
		field.Kind() != reflect.Map ||
		field.Type().Key().Kind() != reflect.String ||
		field.Type().Elem().Kind() != reflect.Func ||
		field.Type().Elem().NumIn() != 2 ||
		field.Type().Elem().In(0) != contextType ||
		field.Type().Elem().In(1) != nodeType ||
		field.Type().Elem().NumOut() != 0 {
		return errors.New("meowcaller: upstream whatsmeow node handler layout changed")
	}
	handlers := reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
	if handlers.IsNil() {
		return errors.New("meowcaller: upstream whatsmeow node handlers are unavailable")
	}
	origAck := handlers.MapIndex(reflect.ValueOf("ack"))
	ackHandler := reflect.MakeFunc(field.Type().Elem(), func(args []reflect.Value) []reflect.Value {
		node := args[1].Interface().(*waBinary.Node)
		if node.AttrGetter().String("class") != "call" {
			if origAck.IsValid() && !origAck.IsNil() {
				origAck.Call(args)
			}
			return nil
		}
		e.onCallAck(node)
		return nil
	})
	handlers.SetMapIndex(reflect.ValueOf("ack"), ackHandler)
	origCall := handlers.MapIndex(reflect.ValueOf("call"))
	callHandler := reflect.MakeFunc(field.Type().Elem(), func(args []reflect.Value) []reflect.Value {
		node := args[1].Interface().(*waBinary.Node)
		// onCallRaw returns true when it fully handled the node (incl. its own ack), so
		// whatsmeow's generic typeless ack is skipped — the <video> upgrade needs a typed
		// type="video" ack, which a bare ack does not satisfy (the peer reverts otherwise).
		if e.onCallRaw(node) {
			return nil
		}
		if origCall.IsValid() && !origCall.IsNil() {
			origCall.Call(args)
		}
		return nil
	})
	handlers.SetMapIndex(reflect.ValueOf("call"), callHandler)
	return nil
}

// ---- whatsmeow glue (ported from examples/cli/call.go) ----

// parseCallTarget turns a CLI-style target into a JID. A string with '@' is a real JID
// (a LID to call directly, or a phone JID to resolve); a bare string is a phone number.
func parseCallTarget(target string) (types.JID, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return types.EmptyJID, errors.New("empty call target")
	}
	if strings.ContainsRune(target, '@') {
		jid, err := types.ParseJID(target)
		if err != nil {
			return types.EmptyJID, fmt.Errorf("parse target JID %q: %w", target, err)
		}
		// c.us is the legacy phone-number spelling still commonly used by
		// integrations. Call signaling resolves phone peers through the modern
		// s.whatsapp.net namespace, so normalize the alias before resolving the
		// target and building the call offer.
		if jid.Server == types.LegacyUserServer {
			jid.Server = types.DefaultUserServer
		}
		return jid, nil
	}
	return types.NewJID(strings.TrimPrefix(target, "+"), types.DefaultUserServer), nil
}

// resolvePeerLID turns a target (phone number, phone JID, or @lid JID) into the peer's
// LID — the address the call's E2E keys and SSRCs derive from. A LID is used directly;
// a phone JID is mapped via the LID store, seeded by a usync query if not cached.
func resolvePeerLID(ctx context.Context, cli *whatsmeow.Client, target string) (types.JID, error) {
	jid, err := parseCallTarget(target)
	if err != nil {
		return types.EmptyJID, err
	}
	if jid.Server == types.HiddenUserServer {
		return jid, nil // already a LID — call it directly
	}
	// The server's answer comes first: the local PN→LID map can be stale and point at a
	// LID with no devices, and an offer to that LID never rings. The map is the fallback.
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/wa/socket.go#L98-L125
	info, err := cli.GetUserInfo(ctx, []types.JID{jid})
	if err == nil {
		for _, ui := range info {
			if !ui.LID.IsEmpty() {
				return ui.LID, nil
			}
		}
	}
	if lid, lidErr := cli.Store.LIDs.GetLIDForPN(ctx, jid); lidErr == nil && !lid.IsEmpty() {
		return lid, nil
	}
	if err != nil {
		return types.EmptyJID, fmt.Errorf("usync %s: %w", jid.User, err)
	}
	return types.EmptyJID, fmt.Errorf("usync returned no LID for %s (peer unreachable or not on WhatsApp)", jid.User)
}

// callKeyPlaintext wraps the raw callKey as the Signal message body
// Message{Call{CallKey}} (whatsmeow adds Signal padding during encryption).
func callKeyPlaintext(callKey []byte) ([]byte, error) {
	return proto.Marshal(&waE2E.Message{Call: &waE2E.Call{CallKey: callKey}})
}

// encryptCallKeyForDevice encrypts the callKey to one peer device's Signal session,
// fetching a pre-key bundle if no session exists yet. Returns the ciphertext, the enc
// type ("pkmsg" for a fresh session, "msg" for an existing one), and whether the offer
// must carry our <device-identity> (true for pkmsg).
func encryptCallKeyForDevice(ctx context.Context, cli *whatsmeow.Client, dev types.JID, callKey []byte) ([]byte, string, bool, error) {
	pt, err := callKeyPlaintext(callKey)
	if err != nil {
		return nil, "", false, err
	}
	di := cli.DangerousInternals()
	enc, needIdentity, err := di.EncryptMessageForDevice(ctx, pt, dev, nil, nil, nil)
	if err != nil {
		bundles := di.FetchPreKeysNoError(ctx, []types.JID{dev})
		enc, needIdentity, err = di.EncryptMessageForDevice(ctx, pt, dev, bundles[dev], nil, nil)
		if err != nil {
			return nil, "", false, err
		}
	}
	ct, ok := enc.Content.([]byte)
	if !ok {
		return nil, "", false, errors.New("enc node has no ciphertext")
	}
	return ct, enc.AttrGetter().String("type"), needIdentity, nil
}

// decryptInboundCallKey pulls the <enc> from the offer node and decrypts the
// Message{Call{CallKey}} under our Signal session.
func decryptInboundCallKey(ctx context.Context, cli *whatsmeow.Client, ev *events.CallOffer) ([]byte, error) {
	if ev.Data == nil {
		return nil, errors.New("offer has no data node")
	}
	enc := encChild(ev.Data)
	if enc == nil {
		return nil, errors.New("offer has no enc node")
	}
	return decryptCallKeyEnc(ctx, cli, enc, ev.From, ev.Timestamp)
}

// encChild returns the direct <enc> child of a call action node, or nil.
func encChild(data *waBinary.Node) *waBinary.Node {
	kids := data.GetChildren()
	for i := range kids {
		if kids[i].Tag == "enc" {
			return &kids[i]
		}
	}
	return nil
}

// decryptCallKeyEnc decrypts one call <enc> node (offer or accept) from the given device
// under our Signal session and returns the callKey it carries.
func decryptCallKeyEnc(ctx context.Context, cli *whatsmeow.Client, enc *waBinary.Node, from types.JID, ts time.Time) ([]byte, error) {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/callmanager_signaling.go#L120-L128
	if cli == nil {
		return nil, errors.New("meowcaller: no WhatsApp client to decrypt the call key")
	}
	isPreKey := enc.AttrGetter().String("type") == "pkmsg"
	pt, _, err := cli.DangerousInternals().DecryptDM(ctx, enc, from, isPreKey, ts)
	if err != nil {
		return nil, err
	}
	var msg waE2E.Message
	if err := proto.Unmarshal(pt, &msg); err != nil {
		return nil, err
	}
	key := msg.GetCall().GetCallKey()
	if len(key) == 0 {
		return nil, errors.New("call message carried no callKey")
	}
	return key, nil
}

// newCallID returns a call id in WhatsApp's shape: 16 random bytes as uppercase hex.
func newCallID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

// ---- relay signaling parse (ported from examples/cli/media.go) ----

type relayAddress struct {
	ipv4 string
	port uint16
}

type relayEndpoint struct {
	relayID        uint32
	relayName      string
	tokenID        uint32
	authTokenID    uint32
	hasAuthTokenID bool // <te2> named an auth_token_id
	isFNA          bool
	c2rRTTMs       uint32 // server-measured client-to-relay RTT (<te2 c2r_rtt>), 0 when absent
	addrBytes      []byte // raw 6-byte IPv4:port te2 content, echoed verbatim in relaylatency
	addresses      []relayAddress
}

type relayData struct {
	relayKeyASCII   []byte   // raw <key> content — the STUN MESSAGE-INTEGRITY key
	relayTokens     [][]byte // indexed <token id=…>
	relayAuthTokens [][]byte // indexed <auth_token id=…>, the ICE ufrag of a relay leg when present
	endpoints       []relayEndpoint
	peerJID         types.JID   // the participant the server marks peer_pid
	selfJID         types.JID   // the participant the server marks self_pid
	participants    []types.JID // every <participant jid>, in server order
}

// relayParticipantDevices picks, from the relay's <participants>, the device JID the server
// uses for us and the peer device whose media we expect first. The server's pid marks win.
// Our device is only ever taken from the self_pid mark: a participant of our own user
// without that mark may be another of our devices. The peer falls back to the first
// participant of another user only once we found ourselves in the list (by self_pid or
// by our exact LID), so a list we do not understand changes nothing. Empty when unknown.
func relayParticipantDevices(rd *relayData, selfLID string) (self, peer types.JID) {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/call/helpers.go#L30-L46
	selfJID, _ := types.ParseJID(selfLID)
	selfUser := selfJID.ToNonAD()
	self, peer = rd.selfJID, rd.peerJID
	if peer.IsEmpty() {
		foundSelf := !self.IsEmpty()
		var firstOther types.JID
		for _, p := range rd.participants {
			switch {
			case p == selfJID:
				foundSelf = true
			case p.ToNonAD() == selfUser:
			default:
				if firstOther.IsEmpty() {
					firstOther = p
				}
			}
		}
		if foundSelf {
			peer = firstOther
		}
	}
	return self, peer
}

func nodeBytes(n *waBinary.Node) []byte {
	switch c := n.Content.(type) {
	case []byte:
		return c
	case string:
		return []byte(c)
	}
	return nil
}

func childByTag(n *waBinary.Node, tag string) *waBinary.Node {
	kids := n.GetChildren()
	for i := range kids {
		if kids[i].Tag == tag {
			return &kids[i]
		}
	}
	return nil
}

// findRelay recursively locates the <relay> node anywhere under n (it can sit under
// <offer> or a sibling <relaylatency>/<transport>).
func findRelay(n *waBinary.Node) *waBinary.Node {
	if n == nil {
		return nil
	}
	if n.Tag == "relay" {
		return n
	}
	kids := n.GetChildren()
	for i := range kids {
		if r := findRelay(&kids[i]); r != nil {
			return r
		}
	}
	return nil
}

// findChild recursively locates the first node with the given tag under n.
func findChild(n *waBinary.Node, tag string) *waBinary.Node {
	if n == nil {
		return nil
	}
	if n.Tag == tag {
		return n
	}
	kids := n.GetChildren()
	for i := range kids {
		if r := findChild(&kids[i], tag); r != nil {
			return r
		}
	}
	return nil
}

func attrUint(n *waBinary.Node, key string) uint32 {
	v, _ := strconv.ParseUint(n.AttrGetter().String(key), 10, 32)
	return uint32(v)
}

// relayTokenID is the index of the relay <token> a <te2> endpoint signs its
// allocate with. A cross-region relay names it xtoken_id instead of token_id;
// defaulting that to 0 signs with another relay's token and the relay refuses
// the allocate with 452. A valid token_id still wins.
func relayTokenID(n *waBinary.Node) uint32 {
	// Source of truth: https://github.com/oxidezap/whatsapp-rust/blob/694e8185d12493f7f3d5f09082e647da8b0f91ec/wacore/src/voip_control/relay_parse.rs#L293-L298
	ag := n.AttrGetter()
	if v, err := strconv.ParseUint(ag.OptionalString("token_id"), 10, 32); err == nil {
		return uint32(v)
	}
	if v, err := strconv.ParseUint(ag.OptionalString("xtoken_id"), 10, 32); err == nil {
		return uint32(v)
	}
	return 0
}

const maxRelayTokens = 64

func parseIndexedTokens(node *waBinary.Node, tag string) [][]byte {
	var tokens [][]byte
	kids := node.GetChildren()
	for i := range kids {
		c := &kids[i]
		if c.Tag != tag {
			continue
		}
		b := nodeBytes(c)
		if b == nil {
			continue
		}
		id := len(tokens)
		if s := c.AttrGetter().String("id"); s != "" {
			if n, err := strconv.Atoi(s); err == nil {
				id = n
			}
		}
		if id >= maxRelayTokens {
			continue
		}
		for len(tokens) <= id {
			tokens = append(tokens, nil)
		}
		tokens[id] = b
	}
	return tokens
}

// parseRelayData ports parse_relay_data: <key>, indexed <token>, and te2 endpoints.
func parseRelayData(node *waBinary.Node) *relayData {
	rd := &relayData{}
	if key := childByTag(node, "key"); key != nil {
		rd.relayKeyASCII = nodeBytes(key)
	}
	rd.relayTokens = parseIndexedTokens(node, "token")
	rd.relayAuthTokens = parseIndexedTokens(node, "auth_token")

	kids := node.GetChildren()
	peerPID := node.AttrGetter().String("peer_pid")
	selfPID := node.AttrGetter().String("self_pid")
	for i := range kids {
		child := &kids[i]
		if child.Tag == "participant" {
			jid := child.AttrGetter().JID("jid")
			if jid.IsEmpty() {
				continue
			}
			rd.participants = append(rd.participants, jid)
			pid := child.AttrGetter().String("pid")
			if peerPID != "" && pid == peerPID {
				rd.peerJID = jid
			}
			if selfPID != "" && pid == selfPID {
				rd.selfJID = jid
			}
			continue
		}
		if child.Tag != "te2" {
			continue
		}
		ab := nodeBytes(child)
		if len(ab) != 6 { // IPv4:port only (IPv6 endpoints skipped)
			continue
		}
		ep := relayEndpoint{
			relayID:        attrUint(child, "relay_id"),
			relayName:      child.AttrGetter().String("relay_name"),
			tokenID:        relayTokenID(child),
			authTokenID:    attrUint(child, "auth_token_id"),
			hasAuthTokenID: child.AttrGetter().String("auth_token_id") != "",
			isFNA:          child.AttrGetter().String("is_fna") == "1",
			c2rRTTMs:       attrUint(child, "c2r_rtt"),
			addrBytes:      append([]byte(nil), ab...),
			addresses: []relayAddress{{
				ipv4: fmt.Sprintf("%d.%d.%d.%d", ab[0], ab[1], ab[2], ab[3]),
				port: binary.BigEndian.Uint16(ab[4:6]),
			}},
		}
		rd.endpoints = append(rd.endpoints, ep)
	}
	return rd
}

// getMediaRelayEndpoint prefers an outbound (non-FNA, auth_token_id≠0) endpoint, else
// any non-FNA, else the first. For an inbound call the caller's uplink RTP lands on their
// FNA-marked relay, so we must allocate on that same relay or the relay never bridges the
// peer's media (the callee connects but hears nothing).
func getMediaRelayEndpoint(rd *relayData, inbound bool) *relayEndpoint {
	order := mediaRelayEndpointOrder(rd, inbound)
	if len(order) == 0 {
		return nil
	}
	return &rd.endpoints[order[0]]
}

// mediaRelayEndpointOrder lists the relay endpoints in dial preference: the FNA relay first
// on an inbound call, then outbound candidates (non-FNA, auth_token_id != 0), then any
// non-FNA, then the rest. Each index appears once.
func mediaRelayEndpointOrder(rd *relayData, inbound bool) []int {
	if rd == nil {
		return nil
	}
	seen := make(map[int]bool, len(rd.endpoints))
	order := make([]int, 0, len(rd.endpoints))
	add := func(keep func(*relayEndpoint) bool) {
		for i := range rd.endpoints {
			if !seen[i] && keep(&rd.endpoints[i]) {
				seen[i] = true
				order = append(order, i)
			}
		}
	}
	if inbound {
		add(func(e *relayEndpoint) bool { return e.isFNA })
	}
	add(func(e *relayEndpoint) bool { return !e.isFNA && e.authTokenID != 0 })
	add(func(e *relayEndpoint) bool { return !e.isFNA })
	add(func(*relayEndpoint) bool { return true })
	return order
}

// nextMediaRelayEndpoint is the next endpoint in dial preference that has not been tried
// on this call and carries a dialable address and a token we hold; it marks it tried.
// nil and -1 once every endpoint was tried.
func nextMediaRelayEndpoint(rd *relayData, inbound bool, tried map[int]bool) (*relayEndpoint, int) {
	for _, i := range mediaRelayEndpointOrder(rd, inbound) {
		if tried[i] {
			continue
		}
		tried[i] = true
		ep := &rd.endpoints[i]
		if len(ep.addresses) == 0 || int(ep.tokenID) >= len(rd.relayTokens) || rd.relayTokens[ep.tokenID] == nil {
			continue
		}
		return ep, i
	}
	return nil, -1
}
