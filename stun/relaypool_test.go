package stun

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestBuildSenderSubscriptionBytes(t *testing.T) {
	got := BuildSenderSubscription(0x01020304)
	// {1: {3: 0x01020304, 5: 0, 6: 0}}: 0x18 + varint(16909060) = 84 86 88 08, 0x28 00, 0x30 00.
	want := []byte{0x0a, 0x09, 0x18, 0x84, 0x86, 0x88, 0x08, 0x28, 0x00, 0x30, 0x00}
	if !bytes.Equal(got, want) {
		t.Fatalf("sender subscription = %x, want %x", got, want)
	}
}

func TestBuildSSRCSubscriptionListEntries(t *testing.T) {
	got := BuildSSRCSubscriptionList(0, []uint32{0x10, 0}, 0, []uint32{0x20})
	// {1: 0, 2: 1, 3: 0x10} then {1: 0, 2: 1, 3: 0x20}; the zero SSRC is skipped.
	want := []byte{
		0x0a, 0x06, 0x08, 0x00, 0x10, 0x01, 0x18, 0x10,
		0x0a, 0x06, 0x08, 0x00, 0x10, 0x01, 0x18, 0x20,
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("ssrc list = %x, want %x", got, want)
	}
}

func stunAttrTypes(t *testing.T, msg []byte) []uint16 {
	t.Helper()
	if len(msg) < 20 {
		t.Fatalf("message too short: %d", len(msg))
	}
	msgLen := int(binary.BigEndian.Uint16(msg[2:4]))
	if msgLen != len(msg)-20 {
		t.Fatalf("length field = %d, body = %d", msgLen, len(msg)-20)
	}
	var types []uint16
	off := 20
	for off+4 <= len(msg) {
		typ := binary.BigEndian.Uint16(msg[off:])
		l := int(binary.BigEndian.Uint16(msg[off+2:]))
		types = append(types, typ)
		off += 4 + l + pad4(l)
	}
	return types
}

func TestBuildRelayBindingRequestShapes(t *testing.T) {
	var tx [12]byte
	subs := BuildSenderSubscription(7)
	full := BuildRelayBindingRequest(tx, []byte("token:ufrag"), []byte("key"), subs, true, true)
	if binary.BigEndian.Uint16(full[0:2]) != MsgBindingRequest {
		t.Fatalf("type = %#x, want binding request", binary.BigEndian.Uint16(full[0:2]))
	}
	want := []uint16{attrUsername, attrPriority, attrIceControlling, attrRelayToken, attrMessageIntegrity, attrFingerprint}
	if got := stunAttrTypes(t, full); !equalU16(got, want) {
		t.Fatalf("authenticated binding attrs = %#x, want %#x", got, want)
	}
	bare := BuildRelayBindingRequest(tx, nil, nil, subs, false, false)
	want = []uint16{attrPriority, attrRelayToken}
	if got := stunAttrTypes(t, bare); !equalU16(got, want) {
		t.Fatalf("bare binding attrs = %#x, want %#x", got, want)
	}
	// PRIORITY is the web client's fixed value.
	if binary.BigEndian.Uint32(bare[24:28]) != RelayICEPriority {
		t.Fatalf("priority = %d, want %d", binary.BigEndian.Uint32(bare[24:28]), RelayICEPriority)
	}
}

func TestBuildRelayAllocateWithSubscriptionsShape(t *testing.T) {
	var tx [12]byte
	list := BuildSSRCSubscriptionList(0, []uint32{1}, 0, []uint32{2})
	endpointXor, ok := EncodeXorRelayEndpoint("10.0.0.1", 3478)
	if !ok {
		t.Fatal("endpoint xor")
	}
	msg := BuildRelayAllocateWithSubscriptions(tx, []byte("tok"), list, endpointXor, []byte("key"))
	if binary.BigEndian.Uint16(msg[0:2]) != MsgAllocateRequest {
		t.Fatalf("type = %#x, want allocate request", binary.BigEndian.Uint16(msg[0:2]))
	}
	want := []uint16{attrRelayToken, attrStreamDescriptors, attrWasmRelayEndpoint, attrMessageIntegrity}
	if got := stunAttrTypes(t, msg); !equalU16(got, want) {
		t.Fatalf("allocate attrs = %#x, want %#x", got, want)
	}
}

func equalU16(a, b []uint16) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
