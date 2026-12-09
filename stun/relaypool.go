package stun

import (
	"crypto/rand"
	"encoding/binary"

	"github.com/rs/zerolog"
)

// Attributes of the in-channel registration the web client performs on each relay leg.
const (
	attrUsername       = 0x0006
	attrPriority       = 0x0024
	attrIceControlling = 0x802a

	// RelayICEPriority is the PRIORITY the web client puts on its in-channel bindings.
	RelayICEPriority uint32 = 16_777_215
)

// BuildSenderSubscription encodes the subscription to one SSRC: {1: {3: ssrc, 5: 0, 6: 0}}.
// Carried as SENDER-SUBSCRIPTIONS on the in-channel binding requests; with the peer's
// SSRC it tells the relay which stream to forward to this leg.
func BuildSenderSubscription(ssrc uint32) []byte {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/subscriptions.go#L25-L32
	var inner []byte
	inner = pbTag(inner, 3, 0)
	inner = binary.AppendUvarint(inner, uint64(ssrc))
	inner = pbTag(inner, 5, 0)
	inner = binary.AppendUvarint(inner, 0)
	inner = pbTag(inner, 6, 0)
	inner = binary.AppendUvarint(inner, 0)
	return pbLenDelim(nil, 1, inner)
}

// BuildSSRCSubscriptionList encodes the allocate's SSRC list: one {1: pid, 2: 1, 3: ssrc}
// entry per SSRC, ours first and then the peer's. Zero SSRCs are skipped.
func BuildSSRCSubscriptionList(selfPID uint32, selfSsrcs []uint32, peerPID uint32, peerSsrcs []uint32) []byte {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/subscriptions.go#L34-L56
	var out []byte
	out = appendSubscriptionEntries(out, selfPID, selfSsrcs)
	out = appendSubscriptionEntries(out, peerPID, peerSsrcs)
	return out
}

func appendSubscriptionEntries(out []byte, pid uint32, ssrcs []uint32) []byte {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/subscriptions.go#L42-L56
	for _, ssrc := range ssrcs {
		if ssrc == 0 {
			continue
		}
		var inner []byte
		inner = pbTag(inner, 1, 0)
		inner = binary.AppendUvarint(inner, uint64(pid))
		inner = pbTag(inner, 2, 0)
		inner = binary.AppendUvarint(inner, 1)
		inner = pbTag(inner, 3, 0)
		inner = binary.AppendUvarint(inner, uint64(ssrc))
		out = pbLenDelim(out, 1, inner)
	}
	return out
}

// BuildRelayBindingRequest builds the in-channel STUN binding the web client sends on a
// relay leg: USERNAME (when given), PRIORITY, ICE-CONTROLLING (random tie-breaker, when
// controlling), SENDER-SUBSCRIPTIONS (when given), then MESSAGE-INTEGRITY under
// integrityKey (when given) and FINGERPRINT (when asked).
func BuildRelayBindingRequest(transactionID [12]byte, username, integrityKey, senderSubscriptions []byte, controlling, fingerprint bool, log ...zerolog.Logger) []byte {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/stun.go#L126-L153
	var attrs []byte
	if len(username) > 0 {
		attrs = append(attrs, stunAttr(attrUsername, username)...)
	}
	var priority [4]byte
	binary.BigEndian.PutUint32(priority[:], RelayICEPriority)
	attrs = append(attrs, stunAttr(attrPriority, priority[:])...)
	if controlling {
		var tieBreaker [8]byte
		_, _ = rand.Read(tieBreaker[:])
		attrs = append(attrs, stunAttr(attrIceControlling, tieBreaker[:])...)
	}
	if len(senderSubscriptions) > 0 {
		attrs = append(attrs, stunAttr(attrRelayToken, senderSubscriptions)...)
	}
	var key []byte
	if len(integrityKey) > 0 {
		key = integrityKey
	}
	return EncodeStunRequest(MsgBindingRequest, transactionID, attrs, key, fingerprint, log...)
}

// BuildRelayAllocateWithSubscriptions builds the web client's allocate for a relay leg:
// the raw relay token, the SSRC list (ours and the peer's, from BuildSSRCSubscriptionList)
// and the XOR'd relay endpoint, under MESSAGE-INTEGRITY with the relay key.
func BuildRelayAllocateWithSubscriptions(transactionID [12]byte, relayToken, ssrcList []byte, endpointXor [6]byte, integrityKey []byte, log ...zerolog.Logger) []byte {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/stun.go#L115-L124
	lg := pickLog(log)
	attrs := stunAttr(attrRelayToken, relayToken)
	attrs = append(attrs, stunAttr(attrStreamDescriptors, ssrcList)...)
	wep := createWasmRelayEndpointAttr(endpointXor)
	attrs = append(attrs, stunAttr(attrWasmRelayEndpoint, wep[:])...)
	lg.Debug().Int("relay_token_bytes", len(relayToken)).Int("ssrc_list_bytes", len(ssrcList)).Msg("building relay allocate with subscriptions")
	return EncodeStunRequest(MsgAllocateRequest, transactionID, attrs, integrityKey, false, lg)
}
