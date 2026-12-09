package relay

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

// WADTLSFingerprint is the DTLS certificate fingerprint every WhatsApp relay presents; it
// goes into the answer we build for the relay so the handshake verifies.
const WADTLSFingerprint = "sha-256 F9:CA:0C:98:A3:CC:71:D6:42:CE:5A:E2:53:D2:15:20:D3:1B:BA:D8:57:A4:F0:AF:BE:0B:FB:F3:6B:0C:A0:68"

// PoolDataChannelLabel is the data channel the web client opens on each relay leg.
const PoolDataChannelLabel = "wa-web-call"

var poolWebRTCAPI = func() *webrtc.API {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L30-L34
	var s webrtc.SettingEngine
	s.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	return webrtc.NewAPI(webrtc.WithSettingEngine(s))
}()

var (
	reSetup       = regexp.MustCompile(`a=setup:actpass`)
	reUfragLine   = regexp.MustCompile(`a=ice-ufrag:[^\r\n]+`)
	rePwdLine     = regexp.MustCompile(`a=ice-pwd:[^\r\n]+`)
	reFingerprint = regexp.MustCompile(`a=fingerprint:[^\r\n]+`)
	reMaxMsg      = regexp.MustCompile(`a=max-message-size:[^\r\n]+`)
	reIceOptions  = regexp.MustCompile(`a=ice-options:[^\r\n]+\r?\n`)
	reCandidate   = regexp.MustCompile(`a=candidate:[^\r\n]+\r?\n`)
	reEndCand     = regexp.MustCompile(`a=end-of-candidates\r?\n?`)
	reUfrag       = regexp.MustCompile(`a=ice-ufrag:([^\r\n]+)`)
)

// relayAnswerSDP turns our offer SDP into the answer the relay would give: it is the
// passive DTLS side with the known fingerprint, its ICE credentials are the token and the
// relay key, and its only candidate is the relay address.
func relayAnswerSDP(offerSDP string, ep LegEndpoint) string {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L284-L302
	out := reSetup.ReplaceAllString(offerSDP, "a=setup:passive")
	out = reUfragLine.ReplaceAllString(out, "a=ice-ufrag:"+ep.ICEUfrag)
	out = rePwdLine.ReplaceAllString(out, "a=ice-pwd:"+ep.ICEPwd)
	out = reFingerprint.ReplaceAllString(out, "a=fingerprint:"+WADTLSFingerprint)
	out = reMaxMsg.ReplaceAllString(out, "a=max-message-size:1500")
	out = reIceOptions.ReplaceAllString(out, "")
	out = reCandidate.ReplaceAllString(out, "")
	out = reEndCand.ReplaceAllString(out, "")
	candidate := fmt.Sprintf("a=candidate:2 1 udp 2122262783 %s %d typ host generation 0 network-cost 5", ep.IP, ep.Port)
	return out + candidate + "\r\n" + "a=end-of-candidates" + "\r\n"
}

func localUfragOf(sdp string) string {
	if m := reUfrag.FindStringSubmatch(sdp); len(m) > 1 {
		return m[1]
	}
	return ""
}

type webrtcLeg struct {
	pc         *webrtc.PeerConnection
	dc         *webrtc.DataChannel
	localUfrag string
	closeOnce  sync.Once
}

func (l *webrtcLeg) Send(data []byte) error { return l.dc.Send(data) }

func (l *webrtcLeg) LocalUfrag() string { return l.localUfrag }

func (l *webrtcLeg) Close() error {
	var err error
	l.closeOnce.Do(func() {
		_ = l.dc.Close()
		err = l.pc.Close()
	})
	return err
}

// dialWebRTCLeg opens one relay leg the way the web client does: a PeerConnection whose
// offer we answer ourselves with the relay's ICE credentials and fingerprint, and one
// unordered data channel. It returns once the channel is open.
//
// NOT VALIDATED: live-relay only.
func dialWebRTCLeg(ctx context.Context, ep LegEndpoint, onMessage func([]byte), onClose func(error)) (poolLeg, error) {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L179-L282
	pc, err := poolWebRTCAPI.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, fmt.Errorf("relay peer connection: %w", err)
	}
	leg := &webrtcLeg{pc: pc}
	fail := func(err error) (poolLeg, error) {
		_ = pc.Close()
		return nil, err
	}
	opened := make(chan struct{})
	var openOnce sync.Once
	failed := make(chan error, 1)
	var closeOnce sync.Once
	ended := func(err error) {
		closeOnce.Do(func() {
			select {
			case failed <- err:
			default:
			}
			onClose(err)
		})
	}
	pc.OnICEConnectionStateChange(func(s webrtc.ICEConnectionState) {
		if s == webrtc.ICEConnectionStateFailed || s == webrtc.ICEConnectionStateDisconnected {
			ended(fmt.Errorf("relay ice %s", s))
		}
	})
	ordered := false
	dc, err := pc.CreateDataChannel(PoolDataChannelLabel, &webrtc.DataChannelInit{Ordered: &ordered})
	if err != nil {
		return fail(fmt.Errorf("relay data channel: %w", err))
	}
	leg.dc = dc
	dc.OnOpen(func() { openOnce.Do(func() { close(opened) }) })
	dc.OnClose(func() { ended(errors.New("relay data channel closed")) })
	dc.OnMessage(func(msg webrtc.DataChannelMessage) { onMessage(msg.Data) })

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return fail(fmt.Errorf("relay offer: %w", err))
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		return fail(fmt.Errorf("relay local description: %w", err))
	}
	leg.localUfrag = localUfragOf(offer.SDP)
	answer := webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: relayAnswerSDP(offer.SDP, ep)}
	if err := pc.SetRemoteDescription(answer); err != nil {
		return fail(fmt.Errorf("relay remote description: %w", err))
	}
	select {
	case <-opened:
		return leg, nil
	case err := <-failed:
		return fail(err)
	case <-ctx.Done():
		return fail(fmt.Errorf("relay leg did not open: %w", ctx.Err()))
	}
}
