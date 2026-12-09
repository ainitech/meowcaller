package meowcaller

import (
	"sync"
	"time"
)

// Relay downlink watchdog: an accepted call whose leg stops hearing the peer while its
// pongs and allocates are still answered re-allocates after 5 s and redials the relay 5 s
// later, with a doubling wait and at most three redials per call. Any authenticated RTP,
// SRTCP or app-data counts as downlink, so a peer in DTX keeps it quiet.
const (
	downlinkReallocateAfter = 5 * time.Second
	downlinkRedialAfter     = 5 * time.Second
	// downlinkRedialsPerEndpoint is how many redials (the other port, then the advertised
	// one) a relay gets before the call moves to the next relay endpoint.
	downlinkRedialsPerEndpoint = 2
	// downlinkSwitchAfter is the stall after the last redial of an endpoint before the
	// call moves to the next one.
	downlinkSwitchAfter = downlinkReallocateAfter + downlinkRedialAfter
)

// EndReasonDownlinkTimeout is the Call end reason when every relay endpoint of the call was
// dialled and none delivered the peer's media.
const EndReasonDownlinkTimeout = "downlink_timeout_all_relays"

type downlinkAction int

const (
	downlinkNone downlinkAction = iota
	downlinkReallocate
	downlinkRedial
	downlinkSwitchEndpoint
)

type downlinkWatchdog struct {
	mu           sync.Mutex
	stalledSince time.Time
	reallocated  bool
	redials      int
}

// tick is called once per keepalive on an accepted call and returns what to do now; for
// downlinkRedial the attempt number (1-based) is returned as well.
func (w *downlinkWatchdog) tick(now time.Time) (downlinkAction, int) {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/bceb268c846763a2cd0b494da830a54aacdc3818/packages/voip-media/src/relay/WaRelayDownlinkWatchdog.ts#L42-L62
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stalledSince.IsZero() {
		w.stalledSince = now
		return downlinkNone, 0
	}
	stalled := now.Sub(w.stalledSince)
	if !w.reallocated {
		if stalled < downlinkReallocateAfter {
			return downlinkNone, 0
		}
		w.reallocated = true
		return downlinkReallocate, 0
	}
	if w.redials >= downlinkRedialsPerEndpoint {
		// Both ports of this relay were tried; the next relay gets its turn.
		if stalled < downlinkSwitchAfter {
			return downlinkNone, 0
		}
		w.stalledSince = now
		w.reallocated = false
		return downlinkSwitchEndpoint, 0
	}
	redialAfter := downlinkReallocateAfter + downlinkRedialAfter*time.Duration(1<<w.redials)
	if stalled < redialAfter {
		return downlinkNone, 0
	}
	w.redials++
	w.stalledSince = now
	w.reallocated = false
	return downlinkRedial, w.redials
}

// reset starts the watchdog over for a new relay endpoint: no stall, no redials.
func (w *downlinkWatchdog) reset() {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/bceb268c846763a2cd0b494da830a54aacdc3818/packages/voip-media/src/relay/WaRelayDownlinkWatchdog.ts#L69-L73
	w.mu.Lock()
	w.stalledSince = time.Time{}
	w.reallocated = false
	w.redials = 0
	w.mu.Unlock()
}

// notePeerMedia records authenticated downlink from the peer and clears the stall.
func (w *downlinkWatchdog) notePeerMedia() {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/bceb268c846763a2cd0b494da830a54aacdc3818/packages/voip-media/src/relay/WaRelayDownlinkWatchdog.ts#L64-L67
	w.mu.Lock()
	w.stalledSince = time.Time{}
	w.reallocated = false
	w.mu.Unlock()
}
