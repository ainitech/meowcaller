package meowcaller

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/purpshell/meowcaller/signaling"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type lifecycleAudioSource struct {
	closeCount int
}

func (s *lifecycleAudioSource) ReadFrame() ([]float32, error) {
	return nil, errors.New("unused")
}

func (s *lifecycleAudioSource) Close() error {
	s.closeCount++
	return nil
}

type lifecycleAudioSink struct {
	closeCount int
}

func (s *lifecycleAudioSink) WriteFrame([]float32) error {
	return nil
}

func (s *lifecycleAudioSink) Close() error {
	s.closeCount++
	return nil
}

func testEngineWithOutgoingCall() (*engine, *Call) {
	c := &Client{}
	c.eng = newEngine(c)
	call := &Call{eng: c.eng, id: "CID", peer: peerJID(), phase: CallPhaseCalling}
	c.eng.calls["CID"] = &engineCall{
		call:        call,
		direction:   CallDirectionOutgoing,
		from:        peerJID(),
		creator:     creatorJID(),
		localVideo:  true,
		remoteVideo: true,
	}
	return c.eng, call
}

func videoStateNode(state int) *waBinary.Node {
	return &waBinary.Node{Tag: "video", Attrs: waBinary.Attrs{
		"call-id": "CID", "state": strconv.Itoa(state),
	}}
}

func senderVideoState(sender *videoSender) (active, gated bool) {
	sender.mu.Lock()
	defer sender.mu.Unlock()
	return sender.active, sender.sendGated
}

func TestCallVideoUpgradeGatesUntilPeerAcceptAndCanStop(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.localVideo = false
	m.videoTx = &videoSender{}
	var sent []waBinary.Node
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		sent = append(sent, node)
		return nil
	}

	if err := call.StartVideo(); err != nil {
		t.Fatalf("StartVideo: %v", err)
	}
	if len(sent) != 1 || sent[0].GetChildren()[0].AttrGetter().Int("state") != signaling.VideoStateUpgradeRequestV2 {
		t.Fatalf("StartVideo sent %#v, want one state=11 stanza", sent)
	}
	if orientation, ok := sent[0].GetChildren()[0].Attrs["device_orientation"]; !ok || orientation != "0" {
		t.Fatalf("StartVideo orientation = %v, want explicit 0", orientation)
	}
	if active, gated := senderVideoState(m.videoTx); !active || !gated {
		t.Fatalf("upgrade sender state = active:%v gated:%v, want true,true", active, gated)
	}

	eng.onVideoStanza(videoStateNode(signaling.VideoStateUpgradeAccept))
	if len(sent) != 2 || sent[1].GetChildren()[0].AttrGetter().Int("state") != signaling.VideoStateEnabled {
		t.Fatalf("peer acceptance sent %#v, want state=1 announcement after state=4", sent)
	}
	if orientation, ok := sent[1].GetChildren()[0].Attrs["device_orientation"]; !ok || orientation != "0" {
		t.Fatalf("enabled announcement orientation = %v, want explicit 0", orientation)
	}
	if active, gated := senderVideoState(m.videoTx); !active || gated {
		t.Fatalf("accepted sender state = active:%v gated:%v, want true,false", active, gated)
	}

	if err := call.StopVideo(); err != nil {
		t.Fatalf("StopVideo: %v", err)
	}
	if len(sent) != 3 || sent[2].GetChildren()[0].AttrGetter().Int("state") != signaling.VideoStateStopped {
		t.Fatalf("StopVideo sent %#v, want trailing state=6 stanza", sent)
	}
	if active, _ := senderVideoState(m.videoTx); active {
		t.Fatal("video sender remained active after StopVideo")
	}
	if call.IsSendingVideo() {
		t.Fatal("call remained marked as sending video after StopVideo")
	}
	if !call.IsReceivingVideo() || !call.IsVideo() {
		t.Fatal("stopping local video also stopped the peer video flow")
	}
}

func TestSetVideoEnabledOnlyTogglesLocalFlow(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.videoTx = &videoSender{active: true}
	var states []int
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		states = append(states, node.GetChildren()[0].AttrGetter().Int("state"))
		return nil
	}

	if err := call.SetVideoEnabled(false); err != nil {
		t.Fatalf("SetVideoEnabled(false): %v", err)
	}
	if active, _ := senderVideoState(m.videoTx); active {
		t.Fatal("disabling local video left sender active")
	}
	if call.IsSendingVideo() || !call.IsReceivingVideo() {
		t.Fatalf("disabled state = send:%v receive:%v, want false,true", call.IsSendingVideo(), call.IsReceivingVideo())
	}

	if err := call.SetVideoEnabled(true); err != nil {
		t.Fatalf("SetVideoEnabled(true): %v", err)
	}
	if active, gated := senderVideoState(m.videoTx); !active || gated {
		t.Fatalf("enabled sender state = active:%v gated:%v, want true,false", active, gated)
	}
	if !call.IsSendingVideo() || !call.IsReceivingVideo() {
		t.Fatalf("enabled state = send:%v receive:%v, want true,true", call.IsSendingVideo(), call.IsReceivingVideo())
	}
	if len(states) != 2 || states[0] != signaling.VideoStateDisabled || states[1] != signaling.VideoStateEnabled {
		t.Fatalf("toggle states = %v, want [0 1]", states)
	}
}

func TestCallAcceptVideoPreservesDisabledLocalFlow(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.localVideo = false
	m.peerVideoUpgrade = true
	m.videoTx = &videoSender{}
	var states []int
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		states = append(states, node.GetChildren()[0].AttrGetter().Int("state"))
		return nil
	}

	if err := call.AcceptVideo(); err != nil {
		t.Fatalf("AcceptVideo: %v", err)
	}
	if len(states) != 2 || states[0] != signaling.VideoStateStopped || states[1] != signaling.VideoStateUpgradeAccept {
		t.Fatalf("AcceptVideo states = %v, want [6 4]", states)
	}
	if active, gated := senderVideoState(m.videoTx); active || gated {
		t.Fatalf("accepted sender state = active:%v gated:%v, want false,false", active, gated)
	}
	if call.IsSendingVideo() {
		t.Fatal("accepting peer video enabled the local sender")
	}
}

func TestCallAcceptVideoPreservesEnabledLocalFlow(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.peerVideoUpgrade = true
	m.videoTx = &videoSender{active: true}
	var states []int
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		states = append(states, node.GetChildren()[0].AttrGetter().Int("state"))
		return nil
	}

	if err := call.AcceptVideo(); err != nil {
		t.Fatalf("AcceptVideo: %v", err)
	}
	if len(states) != 1 || states[0] != signaling.VideoStateUpgradeAccept {
		t.Fatalf("AcceptVideo states = %v, want [4]", states)
	}
	if active, gated := senderVideoState(m.videoTx); !active || gated {
		t.Fatalf("accepted sender state = active:%v gated:%v, want true,false", active, gated)
	}
}

func TestInboundVideoStopOnlyDisablesRemoteFlow(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.videoTx = &videoSender{active: true}
	var got VideoState
	call.OnVideoState(func(state VideoState) { got = state })

	eng.onVideoStanza(videoStateNode(signaling.VideoStateStopped))

	if got.Raw != signaling.VideoStateStopped {
		t.Fatalf("video callback state = %d, want 6", got.Raw)
	}
	if active, _ := senderVideoState(m.videoTx); !active {
		t.Fatal("peer stopping video disabled the local sender")
	}
	if !call.IsSendingVideo() || call.IsReceivingVideo() || !call.IsVideo() {
		t.Fatalf("directional state after peer stop = send:%v receive:%v any:%v, want true,false,true",
			call.IsSendingVideo(), call.IsReceivingVideo(), call.IsVideo())
	}
}

func TestInboundVideoEnabledDoesNotRestartLocalFlow(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.localVideo = false
	m.remoteVideo = false
	m.videoTx = &videoSender{}

	eng.onVideoStanza(videoStateNode(signaling.VideoStateEnabled))

	if active, _ := senderVideoState(m.videoTx); active {
		t.Fatal("peer enabling video restarted the local sender")
	}
	if call.IsSendingVideo() || !call.IsReceivingVideo() {
		t.Fatalf("directional state after peer enable = send:%v receive:%v, want false,true",
			call.IsSendingVideo(), call.IsReceivingVideo())
	}
}

func TestInboundVideoEnabledAcceptsPendingLocalUpgrade(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.localVideo = true
	m.remoteVideo = false
	m.videoGate = true
	m.videoTx = &videoSender{active: true, sendGated: true}
	var keyframeRequests int
	call.OnVideoKeyframeRequest(func() { keyframeRequests++ })

	eng.onVideoStanza(videoStateNode(signaling.VideoStateEnabled))

	if active, gated := senderVideoState(m.videoTx); !active || gated {
		t.Fatalf("pending sender after peer enabled = active:%v gated:%v, want true,false", active, gated)
	}
	if !call.IsSendingVideo() || !call.IsReceivingVideo() {
		t.Fatalf("video flows after peer enabled = send:%v receive:%v, want true,true",
			call.IsSendingVideo(), call.IsReceivingVideo())
	}
	if keyframeRequests != 1 {
		t.Fatalf("keyframe requests = %d, want 1", keyframeRequests)
	}
}

func TestInboundVideoUpgradeWaitsForExplicitAcceptance(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.localVideo = false
	m.videoTx = &videoSender{}
	var sent int
	eng.sendCallNode = func(context.Context, waBinary.Node) error {
		sent++
		return nil
	}
	var got VideoState
	call.OnVideoState(func(state VideoState) { got = state })

	eng.onVideoStanza(videoStateNode(signaling.VideoStateUpgradeRequestV2))

	if !got.Upgrade || got.Raw != signaling.VideoStateUpgradeRequestV2 {
		t.Fatalf("video callback = %+v, want pending state 11", got)
	}
	if sent != 0 {
		t.Fatalf("inbound upgrade auto-sent %d signaling stanzas", sent)
	}
	if active, _ := senderVideoState(m.videoTx); active {
		t.Fatal("inbound upgrade activated video before explicit acceptance")
	}
	if !m.peerVideoUpgrade {
		t.Fatal("inbound upgrade was not marked pending")
	}
}

func TestVideoAcceptanceRequestsSourceKeyframe(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	eng.calls[call.ID()].videoTx = &videoSender{}
	eng.sendCallNode = func(context.Context, waBinary.Node) error { return nil }
	var requests int
	call.OnVideoKeyframeRequest(func() { requests++ })

	eng.onVideoStanza(videoStateNode(signaling.VideoStateUpgradeAccept))

	if requests != 1 {
		t.Fatalf("keyframe requests = %d, want 1", requests)
	}
}

func TestCallSetsVideoOrientation(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	var sent waBinary.Node
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		sent = node
		return nil
	}

	if err := call.SetVideoOrientation(2); err != nil {
		t.Fatalf("SetVideoOrientation: %v", err)
	}
	video := sent.GetChildren()[0].AttrGetter()
	if video.Int("state") != signaling.VideoStateEnabled || video.Int("device_orientation") != 2 {
		t.Fatalf("orientation stanza attrs = %#v", sent.GetChildren()[0].Attrs)
	}
	if err := call.SetVideoOrientation(4); err == nil {
		t.Fatal("SetVideoOrientation accepted orientation 4")
	}
}

func TestHangupTearsDownLocallyWhenSignalingFails(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	var canceled bool
	eng.calls[call.ID()].cancel = func() { canceled = true }
	eng.sendCallNode = func(context.Context, waBinary.Node) error {
		return errors.New("network unavailable")
	}
	var reason string
	call.OnEnd(func(got string) { reason = got })

	err := call.Hangup()

	if err == nil {
		t.Fatal("Hangup returned nil after signaling failure")
	}
	if !canceled {
		t.Fatal("Hangup did not cancel local media")
	}
	if call.State() != CallPhaseEnded || reason != "hangup" {
		t.Fatalf("local end state = (%d, %q), want (Ended, hangup)", call.State(), reason)
	}
	if eng.lookup(call.ID()) != nil {
		t.Fatal("Hangup retained ended call in engine registry")
	}
}

func TestOutgoingPeerAcceptLifecycle(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	from := types.JID{User: "222222222222222", Server: types.HiddenUserServer}

	eng.onPreAccept(&events.CallPreAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: from},
	})
	if got := call.State(); got != CallPhaseRinging {
		t.Fatalf("after preaccept phase = %d, want Ringing", got)
	}

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: from},
		Data:          &waBinary.Node{Tag: "accept"},
	})
	if got := call.State(); got != CallPhaseConnecting {
		t.Fatalf("after accept phase = %d, want Connecting", got)
	}
}

func TestOutgoingAcceptRekeysToAnsweringDevice(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.peerLID = peerJID().String()
	answeringDevice := peerJID()
	answeringDevice.Device = 7
	var rekeyed string
	m.rekeyPeer = func(peer string) error {
		rekeyed = peer
		return nil
	}

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: answeringDevice},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	if rekeyed != answeringDevice.String() {
		t.Fatalf("rekeyed peer = %q, want %q", rekeyed, answeringDevice.String())
	}
	eng.mu.Lock()
	gotPeer, gotFrom := m.peerLID, m.from
	eng.mu.Unlock()
	if gotPeer != answeringDevice.String() || gotFrom != answeringDevice {
		t.Fatalf("accepted routing = (%q, %s), want (%q, %s)", gotPeer, gotFrom, answeringDevice.String(), answeringDevice)
	}
}

func TestParseRelayDataResolvesElectedPeerDevice(t *testing.T) {
	primary := peerJID()
	companion := peerJID()
	companion.Device = 7
	relay := &waBinary.Node{
		Tag:   "relay",
		Attrs: waBinary.Attrs{"peer_pid": "2", "self_pid": "1"},
		Content: []waBinary.Node{
			{Tag: "participant", Attrs: waBinary.Attrs{"pid": "0", "jid": primary}},
			{Tag: "participant", Attrs: waBinary.Attrs{"pid": "2", "jid": companion}},
		},
	}

	rd := parseRelayData(relay)

	if rd.peerJID != companion {
		t.Fatalf("relay peer = %s, want %s", rd.peerJID, companion)
	}
}

func TestRelayRekeysToElectedPeerDevice(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.peerLID = peerJID().String()
	companion := peerJID()
	companion.Device = 7
	var rekeyed string
	m.rekeyPeer = func(peer string) error {
		rekeyed = peer
		return nil
	}
	relay := &waBinary.Node{
		Tag:   "relay",
		Attrs: waBinary.Attrs{"peer_pid": "2"},
		Content: []waBinary.Node{
			{Tag: "participant", Attrs: waBinary.Attrs{"pid": "2", "jid": companion}},
		},
	}

	eng.onRelay(call.ID(), relay)

	if rekeyed != companion.String() {
		t.Fatalf("rekeyed peer = %q, want %q", rekeyed, companion.String())
	}
	eng.mu.Lock()
	gotPeer := m.peerLID
	eng.mu.Unlock()
	if gotPeer != companion.String() {
		t.Fatalf("stored peer = %q, want %q", gotPeer, companion.String())
	}
}

func TestBareAcceptOverridesRelayElectedPeerDevice(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.peerLID = peerJID().String()
	companion := peerJID()
	companion.Device = 7
	var rekeyed []string
	m.rekeyPeer = func(peer string) error {
		rekeyed = append(rekeyed, peer)
		return nil
	}
	relay := &waBinary.Node{
		Tag:   "relay",
		Attrs: waBinary.Attrs{"peer_pid": "2"},
		Content: []waBinary.Node{
			{Tag: "participant", Attrs: waBinary.Attrs{"pid": "2", "jid": companion}},
		},
	}
	eng.onRelay(call.ID(), relay)

	// The primary answers as the bare JID: its media, not the companion's, is what arrives.
	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: peerJID()},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	if len(rekeyed) != 2 || rekeyed[0] != companion.String() || rekeyed[1] != peerJID().String() {
		t.Fatalf("rekeyed peers = %v, want the relay election then the accepting primary", rekeyed)
	}
	eng.mu.Lock()
	gotPeer := m.peerLID
	eng.mu.Unlock()
	if gotPeer != peerJID().String() {
		t.Fatalf("stored peer after accept = %q, want the accepting device %q", gotPeer, peerJID().String())
	}

	// A relay block after the accept (transport, relaylatency) must not move the keys again.
	eng.onRelay(call.ID(), relay)
	eng.mu.Lock()
	gotPeer = m.peerLID
	eng.mu.Unlock()
	if len(rekeyed) != 2 || gotPeer != peerJID().String() {
		t.Fatalf("after a later relay block: rekeyed=%v peer=%q, want unchanged", rekeyed, gotPeer)
	}
}

func TestSecondAcceptFromAnotherDeviceDoesNotMoveMediaPeer(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.peerLID = peerJID().String()
	var rekeyed []string
	m.rekeyPeer = func(peer string) error {
		rekeyed = append(rekeyed, peer)
		return nil
	}
	first := acceptingPeerDevice(25)
	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: first},
		Data:          &waBinary.Node{Tag: "accept"},
	})
	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: acceptingPeerDevice(28)},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	eng.mu.Lock()
	gotPeer := m.peerLID
	eng.mu.Unlock()
	if len(rekeyed) != 1 || rekeyed[0] != first.String() || gotPeer != first.String() {
		t.Fatalf("rekeyed=%v peer=%q, want only the first accepting device %s", rekeyed, gotPeer, first)
	}
}

func TestOutgoingPeerAcceptCallbackFiresOnceAfterMediaStarted(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	call.setPhase(CallPhaseConnecting)
	var accepted int
	call.OnPeerAccept(func() { accepted++ })
	event := &events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: peerJID()},
		Data:          &waBinary.Node{Tag: "accept"},
	}

	eng.onAccept(event)
	eng.onAccept(event)

	if accepted != 1 {
		t.Fatalf("peer accept callbacks = %d, want 1", accepted)
	}
}

func TestOutgoingPeerAcceptCallbackReplaysAfterRegistration(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: peerJID()},
		Data:          &waBinary.Node{Tag: "accept"},
	})
	var accepted int

	call.OnPeerAccept(func() { accepted++ })

	if accepted != 1 {
		t.Fatalf("late peer accept callbacks = %d, want 1", accepted)
	}
}

func TestOutgoingPeerAcceptIgnoredAfterCallEnded(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	call.setPhase(CallPhaseEnded)
	var accepted int
	call.OnPeerAccept(func() { accepted++ })

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID", From: peerJID()},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	if accepted != 0 {
		t.Fatalf("peer accept callbacks after end = %d, want 0", accepted)
	}
}

func TestOutgoingPeerAcceptDoesNotRegressActiveCall(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	call.setPhase(CallPhaseActive)

	eng.onPreAccept(&events.CallPreAccept{BasicCallMeta: types.BasicCallMeta{CallID: "CID"}})
	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: "CID"},
		Data:          &waBinary.Node{Tag: "accept"},
	})
	if got := call.State(); got != CallPhaseActive {
		t.Fatalf("phase = %d, want Active", got)
	}
}

func TestPeerRejectEndsCall(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	var reason string
	call.OnEnd(func(r string) { reason = r })

	eng.onReject(&events.CallReject{BasicCallMeta: types.BasicCallMeta{CallID: "CID"}})
	if got := call.State(); got != CallPhaseEnded {
		t.Fatalf("phase = %d, want Ended", got)
	}
	if reason != "rejected" {
		t.Fatalf("reason = %q, want rejected", reason)
	}
}

func TestFinishCallClosesAttachedAudioDevices(t *testing.T) {
	source := &lifecycleAudioSource{}
	sink := &lifecycleAudioSink{}
	call := &Call{id: "CALL", phase: CallPhaseActive}
	call.Play(source)
	call.Receive(sink)
	eng := &engine{calls: map[string]*engineCall{
		"CALL": {call: call},
	}}

	eng.finishCall("CALL", "done")

	if source.closeCount != 1 {
		t.Fatalf("audio source close count = %d, want 1", source.closeCount)
	}
	if sink.closeCount != 1 {
		t.Fatalf("audio sink close count = %d, want 1", sink.closeCount)
	}
}

func TestAcceptingPeerUpgradeHoldsVideoUntilPeerEnabled(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	eng.sendCallNode = func(context.Context, waBinary.Node) error { return nil }
	now := time.Unix(1_000, 0)
	sender := &videoSender{active: true, now: func() time.Time { return now }}
	m := eng.calls[call.id]
	m.videoTx = sender
	m.peerVideoUpgrade = true

	if err := eng.transitionVideo(call.id, signaling.VideoStateUpgradeAccept); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}
	if !m.peerVideoPending {
		t.Fatal("accepting the peer's upgrade must wait for its state=1")
	}
	if want := now.Add(videoUpgradeHoldMax); !sender.holdUntil.Equal(want) {
		t.Fatalf("holdUntil = %v, want %v", sender.holdUntil, want)
	}

	eng.onVideoStanza(videoStateNode(signaling.VideoStateEnabled))
	if m.peerVideoPending {
		t.Fatal("peer state=1 must clear the pending upgrade")
	}
	if want := now.Add(videoUpgradeHoldAfterPeerEnabled); !sender.holdUntil.Equal(want) {
		t.Fatalf("holdUntil after peer enabled = %v, want %v", sender.holdUntil, want)
	}
}

func TestEnablingVideoAfterAcceptingPeerUpgradeHolds(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	eng.sendCallNode = func(context.Context, waBinary.Node) error { return nil }
	now := time.Unix(1_000, 0)
	sender := &videoSender{now: func() time.Time { return now }}
	m := eng.calls[call.id]
	m.videoTx = sender
	m.localVideo = false
	m.peerVideoPending = true

	if err := eng.setVideoEnabled(call.id, true); err != nil {
		t.Fatalf("enable video: %v", err)
	}
	if active, _ := senderVideoState(sender); !active {
		t.Fatal("sender not enabled")
	}
	if want := now.Add(videoUpgradeHoldMax); !sender.holdUntil.Equal(want) {
		t.Fatalf("holdUntil = %v, want %v", sender.holdUntil, want)
	}
}

func TestAudioFramesPerPacketFollowsMaxfppAndFrameMs(t *testing.T) {
	cases := []struct {
		name string
		vs   *signaling.VoipSettings
		want int
	}{
		{"nil settings", nil, 1},
		{"official profile", &signaling.VoipSettings{MaxFramesPerPacket: 2, FrameMs: 60}, 2},
		{"more than two is capped", &signaling.VoipSettings{MaxFramesPerPacket: 4, FrameMs: 60}, 2},
		{"maxfpp 1", &signaling.VoipSettings{MaxFramesPerPacket: 1, FrameMs: 60}, 1},
		{"other frame size", &signaling.VoipSettings{MaxFramesPerPacket: 2, FrameMs: 20}, 1},
	}
	for _, c := range cases {
		if got := audioFramesPerPacket(c.vs); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

func acceptingPeerDevice(device uint16) types.JID {
	jid := peerJID()
	jid.Device = device
	return jid
}

func callerPostAcceptHarness(devices ...uint16) (*engine, *Call, *[]waBinary.Node) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	for _, device := range devices {
		m.peerDevices = append(m.peerDevices, acceptingPeerDevice(device))
	}
	sent := new([]waBinary.Node)
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		*sent = append(*sent, node)
		return nil
	}
	return eng, call, sent
}

func TestOutgoingAcceptSendsCallerTransportMuteAndAcceptedElsewhere(t *testing.T) {
	eng, call, sent := callerPostAcceptHarness(0, 25, 28)
	answering := acceptingPeerDevice(25)

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: answering},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	if len(*sent) != 3 {
		t.Fatalf("sent %d stanzas after accept, want terminate+transport+mute_v2: %#v", len(*sent), *sent)
	}
	term := (*sent)[0]
	if term.Attrs["to"] != peerJID() {
		t.Fatalf("terminate to = %v, want the peer's bare JID %s", term.Attrs["to"], peerJID())
	}
	termInner := term.GetChildren()[0]
	if termInner.Tag != "terminate" || termInner.Attrs["reason"] != "accepted_elsewhere" || termInner.Attrs["call-creator"] != creatorJID() {
		t.Fatalf("terminate = %#v, want reason=accepted_elsewhere from the creator", termInner)
	}
	var targets []types.JID
	for _, to := range termInner.GetChildrenByTag("destination")[0].GetChildren() {
		targets = append(targets, to.AttrGetter().JID("jid"))
	}
	if len(targets) != 2 || targets[0] != acceptingPeerDevice(0) || targets[1] != acceptingPeerDevice(28) {
		t.Fatalf("terminate destination = %v, want the two devices that did not accept", targets)
	}

	transport := (*sent)[1]
	if transport.Attrs["to"] != answering {
		t.Fatalf("transport to = %v, want the accepting device %s", transport.Attrs["to"], answering)
	}
	tInner := transport.GetChildren()[0]
	if tInner.Tag != "transport" || tInner.Attrs["transport-message-type"] != "1" || tInner.Attrs["p2p-cand-round"] != "1" {
		t.Fatalf("transport = %#v, want type=1 round=1", tInner)
	}
	nets := tInner.GetChildrenByTag("net")
	if len(nets) != 1 || nets[0].Attrs["medium"] != "2" || nets[0].Attrs["protocol"] != "0" {
		t.Fatalf("transport net = %#v, want medium=2 protocol=0", nets)
	}
	if len(tInner.GetChildrenByTag("te")) != 0 {
		t.Fatalf("caller transport must not carry a <te>: %#v", tInner)
	}

	mute := (*sent)[2]
	mInner := mute.GetChildren()[0]
	if mute.Attrs["to"] != answering || mInner.Tag != "mute_v2" || mInner.Attrs["mute-state"] != "0" {
		t.Fatalf("mute_v2 = %#v to %v, want mute-state=0 to the accepting device", mInner, mute.Attrs["to"])
	}

	eng.mu.Lock()
	kinds := map[string]int{}
	for _, kind := range eng.calls[call.ID()].sentStanzas {
		kinds[kind]++
	}
	eng.mu.Unlock()
	if kinds["terminate"] != 1 || kinds["transport"] != 1 || kinds["mute_v2"] != 1 {
		t.Fatalf("tracked stanza kinds = %v, want one terminate, transport and mute_v2", kinds)
	}
	for _, node := range *sent {
		if id, _ := node.Attrs["id"].(string); id == "" {
			t.Fatalf("stanza without id: %#v", node)
		}
	}
}

func TestOutgoingAcceptCallerStanzasGoOutOnce(t *testing.T) {
	eng, call, sent := callerPostAcceptHarness(0, 25)
	answering := acceptingPeerDevice(25)
	accept := &events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: answering},
		Data:          &waBinary.Node{Tag: "accept"},
	}

	eng.onAccept(accept)
	eng.onAccept(accept)

	if len(*sent) != 3 {
		t.Fatalf("sent %d stanzas over two accepts, want 3 (only the first accept signals)", len(*sent))
	}
}

func TestOutgoingAcceptSingleDeviceSkipsAcceptedElsewhere(t *testing.T) {
	eng, call, sent := callerPostAcceptHarness(0)

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: acceptingPeerDevice(0)},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	if len(*sent) != 2 {
		t.Fatalf("sent %d stanzas, want transport+mute_v2 only: %#v", len(*sent), *sent)
	}
	if (*sent)[0].GetChildren()[0].Tag != "transport" || (*sent)[1].GetChildren()[0].Tag != "mute_v2" {
		t.Fatalf("stanzas = %v/%v, want transport then mute_v2", (*sent)[0].GetChildren()[0].Tag, (*sent)[1].GetChildren()[0].Tag)
	}
}

func TestAcceptedElsewhereSkippedWhenAcceptingDeviceIsUnresolvedPhoneJID(t *testing.T) {
	eng, call, sent := callerPostAcceptHarness(0, 25, 28)
	phoneForm := types.JID{User: "5511999990000", Server: types.DefaultUserServer, Device: 25}

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: phoneForm},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	if len(*sent) != 2 {
		t.Fatalf("sent %d stanzas, want transport+mute_v2 and no accepted_elsewhere: %#v", len(*sent), *sent)
	}
	for _, node := range *sent {
		if node.GetChildren()[0].Tag == "terminate" {
			t.Fatalf("a terminate went out although the accepting device could not be matched: %#v", node)
		}
	}
}

func TestAcceptedElsewhereSkippedWhenAcceptingDeviceNotInOfferList(t *testing.T) {
	eng, call, sent := callerPostAcceptHarness(0, 25)

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: acceptingPeerDevice(7)},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	for _, node := range *sent {
		if node.GetChildren()[0].Tag == "terminate" {
			t.Fatalf("a terminate went out for an accepting device outside the offer list: %#v", node)
		}
	}
	if len(*sent) != 2 {
		t.Fatalf("sent %d stanzas, want transport+mute_v2 only", len(*sent))
	}
}

func TestAcceptedElsewhereFromPrimaryDeviceExcludesOnlyThePrimary(t *testing.T) {
	eng, call, sent := callerPostAcceptHarness(0, 25, 28)

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: peerJID()},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	if len(*sent) != 3 || (*sent)[0].GetChildren()[0].Tag != "terminate" {
		t.Fatalf("sent %#v, want terminate first", *sent)
	}
	var targets []types.JID
	for _, to := range (*sent)[0].GetChildren()[0].GetChildrenByTag("destination")[0].GetChildren() {
		targets = append(targets, to.AttrGetter().JID("jid"))
	}
	if len(targets) != 2 || targets[0] != acceptingPeerDevice(25) || targets[1] != acceptingPeerDevice(28) {
		t.Fatalf("destination = %v, want devices 25 and 28 only (the bare accept is device 0)", targets)
	}
}

func TestNonAnsweringDevicesMatchesByUserAndDeviceAcrossServers(t *testing.T) {
	devices := []types.JID{acceptingPeerDevice(0), acceptingPeerDevice(25), acceptingPeerDevice(28)}
	resolved := acceptingPeerDevice(25)
	others, ok := nonAnsweringDevices(devices, resolved)
	if !ok || len(others) != 2 || others[0] != acceptingPeerDevice(0) || others[1] != acceptingPeerDevice(28) {
		t.Fatalf("others=%v ok=%v, want devices 0 and 28", others, ok)
	}
	if _, ok := nonAnsweringDevices(devices, types.EmptyJID); ok {
		t.Fatal("an empty accepting device must not be matched")
	}
	if _, ok := nonAnsweringDevices(nil, resolved); ok {
		t.Fatal("an empty device list must not produce a terminate")
	}
	if _, ok := nonAnsweringDevices(devices, acceptingPeerDevice(99)); ok {
		t.Fatal("an accepting device outside the list must not be matched")
	}
}

func TestRelayParticipantsPickPeerDeviceWithoutPeerPid(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.selfLID = creatorJID().String()
	m.peerLID = peerJID().String()
	self := creatorJID()
	peerPrimary := acceptingPeerDevice(0)
	peerCompanion := acceptingPeerDevice(28)
	var rekeyed []string
	m.rekeyPeer = func(peer string) error {
		rekeyed = append(rekeyed, peer)
		return nil
	}
	relay := &waBinary.Node{Tag: "relay", Content: []waBinary.Node{
		{Tag: "participant", Attrs: waBinary.Attrs{"pid": "1", "jid": self}},
		{Tag: "participant", Attrs: waBinary.Attrs{"pid": "2", "jid": peerCompanion}},
		{Tag: "participant", Attrs: waBinary.Attrs{"pid": "3", "jid": peerPrimary}},
	}}

	eng.onRelay(call.ID(), relay)

	if len(rekeyed) != 1 || rekeyed[0] != peerCompanion.String() {
		t.Fatalf("rekeyed = %v, want the first peer participant %s", rekeyed, peerCompanion)
	}
	eng.mu.Lock()
	gotPeer, gotSelf := m.peerLID, m.selfLID
	eng.mu.Unlock()
	if gotPeer != peerCompanion.String() || gotSelf != self.String() {
		t.Fatalf("after ack peer=%q self=%q, want %s / unchanged %s", gotPeer, gotSelf, peerCompanion, self)
	}
}

func TestRelayParticipantsAdoptAnnouncedSelfDeviceBeforeMedia(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	bareSelf := creatorJID()
	bareSelf.Device = 0
	m.selfLID = bareSelf.String()
	m.peerLID = peerJID().String()
	announcedSelf := creatorJID()
	announcedSelf.Device = 99
	relay := &waBinary.Node{Tag: "relay", Attrs: waBinary.Attrs{"self_pid": "1", "peer_pid": "2"}, Content: []waBinary.Node{
		{Tag: "participant", Attrs: waBinary.Attrs{"pid": "1", "jid": announcedSelf}},
		{Tag: "participant", Attrs: waBinary.Attrs{"pid": "2", "jid": acceptingPeerDevice(25)}},
	}}

	eng.onRelay(call.ID(), relay)

	eng.mu.Lock()
	gotSelf, gotPeer := m.selfLID, m.peerLID
	eng.mu.Unlock()
	if gotSelf != announcedSelf.String() || gotPeer != acceptingPeerDevice(25).String() {
		t.Fatalf("self=%q peer=%q, want the pid-marked %s and %s", gotSelf, gotPeer, announcedSelf, acceptingPeerDevice(25))
	}

	// Once media runs our SSRCs are on the wire; a later relay block must not move them.
	m.started = true
	later := creatorJID()
	later.Device = 7
	eng.onRelay(call.ID(), &waBinary.Node{Tag: "relay", Content: []waBinary.Node{
		{Tag: "participant", Attrs: waBinary.Attrs{"pid": "1", "jid": later}},
	}})
	eng.mu.Lock()
	gotSelf = m.selfLID
	eng.mu.Unlock()
	if gotSelf != announcedSelf.String() {
		t.Fatalf("self after media started = %q, want unchanged %s", gotSelf, announcedSelf)
	}
}

func TestOutgoingAcceptWithDifferentEchoedCallKeyRekeysReceive(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.callKey = iota32()
	m.peerLID = acceptingPeerDevice(25).String()
	echoed := bytes.Repeat([]byte{0xAB}, 32)
	var rekeyed []string
	m.rekeyPeer = func(peer string) error {
		rekeyed = append(rekeyed, peer)
		return nil
	}
	var decryptedFrom types.JID
	eng.decryptCallKey = func(_ context.Context, enc *waBinary.Node, from types.JID, _ time.Time) ([]byte, error) {
		decryptedFrom = from
		if enc.Attrs["type"] != "msg" {
			t.Fatalf("enc passed to decrypt = %#v", enc)
		}
		return echoed, nil
	}
	eng.sendCallNode = func(context.Context, waBinary.Node) error { return nil }
	accept := &events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: acceptingPeerDevice(25)},
		Data: &waBinary.Node{Tag: "accept", Content: []waBinary.Node{
			{Tag: "enc", Attrs: waBinary.Attrs{"v": "2", "type": "msg"}, Content: []byte{1, 2, 3}},
		}},
	}

	eng.onAccept(accept)

	if decryptedFrom != acceptingPeerDevice(25) {
		t.Fatalf("decrypt from = %s, want the accepting device", decryptedFrom)
	}
	eng.mu.Lock()
	gotPeerKey, gotOwnKey := m.peerCallKey, m.callKey
	eng.mu.Unlock()
	if !bytes.Equal(gotPeerKey, echoed) || !bytes.Equal(gotOwnKey, iota32()) {
		t.Fatalf("peerCallKey=%x callKey=%x, want the echoed key stored apart from ours", gotPeerKey, gotOwnKey)
	}
	if len(rekeyed) != 1 || rekeyed[0] != acceptingPeerDevice(25).String() {
		t.Fatalf("rekeyed = %v, want one rekey to the same accepting device for the new key", rekeyed)
	}

	// The same accept again (a retransmission) changes nothing further.
	eng.onAccept(accept)
	if len(rekeyed) != 1 {
		t.Fatalf("rekeyed after retransmit = %v, want no second rekey", rekeyed)
	}
}

func TestOutgoingAcceptWithSameEchoedCallKeyDoesNotRekey(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.callKey = iota32()
	m.peerLID = acceptingPeerDevice(25).String()
	var rekeyed int
	m.rekeyPeer = func(string) error { rekeyed++; return nil }
	eng.decryptCallKey = func(context.Context, *waBinary.Node, types.JID, time.Time) ([]byte, error) {
		return iota32(), nil
	}
	eng.sendCallNode = func(context.Context, waBinary.Node) error { return nil }

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: acceptingPeerDevice(25)},
		Data: &waBinary.Node{Tag: "accept", Content: []waBinary.Node{
			{Tag: "enc", Attrs: waBinary.Attrs{"v": "2", "type": "msg"}, Content: []byte{1}},
		}},
	})

	if rekeyed != 0 || m.peerCallKey != nil {
		t.Fatalf("rekeyed=%d peerCallKey=%x, want nothing for an identical echoed key", rekeyed, m.peerCallKey)
	}
}

func TestRelayParticipantsIgnoreOurSiblingDeviceWithoutSelfPid(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.selfLID = creatorJID().String()
	m.peerLID = peerJID().String()
	sibling := creatorJID()
	sibling.Device = 5
	var rekeyed []string
	m.rekeyPeer = func(peer string) error {
		rekeyed = append(rekeyed, peer)
		return nil
	}

	// Our user appears only as another device and no pid marks: nothing is understood,
	// so nothing moves.
	eng.onRelay(call.ID(), &waBinary.Node{Tag: "relay", Content: []waBinary.Node{
		{Tag: "participant", Attrs: waBinary.Attrs{"pid": "1", "jid": sibling}},
		{Tag: "participant", Attrs: waBinary.Attrs{"pid": "2", "jid": acceptingPeerDevice(28)}},
	}})

	eng.mu.Lock()
	gotSelf, gotPeer := m.selfLID, m.peerLID
	eng.mu.Unlock()
	if gotSelf != creatorJID().String() || gotPeer != peerJID().String() || len(rekeyed) != 0 {
		t.Fatalf("self=%q peer=%q rekeyed=%v, want both unchanged and no rekey", gotSelf, gotPeer, rekeyed)
	}
}

func TestRelayParticipantsKeepPeerPidWithoutAnySelf(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.selfLID = creatorJID().String()
	m.peerLID = peerJID().String()
	var rekeyed []string
	m.rekeyPeer = func(peer string) error {
		rekeyed = append(rekeyed, peer)
		return nil
	}

	eng.onRelay(call.ID(), &waBinary.Node{Tag: "relay", Attrs: waBinary.Attrs{"peer_pid": "2"}, Content: []waBinary.Node{
		{Tag: "participant", Attrs: waBinary.Attrs{"pid": "2", "jid": acceptingPeerDevice(28)}},
	}})

	if len(rekeyed) != 1 || rekeyed[0] != acceptingPeerDevice(28).String() {
		t.Fatalf("rekeyed = %v, want the peer_pid participant as in v0.0.20", rekeyed)
	}
}

func offerAckForTest(callID string) *waBinary.Node {
	return &waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "type": "offer", "id": "OFFER"}, Content: []waBinary.Node{{
		Tag: "relay", Attrs: waBinary.Attrs{"call-id": callID}, Content: relayNodeForLatencyTest().GetChildren(),
	}}}
}

func TestOfferAckSendsCallerPreacceptOnce(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	var sent []waBinary.Node
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		sent = append(sent, node)
		return nil
	}

	eng.onCallAck(offerAckForTest(call.ID()))
	eng.onCallAck(offerAckForTest(call.ID()))

	if len(sent) != 1 {
		t.Fatalf("sent %d stanzas over two offer acks, want one caller preaccept: %#v", len(sent), sent)
	}
	if sent[0].Attrs["to"] != peerJID() {
		t.Fatalf("preaccept to = %v, want the peer %s", sent[0].Attrs["to"], peerJID())
	}
	inner := sent[0].GetChildren()[0]
	if inner.Tag != "preaccept" || inner.Attrs["call-id"] != call.ID() || inner.Attrs["call-creator"] != creatorJID() {
		t.Fatalf("preaccept = %#v, want call-id/call-creator of the outgoing call", inner)
	}
	tags := map[string]bool{}
	for _, child := range inner.GetChildren() {
		tags[child.Tag] = true
	}
	if !tags["audio"] || !tags["encopt"] || !tags["capability"] {
		t.Fatalf("preaccept children = %v, want audio, encopt and capability", tags)
	}
	eng.mu.Lock()
	kind := eng.calls[call.ID()].sentStanzas[sent[0].Attrs["id"].(string)]
	eng.mu.Unlock()
	if kind != "preaccept" {
		t.Fatalf("tracked kind = %q, want preaccept", kind)
	}
}

func TestOfferAckDoesNotPreacceptAnInboundCall(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	var sent []waBinary.Node
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		sent = append(sent, node)
		return nil
	}

	eng.onCallAck(offerAckForTest(call.ID()))

	if len(sent) != 0 {
		t.Fatalf("an offer ack on an inbound call sent %#v, want nothing", sent)
	}
}

func TestOutgoingAcceptReceiptAnswersTheAcceptStanza(t *testing.T) {
	eng, call, sent := callerPostAcceptHarness(0)
	answering := acceptingPeerDevice(0)
	rawAccept := &waBinary.Node{Tag: "call", Attrs: waBinary.Attrs{"from": answering, "id": "ACCEPT-7"}, Content: []waBinary.Node{
		{Tag: "accept", Attrs: waBinary.Attrs{"call-id": call.ID(), "call-creator": creatorJID()}},
	}}
	if eng.onCallRaw(rawAccept) {
		t.Fatal("onCallRaw must leave the accept to whatsmeow's event dispatch")
	}

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: answering},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	if len(*sent) != 3 {
		t.Fatalf("sent %d stanzas, want transport, mute_v2 and the receipt: %#v", len(*sent), *sent)
	}
	receipt := (*sent)[2]
	if receipt.Tag != "receipt" || receipt.Attrs["id"] != "ACCEPT-7" || receipt.Attrs["to"] != answering || receipt.Attrs["from"] != creatorJID() {
		t.Fatalf("receipt = %#v, want <receipt to=accepting device id=ACCEPT-7 from=us>", receipt)
	}
	inner := receipt.GetChildren()[0]
	if inner.Tag != "accept" || inner.Attrs["call-id"] != call.ID() || inner.Attrs["call-creator"] != creatorJID() {
		t.Fatalf("receipt child = %#v, want <accept call-id call-creator>", inner)
	}
}

func TestOutgoingAcceptWithoutRawStanzaSendsNoReceipt(t *testing.T) {
	eng, call, sent := callerPostAcceptHarness(0)

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: acceptingPeerDevice(0)},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	for _, node := range *sent {
		if node.Tag == "receipt" {
			t.Fatalf("a receipt went out without the accept's stanza id: %#v", node)
		}
	}
}

func TestOutgoingAcceptResubscribesTheRelayPoolEvenWithoutARekey(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.peerLID = acceptingPeerDevice(0).String()
	resubscribed := 0
	m.resubscribe = func() { resubscribed++ }
	eng.sendCallNode = func(context.Context, waBinary.Node) error { return nil }

	eng.onAccept(&events.CallAccept{
		BasicCallMeta: types.BasicCallMeta{CallID: call.ID(), From: acceptingPeerDevice(0)},
		Data:          &waBinary.Node{Tag: "accept"},
	})

	if resubscribed != 1 {
		t.Fatalf("resubscribed %d times on an accept from the already elected device, want 1", resubscribed)
	}
}
