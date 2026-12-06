package meowcaller

import (
	"testing"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func ownAccountJIDs() []types.JID {
	return []types.JID{
		types.NewJID("5511999990000", types.DefaultUserServer),
		types.NewJID("111111111111111", "lid"),
	}
}

func rejectEvent(callID string, from types.JID) *events.CallReject {
	return &events.CallReject{BasicCallMeta: types.BasicCallMeta{CallID: callID, From: from, CallCreator: creatorJID()}}
}

func TestRejectFromHostedDeviceKeepsTheInboundCallAnswerable(t *testing.T) {
	// Source of truth: patch notes 2026-12-06, production log autoteste-2 (CALL_REJECT hosted 4 ms after CALL_OFFER, then "unknown call" on accept)
	eng, call := testEngineWithIncomingCall()
	eng.c.ownGroupJIDs = func() []types.JID {
		return []types.JID{types.NewJID("5511999990000", types.DefaultUserServer), types.NewJID("111111111111111", "lid")}
	}
	var got *CallRejectEvent
	eng.c.OnCallReject(func(ev *CallRejectEvent) { got = ev })

	hosted := types.JID{User: "5511999990000", Device: 99, Server: "hosted.lid"}
	eng.onReject(rejectEvent(call.id, hosted))

	if eng.lookup(call.id) == nil {
		t.Fatal("call purged by a hosted-device reject; the offer is still ringing here")
	}
	if got == nil || got.Final || got.Device != "hosted" || got.From != hosted {
		t.Fatalf("reject event = %+v, want hosted, not final", got)
	}
	if call.State() == CallPhaseEnded {
		t.Fatal("call must stay answerable")
	}

	companion := types.JID{User: "5511999990000", Device: 3, Server: types.DefaultUserServer}
	eng.onReject(rejectEvent(call.id, companion))
	if eng.lookup(call.id) == nil || got.Device != "companion" || got.Final {
		t.Fatalf("a companion of our own account must not end the call either: %+v", got)
	}
}

func TestRejectFromThisDeviceEndsTheInboundCall(t *testing.T) {
	eng, call := testEngineWithIncomingCall()
	self := types.NewJID("111111111111111", "lid")
	self.Device = 7
	eng.c.ownGroupJIDs = func() []types.JID {
		return []types.JID{types.NewJID("5511999990000", types.DefaultUserServer), self}
	}
	var got *CallRejectEvent
	eng.c.OnCallReject(func(ev *CallRejectEvent) { got = ev })
	eng.onReject(rejectEvent(call.id, self))
	if eng.lookup(call.id) != nil {
		t.Fatal("our own reject must end the call")
	}
	if got == nil || !got.Final || got.Device != "companion" {
		t.Fatalf("reject event = %+v, want final from this companion device", got)
	}
}

func TestRejectOnOutgoingCallStaysFinal(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	eng.c.ownGroupJIDs = ownAccountJIDs
	var got *CallRejectEvent
	eng.c.OnCallReject(func(ev *CallRejectEvent) { got = ev })
	eng.onReject(rejectEvent(call.id, peerJID()))
	if eng.lookup(call.id) != nil {
		t.Fatal("the callee's reject ends an outgoing call")
	}
	if got == nil || !got.Final || got.Device != "primary" {
		t.Fatalf("reject event = %+v, want final from the peer's primary", got)
	}
}

func TestRejectDeviceLabel(t *testing.T) {
	cases := map[string]types.JID{
		"hosted":    {User: "1", Device: 99, Server: "hosted.lid"},
		"primary":   {User: "1", Server: types.DefaultUserServer},
		"companion": {User: "1", Device: 12, Server: "lid"},
	}
	for want, jid := range cases {
		if got := rejectDeviceLabel(jid); got != want {
			t.Errorf("%s: got %q", want, got)
		}
	}
}
