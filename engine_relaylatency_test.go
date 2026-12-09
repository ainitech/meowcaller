package meowcaller

import (
	"bytes"
	"context"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func relayNodeForLatencyTest() *waBinary.Node {
	return &waBinary.Node{Tag: "relay", Content: []waBinary.Node{
		{Tag: "key", Content: []byte("k")},
		{Tag: "token", Attrs: waBinary.Attrs{"id": "0"}, Content: []byte("t")},
		{Tag: "te2", Attrs: waBinary.Attrs{
			"relay_id": "7", "relay_name": "gru1c02", "token_id": "0", "auth_token_id": "0",
			"is_fna": "1", "c2r_rtt": "23",
		}, Content: []byte{10, 0, 0, 1, 0x0d, 0x98}},
		{Tag: "te2", Attrs: waBinary.Attrs{
			"relay_id": "9", "relay_name": "sao2c01", "token_id": "0", "auth_token_id": "3",
			"c2r_rtt": "41",
		}, Content: []byte{10, 0, 0, 2, 0x0d, 0x98}},
	}}
}

func TestOwnRelayLatencyNamesTheDialedRelayWithServerRTT(t *testing.T) {
	rd := parseRelayData(relayNodeForLatencyTest())
	own, ok := ownRelayLatency(rd, true)
	if !ok {
		t.Fatal("no own relay latency for a parsed relay block")
	}
	if own.relayName != "gru1c02" || own.latency != 23 {
		t.Fatalf("own = %+v, want the inbound FNA relay gru1c02 with c2r_rtt 23", own)
	}
	if want := []byte{10, 0, 0, 1, 0x0d, 0x98}; !bytes.Equal(own.addr, want) {
		t.Fatalf("addr = %x, want our te2 endpoint bytes %x", own.addr, want)
	}
	if _, ok := ownRelayLatency(nil, true); ok {
		t.Fatal("no relay data must yield nothing to report")
	}
}

func testEngineWithIncomingCall() (*engine, *Call) {
	c := &Client{}
	c.eng = newEngine(c)
	call := &Call{eng: c.eng, id: "CID", peer: peerJID(), phase: CallPhaseRinging}
	c.eng.calls["CID"] = &engineCall{
		call:      call,
		direction: CallDirectionIncoming,
		from:      peerJID(),
		creator:   creatorJID(),
		relay:     parseRelayData(relayNodeForLatencyTest()),
	}
	return c.eng, call
}

func TestAnnounceRelayLatencySendsOnceAfterTheRelayAnswered(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	var sent []waBinary.Node
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		sent = append(sent, node)
		return nil
	}
	eng.announceRelayLatency(call.id)
	eng.announceRelayLatency(call.id)
	if len(sent) != 1 {
		t.Fatalf("sent %d relaylatency stanzas, want exactly one per call", len(sent))
	}
	action, ok := sent[0].Content.([]waBinary.Node)
	if !ok || len(action) != 1 || action[0].Tag != "relaylatency" {
		t.Fatalf("stanza content = %+v, want one <relaylatency>", sent[0].Content)
	}
	kids := action[0].GetChildren()
	if len(kids) != 1 || kids[0].Tag != "te" {
		t.Fatalf("relaylatency children = %+v, want one <te>", kids)
	}
	ag := kids[0].AttrGetter()
	if ag.String("relay_name") != "gru1c02" || ag.String("latency") != "33554455" {
		t.Fatalf("te attrs = %v, want gru1c02 with latency 0x2000000+23", kids[0].Attrs)
	}
	if to := sent[0].AttrGetter().JID("to"); to != peerJID() {
		t.Fatalf("to = %s, want the offer sender %s", to, peerJID())
	}
}

func TestAnnounceRelayLatencyStaysSilentForOutgoingAndWithoutRelay(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	eng.sendCallNode = func(context.Context, waBinary.Node) error {
		t.Fatal("an outgoing call must not announce relay latency")
		return nil
	}
	eng.announceRelayLatency(call.id)

	eng2, call2 := testEngineWithIncomingCall()
	eng2.calls[call2.id].relay = nil
	eng2.sendCallNode = func(context.Context, waBinary.Node) error {
		t.Fatal("no relay data means nothing to report")
		return nil
	}
	eng2.announceRelayLatency(call2.id)
	if eng2.calls[call2.id].relayAnnounced {
		t.Fatal("nothing was announced, so the flag must stay clear")
	}
}

func TestInboundRelayLatencyReportIsNeverAnswered(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	eng.sendCallNode = func(context.Context, waBinary.Node) error {
		t.Fatal("a received relaylatency must never be answered")
		return nil
	}
	eng.onRelayLatency(&events.CallRelayLatency{BasicCallMeta: types.BasicCallMeta{CallID: call.id, From: peerJID(), CallCreator: creatorJID()}, Data: &waBinary.Node{Tag: "call", Content: []waBinary.Node{{
		Tag: "relaylatency", Content: []waBinary.Node{{Tag: "te", Attrs: waBinary.Attrs{"relay_name": "gru1c02", "latency": "33554477"}}},
	}}}})
}

func TestAnnounceRelayLatencyRetriesAfterAFailedSend(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	fail := true
	sends := 0
	eng.sendCallNode = func(context.Context, waBinary.Node) error {
		sends++
		if fail {
			return context.DeadlineExceeded
		}
		return nil
	}
	if eng.announceRelayLatency(call.id) {
		t.Fatal("a failed send must report false so the media loop retries")
	}
	fail = false
	if !eng.announceRelayLatency(call.id) || sends != 2 {
		t.Fatalf("retry: ok=%v sends=%d, want a second send that succeeds", !fail, sends)
	}
	if !eng.announceRelayLatency(call.id) || sends != 2 {
		t.Fatal("once announced, nothing more goes out")
	}
}

func TestAnswerSendsTheAcceptAtOnce(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	var sent []waBinary.Node
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		sent = append(sent, node)
		return nil
	}
	eng.calls[call.id].peerMuteSeen = true
	if err := eng.answer(call, AnswerOptions{}); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if len(sent) != 2 {
		t.Fatalf("sent %d stanzas, want the accept (then its mute_v2) right away", len(sent))
	}
	action := sent[0].Content.([]waBinary.Node)
	if len(action) != 1 || action[0].Tag != "accept" {
		t.Fatalf("stanza = %+v, want <accept>", sent[0].Content)
	}
	if eng.calls[call.id].acceptPending {
		t.Fatal("acceptPending must clear once the accept went out")
	}
}

func TestAnswerBeforeCallerMuteDoesNotWaitForIt(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	sends := 0
	eng.sendCallNode = func(context.Context, waBinary.Node) error { sends++; return nil }
	eng.calls[call.id].peerMuteSeen = false
	if err := eng.answer(call, AnswerOptions{}); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if sends != 2 || eng.calls[call.id].acceptPending {
		t.Fatalf("the accept must go out on Answer whatever the mute_v2 state: sent %d, pending %v", sends, eng.calls[call.id].acceptPending)
	}
	eng.sendAccept(call.id, peerJID(), creatorJID())
	if sends != 2 {
		t.Fatal("a second sendAccept must be a no-op")
	}
}

func TestPreAcceptIsIdempotentAndInboundOnly(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	sends := 0
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		sends++
		action := node.Content.([]waBinary.Node)
		if action[0].Tag != "preaccept" {
			t.Fatalf("stanza = %+v, want <preaccept>", node.Content)
		}
		return nil
	}
	if err := call.PreAccept(); err != nil || sends != 1 {
		t.Fatalf("first PreAccept: err=%v sends=%d, want one preaccept", err, sends)
	}
	if err := call.PreAccept(); err != nil || sends != 1 {
		t.Fatalf("second PreAccept: err=%v sends=%d, want a no-op", err, sends)
	}

	eng2, call2 := testEngineWithIncomingCall()
	eng2.sendCallNode = func(context.Context, waBinary.Node) error { return nil }
	call2.setPhase(CallPhaseConnecting)
	if err := call2.PreAccept(); err == nil {
		t.Fatal("a call past ringing must refuse PreAccept")
	}

	eng3, call3 := testEngineWithOutgoingCall()
	eng3.sendCallNode = func(context.Context, waBinary.Node) error { return nil }
	if err := call3.PreAccept(); err == nil {
		t.Fatal("an outgoing call must refuse PreAccept")
	}
}

func errorAck(ackID, callID, code string) *waBinary.Node {
	return &waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"class": "call", "id": ackID, "error": code}, Content: []waBinary.Node{{
		Tag: "error", Attrs: waBinary.Attrs{"code": code, "call-id": callID},
	}}}
}

func TestErrorAckOnNonEssentialStanzaKeepsTheCall(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	eng.sendCallNode = func(context.Context, waBinary.Node) error { return nil }
	m := eng.calls[call.id]
	m.noteSentStanza("rl-1", "relaylatency")
	m.noteSentStanza("mute-1", "mute_v2")
	m.noteSentStanza("acc-1", "accept")

	eng.onCallAck(errorAck("rl-1", call.id, "500"))
	if eng.lookup(call.id) == nil {
		t.Fatal("a 500 on our relaylatency must not end the call")
	}
	eng.onCallAck(errorAck("mute-1", "", "500"))
	if eng.lookup(call.id) == nil {
		t.Fatal("a 500 on our mute_v2, even without call-id, must not end the call")
	}
	eng.onCallAck(errorAck("acc-1", call.id, "500"))
	if eng.lookup(call.id) != nil {
		t.Fatal("a 500 on the accept ends the call")
	}
}

func TestErrorAckOnUnknownStanzaStillEndsTheCall(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	eng.onCallAck(errorAck("whatever", call.id, "500"))
	if eng.lookup(call.id) != nil {
		t.Fatal("an error ack we cannot attribute keeps the previous teardown behaviour")
	}
}

func TestSendAcceptIsFollowedByMuteV2(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	var sent []waBinary.Node
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		sent = append(sent, node)
		return nil
	}
	eng.calls[call.id].acceptPending = true
	eng.sendAccept(call.id, peerJID(), creatorJID())
	if len(sent) != 2 {
		t.Fatalf("sent %d stanzas, want accept then mute_v2", len(sent))
	}
	tags := []string{sent[0].Content.([]waBinary.Node)[0].Tag, sent[1].Content.([]waBinary.Node)[0].Tag}
	if tags[0] != "accept" || tags[1] != "mute_v2" {
		t.Fatalf("stanza tags = %v, want [accept mute_v2]", tags)
	}
	if state := sent[1].Content.([]waBinary.Node)[0].AttrGetter().String("mute-state"); state != "0" {
		t.Fatalf("mute-state = %q, want 0", state)
	}
	m := eng.calls[call.id]
	if m.sentStanzas[sent[0].AttrGetter().String("id")] != "accept" || m.sentStanzas[sent[1].AttrGetter().String("id")] != "mute_v2" {
		t.Fatalf("sent stanza ids not tracked: %v", m.sentStanzas)
	}
}

func TestSendAcceptCarriesNoMetadata(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	var sent []waBinary.Node
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		sent = append(sent, node)
		return nil
	}
	eng.calls[call.id].acceptPending = true
	eng.sendAccept(call.id, peerJID(), creatorJID())
	accept := sent[0].Content.([]waBinary.Node)[0]
	for _, child := range accept.GetChildren() {
		if child.Tag == "metadata" {
			t.Fatal("accept must not carry the WA Web metadata child")
		}
	}
}

func TestMediaRelayEndpointOrderAndNext(t *testing.T) {
	rd := parseRelayData(relayNodeForLatencyTest())
	if order := mediaRelayEndpointOrder(rd, true); len(order) != 2 || order[0] != 0 || order[1] != 1 {
		t.Fatalf("inbound order = %v, want the FNA relay first then the outbound candidate", order)
	}
	if order := mediaRelayEndpointOrder(rd, false); len(order) != 2 || order[0] != 1 || order[1] != 0 {
		t.Fatalf("outbound order = %v, want the auth_token_id relay first", order)
	}
	tried := map[int]bool{0: true}
	ep, idx := nextMediaRelayEndpoint(rd, true, tried)
	if ep == nil || idx != 1 || ep.relayName != "sao2c01" {
		t.Fatalf("next = (%v, %d), want sao2c01 at index 1", ep, idx)
	}
	if ep, idx := nextMediaRelayEndpoint(rd, true, tried); ep != nil || idx != -1 {
		t.Fatalf("exhausted list must yield nil, got (%v, %d)", ep, idx)
	}
	if mediaRelayEndpointOrder(nil, true) != nil {
		t.Fatal("nil relay data has no order")
	}
}

func TestTerminateCallEndsWithTheGivenReason(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	var sent []waBinary.Node
	eng.sendCallNode = func(_ context.Context, node waBinary.Node) error {
		sent = append(sent, node)
		return nil
	}
	var reason string
	call.OnEnd(func(r string) { reason = r })
	if err := eng.terminateCall(call, EndReasonDownlinkTimeout); err != nil {
		t.Fatalf("terminate: %v", err)
	}
	if reason != EndReasonDownlinkTimeout {
		t.Fatalf("OnEnd reason = %q, want %q", reason, EndReasonDownlinkTimeout)
	}
	if len(sent) != 1 || sent[0].Content.([]waBinary.Node)[0].Tag != "terminate" {
		t.Fatalf("stanzas = %+v, want one <terminate>", sent)
	}
	if eng.lookup(call.id) != nil {
		t.Fatal("the call must be gone")
	}
}
