package meowcaller

import (
	"testing"
	"time"
)

func TestDownlinkWatchdogSchedule(t *testing.T) {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/bceb268c846763a2cd0b494da830a54aacdc3818/packages/voip-media/src/relay/WaRelayDownlinkWatchdog.ts#L42-L62
	var w downlinkWatchdog
	t0 := time.Unix(1_000, 0)
	tickAt := func(d time.Duration) (downlinkAction, int) { return w.tick(t0.Add(d)) }
	if a, _ := tickAt(0); a != downlinkNone {
		t.Fatal("the first tick opens the stall clock")
	}
	if a, _ := tickAt(4 * time.Second); a != downlinkNone {
		t.Fatal("no action before 5 s")
	}
	if a, _ := tickAt(5 * time.Second); a != downlinkReallocate {
		t.Fatal("re-allocate at 5 s")
	}
	if a, _ := tickAt(9 * time.Second); a != downlinkNone {
		t.Fatal("re-allocate fires once; the redial waits")
	}
	if a, n := tickAt(10 * time.Second); a != downlinkRedial || n != 1 {
		t.Fatalf("first redial (other port) at 10 s, got (%v, %d)", a, n)
	}
	// The stall clock restarts at the redial: re-allocate at +5 s, second redial at +15 s.
	if a, _ := tickAt(15 * time.Second); a != downlinkReallocate {
		t.Fatal("re-allocate again 5 s after the first redial")
	}
	if a, n := tickAt(25 * time.Second); a != downlinkRedial || n != 2 {
		t.Fatalf("second redial (advertised port) at 25 s, got (%v, %d)", a, n)
	}
	if a, _ := tickAt(30 * time.Second); a != downlinkReallocate {
		t.Fatal("re-allocate again after the second redial")
	}
	if a, _ := tickAt(34 * time.Second); a != downlinkNone {
		t.Fatal("the endpoint switch waits 10 s after the last redial")
	}
	if a, _ := tickAt(35 * time.Second); a != downlinkSwitchEndpoint {
		t.Fatal("both ports tried: switch to the next relay endpoint at 35 s")
	}
	// Without a reset (switch failed), the switch is asked again on the same cadence.
	if a, _ := tickAt(40 * time.Second); a != downlinkReallocate {
		t.Fatal("re-allocate marker again after the switch request")
	}
	if a, _ := tickAt(45 * time.Second); a != downlinkSwitchEndpoint {
		t.Fatal("switch asked again 10 s later while still stalled")
	}

	w.reset()
	if a, _ := tickAt(50 * time.Second); a != downlinkNone {
		t.Fatal("after a reset the new endpoint starts with a fresh stall clock")
	}
	if a, _ := tickAt(55 * time.Second); a != downlinkReallocate {
		t.Fatal("the new endpoint re-allocates at its own 5 s")
	}
	if a, n := tickAt(60 * time.Second); a != downlinkRedial || n != 1 {
		t.Fatalf("the new endpoint gets its own redials, got (%v, %d)", a, n)
	}
}

func TestDownlinkWatchdogPeerMediaClearsTheStallButNotTheRedialCount(t *testing.T) {
	var w downlinkWatchdog
	t0 := time.Unix(1_000, 0)
	w.tick(t0)
	w.tick(t0.Add(5 * time.Second))
	if a, n := w.tick(t0.Add(10 * time.Second)); a != downlinkRedial || n != 1 {
		t.Fatal("setup: first redial")
	}
	w.notePeerMedia()
	if a, _ := w.tick(t0.Add(11 * time.Second)); a != downlinkNone {
		t.Fatal("peer media reopens the stall clock from scratch")
	}
	if a, _ := w.tick(t0.Add(16 * time.Second)); a != downlinkReallocate {
		t.Fatal("a new stall re-allocates 5 s after it opened")
	}
	if a, n := w.tick(t0.Add(26 * time.Second)); a != downlinkRedial || n != 2 {
		t.Fatalf("the redial count carries across stalls: got (%v, %d), want attempt 2 at 5 + 10 s", a, n)
	}
}

func TestRedialPortFlipsBetweenTheWebClientPorts(t *testing.T) {
	// Source of truth: https://github.com/vinikjkkj/zapo/blob/702fefc/packages/voip-media/src/relay/relay-info.ts#L88-L95
	if flipRelayPort(3478) != 3480 || flipRelayPort(3480) != 3478 || flipRelayPort(443) != 443 {
		t.Fatal("flipRelayPort must swap 3478 and 3480 and leave other ports alone")
	}
	cases := []struct {
		advertised uint16
		attempt    int
		want       uint16
	}{
		{3478, 1, 3480}, {3478, 2, 3478}, {3478, 3, 3480},
		{3480, 1, 3478}, {3480, 2, 3480},
		{443, 1, 443}, {443, 2, 443},
	}
	for _, c := range cases {
		if got := redialPort(c.advertised, c.attempt); got != c.want {
			t.Errorf("redialPort(%d, %d) = %d, want %d", c.advertised, c.attempt, got, c.want)
		}
	}
}
