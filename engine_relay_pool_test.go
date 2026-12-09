package meowcaller

import (
	"encoding/base64"
	"encoding/binary"
	"testing"

	"github.com/purpshell/meowcaller/rtp"
	"github.com/rs/zerolog"
	waBinary "go.mau.fi/whatsmeow/binary"
)

func poolRelayNodeForTest() *waBinary.Node {
	return &waBinary.Node{Tag: "relay", Content: []waBinary.Node{
		{Tag: "key", Content: []byte("relay-key")},
		{Tag: "token", Attrs: waBinary.Attrs{"id": "0"}, Content: []byte("tok0")},
		{Tag: "token", Attrs: waBinary.Attrs{"id": "1"}, Content: []byte("tok1")},
		{Tag: "auth_token", Attrs: waBinary.Attrs{"id": "3"}, Content: []byte("auth3")},
		// far relay, advertised on 3480, signs with token 1 and auth token 3
		{Tag: "te2", Attrs: waBinary.Attrs{"relay_id": "9", "relay_name": "sao2c01", "token_id": "1", "auth_token_id": "3", "c2r_rtt": "41"}, Content: []byte{10, 0, 0, 2, 0x0d, 0x98}},
		// near relay, no auth token
		{Tag: "te2", Attrs: waBinary.Attrs{"relay_id": "7", "relay_name": "gru1c02", "token_id": "0", "is_fna": "1", "c2r_rtt": "23"}, Content: []byte{10, 0, 0, 1, 0x0d, 0x96}},
		// same address again on another port: one leg per relay
		{Tag: "te2", Attrs: waBinary.Attrs{"relay_id": "7", "relay_name": "gru1c02", "token_id": "0", "c2r_rtt": "23"}, Content: []byte{10, 0, 0, 1, 0x0d, 0x98}},
		// no RTT: last
		{Tag: "te2", Attrs: waBinary.Attrs{"relay_id": "11", "relay_name": "mia1c01", "token_id": "0"}, Content: []byte{10, 0, 0, 3, 0x0d, 0x96}},
	}}
}

func TestRelayPoolEndpointsFollowTheWebClient(t *testing.T) {
	rd := parseRelayData(poolRelayNodeForTest())
	if len(rd.relayAuthTokens) != 4 || string(rd.relayAuthTokens[3]) != "auth3" {
		t.Fatalf("auth tokens = %q, want index 3 = auth3", rd.relayAuthTokens)
	}
	legs, eps := relayPoolEndpoints(rd)
	if len(legs) != 3 || len(eps) != 3 {
		t.Fatalf("legs = %+v, want one per distinct relay address", legs)
	}
	if legs[0].Name != "gru1c02" || legs[1].Name != "sao2c01" || legs[2].Name != "mia1c01" {
		t.Fatalf("order = %s %s %s, want nearest RTT first and no-RTT last", legs[0].Name, legs[1].Name, legs[2].Name)
	}
	for _, leg := range legs {
		if leg.Port != 3478 || leg.ICEPwd != "relay-key" {
			t.Fatalf("leg %+v, want port 3478 and the relay key as ICE pwd", leg)
		}
	}
	if legs[0].ICEUfrag != base64.StdEncoding.EncodeToString([]byte("tok0")) {
		t.Fatalf("gru1c02 ufrag = %q, want its token in base64", legs[0].ICEUfrag)
	}
	if legs[1].ICEUfrag != base64.StdEncoding.EncodeToString([]byte("auth3")) || legs[1].ID != "10.0.0.2:3478#3" {
		t.Fatalf("sao2c01 = %+v, want the auth token as ufrag and the auth token id in the leg id", legs[1])
	}
}

func TestRelayPoolSubscriptionFollowsThePeerDeviceAndVideo(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.localVideo, m.remoteVideo = false, false
	m.peerLID = acceptingPeerDevice(25).String()
	var streamSsrcs [9]uint32
	for i := range streamSsrcs {
		streamSsrcs[i] = uint32(100 + i)
	}

	sub := eng.relayPoolSubscriptionFor(call.ID(), 0x11, streamSsrcs, zerolog.Nop())
	wantPeer, _ := rtp.DeriveWasmParticipantSsrc(call.ID(), rtp.FormatE2ESrtpParticipantID(acceptingPeerDevice(25).String()), 0)
	if len(sub.selfSsrcs) != 1 || sub.selfSsrcs[0] != 0x11 || len(sub.peerSsrcs) != 1 || sub.peerSsrcs[0] != wantPeer {
		t.Fatalf("audio subscription = %+v, want our audio SSRC and the peer device's audio SSRC %d", sub, wantPeer)
	}

	m.peerLID = peerJID().String()
	m.localVideo = true
	sub = eng.relayPoolSubscriptionFor(call.ID(), 0x11, streamSsrcs, zerolog.Nop())
	if len(sub.selfSsrcs) != 6 || sub.selfSsrcs[0] != 100 || sub.selfSsrcs[5] != 105 || len(sub.peerSsrcs) != 6 {
		t.Fatalf("video subscription = %+v, want six slots each side", sub)
	}
	wantPeerVideo, _ := rtp.DeriveWasmParticipantSsrc(call.ID(), rtp.FormatE2ESrtpParticipantID(peerJID().String()), rtp.VideoSlotWord)
	if sub.peerSsrcs[3] != wantPeerVideo {
		t.Fatalf("peer video SSRC = %d at slot index 3, want %d (slot word 2)", sub.peerSsrcs[3], wantPeerVideo)
	}
}

func stunTypeOf(b []byte) uint16 { return binary.BigEndian.Uint16(b[0:2]) }

func TestRelayPoolRegistrationPackets(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	rd := parseRelayData(poolRelayNodeForTest())
	legs, eps := relayPoolEndpoints(rd)
	byID := map[string]*relayEndpoint{}
	for i, leg := range legs {
		byID[leg.ID] = eps[i]
	}
	var streamSsrcs [9]uint32
	registration, consent, ping := eng.relayPoolPackets(call.ID(), rd, byID, 0x11, streamSsrcs, zerolog.Nop())

	// sao2c01 signs with the auth token: binding under the auth token, binding under the
	// token, bare binding, allocate.
	packets := registration(legs[1], "LOCAL")
	if len(packets) != 4 {
		t.Fatalf("sao2c01 registration = %d packets, want 4", len(packets))
	}
	for i := 0; i < 3; i++ {
		if stunTypeOf(packets[i]) != 0x0001 {
			t.Fatalf("packet %d type %#x, want binding request", i, stunTypeOf(packets[i]))
		}
	}
	if stunTypeOf(packets[3]) != 0x0003 {
		t.Fatalf("last packet type %#x, want allocate", stunTypeOf(packets[3]))
	}
	wantUser := []byte(base64.StdEncoding.EncodeToString([]byte("auth3")) + ":LOCAL")
	if !containsBytes(packets[0], wantUser) {
		t.Fatalf("first binding lacks USERNAME %q", wantUser)
	}
	wantToken := []byte(base64.StdEncoding.EncodeToString([]byte("tok1")) + ":LOCAL")
	if !containsBytes(packets[1], wantToken) {
		t.Fatalf("second binding lacks USERNAME %q", wantToken)
	}
	if !containsBytes(packets[3], []byte("tok1")) {
		t.Fatal("allocate lacks the raw relay token")
	}

	// gru1c02 has no auth token: its ufrag is the token, so one authenticated binding.
	if got := registration(legs[0], "LOCAL"); len(got) != 3 {
		t.Fatalf("gru1c02 registration = %d packets, want 3", len(got))
	}
	// Without a local ufrag there is nothing to authenticate: bare binding + allocate.
	if got := registration(legs[0], ""); len(got) != 2 {
		t.Fatalf("registration without local ufrag = %d packets, want 2", len(got))
	}
	if got := consent(legs[1], "LOCAL"); len(got) != 2 {
		t.Fatalf("consent = %d packets, want the two authenticated bindings", len(got))
	}
	if p := ping(); len(p) != 20 || stunTypeOf(p) != 0x0801 {
		t.Fatalf("ping = %x, want a 20-byte WhatsApp ping", p)
	}
}

func containsBytes(haystack, needle []byte) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if string(haystack[i:i+len(needle)]) == string(needle) {
			return true
		}
	}
	return false
}

func TestRelayPoolSubscriptionUsesTheLearntPeerAudioSSRC(t *testing.T) {
	eng, call := testEngineWithOutgoingCall()
	m := eng.calls[call.ID()]
	m.localVideo, m.remoteVideo = false, false
	m.peerLID = peerJID().String()
	m.peerAudioSSRC = 0x5a5a0001
	var streamSsrcs [9]uint32
	sub := eng.relayPoolSubscriptionFor(call.ID(), 0x11, streamSsrcs, zerolog.Nop())
	if len(sub.peerSsrcs) != 1 || sub.peerSsrcs[0] != 0x5a5a0001 {
		t.Fatalf("peer subscription = %v, want the learnt audio SSRC", sub.peerSsrcs)
	}
}
