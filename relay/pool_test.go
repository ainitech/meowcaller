package relay

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeLeg struct {
	mu     sync.Mutex
	sent   [][]byte
	closed bool
	ufrag  string
}

func (l *fakeLeg) Send(b []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sent = append(l.sent, append([]byte(nil), b...))
	return nil
}
func (l *fakeLeg) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	return nil
}
func (l *fakeLeg) LocalUfrag() string { return l.ufrag }
func (l *fakeLeg) sentCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.sent)
}
func (l *fakeLeg) sentPackets() [][]byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([][]byte(nil), l.sent...)
}

type fakeDialer struct {
	mu       sync.Mutex
	legs     map[string]*fakeLeg
	messages map[string]func([]byte)
	fail     map[string]error
	dialed   []string
}

func newFakeDialer() *fakeDialer {
	return &fakeDialer{legs: map[string]*fakeLeg{}, messages: map[string]func([]byte){}, fail: map[string]error{}}
}

func (d *fakeDialer) dial(_ context.Context, ep LegEndpoint, onMessage func([]byte), _ func(error)) (poolLeg, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dialed = append(d.dialed, ep.ID)
	if err := d.fail[ep.ID]; err != nil {
		return nil, err
	}
	leg := &fakeLeg{ufrag: "local-" + ep.ID}
	d.legs[ep.ID] = leg
	d.messages[ep.ID] = onMessage
	return leg, nil
}

func (d *fakeDialer) deliver(id string, data []byte) {
	d.mu.Lock()
	fn := d.messages[id]
	d.mu.Unlock()
	fn(data)
}

func testEndpoints(n int) []LegEndpoint {
	out := make([]LegEndpoint, 0, n)
	for i := 0; i < n; i++ {
		id := string(rune('a' + i))
		out = append(out, LegEndpoint{ID: id, Name: "relay-" + id, IP: "10.0.0." + id, Port: 3478, ICEUfrag: "tok" + id, ICEPwd: "key"})
	}
	return out
}

func TestPoolDialsEveryEndpointUpToTheCapAndBroadcasts(t *testing.T) {
	d := newFakeDialer()
	var registered []string
	var regMu sync.Mutex
	pool := NewPool(PoolConfig{
		Endpoints: testEndpoints(4), MaxDial: 3, MaxOpen: 3,
		Registration: func(ep LegEndpoint, ufrag string) [][]byte {
			regMu.Lock()
			registered = append(registered, ep.ID+"/"+ufrag)
			regMu.Unlock()
			return [][]byte{[]byte("reg-" + ep.ID)}
		},
		Ping: func() []byte { return []byte("ping") },
		dial: d.dial,
	})
	defer pool.Close()
	if err := pool.Dial(context.Background()); err != nil {
		t.Fatalf("dial: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for pool.OpenCount() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if pool.OpenCount() != 3 || len(d.dialed) != 3 {
		t.Fatalf("open=%d dialed=%v, want 3 legs from 4 endpoints (MaxDial 3)", pool.OpenCount(), d.dialed)
	}
	regMu.Lock()
	gotReg := len(registered)
	regMu.Unlock()
	if gotReg < 3 || !strings.Contains(strings.Join(registered, ","), "a/local-a") {
		t.Fatalf("registration calls = %v, want one per open leg with its local ufrag", registered)
	}

	if _, err := pool.Send([]byte("rtp")); err != nil {
		t.Fatalf("send: %v", err)
	}
	for _, id := range []string{"a", "b", "c"} {
		found := false
		for _, pkt := range d.legs[id].sentPackets() {
			if string(pkt) == "rtp" {
				found = true
			}
		}
		if !found {
			t.Fatalf("leg %s did not receive the broadcast: %q", id, d.legs[id].sentPackets())
		}
	}
}

func TestPoolRecvFansInFromAnyLegAndClosesCleanly(t *testing.T) {
	d := newFakeDialer()
	pool := NewPool(PoolConfig{Endpoints: testEndpoints(2), MaxOpen: 2, dial: d.dial})
	if err := pool.Dial(context.Background()); err != nil {
		t.Fatalf("dial: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for pool.OpenCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	d.deliver("a", []byte("from-a"))
	d.deliver("b", []byte("from-b"))
	buf := make([]byte, 64)
	got := map[string]bool{}
	for i := 0; i < 2; i++ {
		n, err := pool.Recv(buf)
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		got[string(buf[:n])] = true
	}
	if !got["from-a"] || !got["from-b"] {
		t.Fatalf("received %v, want packets from both legs", got)
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := pool.Recv(buf); !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("recv after close = %v, want ErrPoolClosed", err)
	}
	for id, leg := range d.legs {
		if !leg.closed {
			t.Fatalf("leg %s not closed", id)
		}
	}
}

func TestPoolToleratesFailedDialsAndFailsWhenNoneOpens(t *testing.T) {
	d := newFakeDialer()
	d.fail["a"] = errors.New("ice failed")
	pool := NewPool(PoolConfig{Endpoints: testEndpoints(2), dial: d.dial})
	defer pool.Close()
	if err := pool.Dial(context.Background()); err != nil {
		t.Fatalf("dial with one failure: %v", err)
	}
	if pool.OpenCount() != 1 {
		t.Fatalf("open = %d, want the one leg that connected", pool.OpenCount())
	}

	d2 := newFakeDialer()
	d2.fail["a"] = errors.New("ice failed")
	d2.fail["b"] = errors.New("timeout")
	pool2 := NewPool(PoolConfig{Endpoints: testEndpoints(2), dial: d2.dial})
	defer pool2.Close()
	if err := pool2.Dial(context.Background()); !errors.Is(err, ErrNoRelayLeg) {
		t.Fatalf("dial with every leg failing = %v, want ErrNoRelayLeg", err)
	}
}

func TestPoolEnforcesTheOpenCap(t *testing.T) {
	d := newFakeDialer()
	var capped []string
	var cappedMu sync.Mutex
	pool := NewPool(PoolConfig{Endpoints: testEndpoints(3), MaxDial: 3, MaxOpen: 2, dial: d.dial, OnLegCapped: func(ep LegEndpoint) {
		cappedMu.Lock()
		capped = append(capped, ep.ID)
		cappedMu.Unlock()
	}})
	defer pool.Close()
	if err := pool.Dial(context.Background()); err != nil {
		t.Fatalf("dial: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(d.dialed) < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if pool.OpenCount() != 2 {
		t.Fatalf("open = %d, want the cap of 2", pool.OpenCount())
	}
	closed := 0
	for _, leg := range d.legs {
		if leg.closed {
			closed++
		}
	}
	if closed != 1 {
		t.Fatalf("closed legs = %d, want the one over the cap", closed)
	}
	cappedMu.Lock()
	defer cappedMu.Unlock()
	if len(capped) != 1 {
		t.Fatalf("capped callbacks = %v, want one", capped)
	}
}

func TestPoolResubscribeRepeatsRegistrationOnOpenLegs(t *testing.T) {
	d := newFakeDialer()
	var calls int
	var mu sync.Mutex
	pool := NewPool(PoolConfig{
		Endpoints: testEndpoints(1),
		Registration: func(LegEndpoint, string) [][]byte {
			mu.Lock()
			calls++
			mu.Unlock()
			return [][]byte{[]byte("reg")}
		},
		dial: d.dial,
	})
	defer pool.Close()
	if err := pool.Dial(context.Background()); err != nil {
		t.Fatalf("dial: %v", err)
	}
	mu.Lock()
	before := calls
	mu.Unlock()
	pool.Resubscribe()
	mu.Lock()
	after := calls
	mu.Unlock()
	if after != before+1 {
		t.Fatalf("registration calls before=%d after=%d, want exactly one more", before, after)
	}
}

func TestRelayAnswerSDPCarriesTheRelayCredentialsAndCandidate(t *testing.T) {
	offer := "v=0\r\n" +
		"a=ice-options:trickle\r\n" +
		"a=ice-ufrag:LOCALUFRAG\r\n" +
		"a=ice-pwd:localpwd\r\n" +
		"a=fingerprint:sha-256 AA:BB\r\n" +
		"a=setup:actpass\r\n" +
		"a=max-message-size:262144\r\n" +
		"a=candidate:1 1 udp 1 192.168.0.2 5000 typ host\r\n" +
		"a=end-of-candidates\r\n"
	ep := LegEndpoint{IP: "157.240.1.1", Port: 3478, ICEUfrag: "dG9rZW4=", ICEPwd: "relaykey"}
	got := relayAnswerSDP(offer, ep)
	for _, want := range []string{
		"a=setup:passive\r\n", "a=ice-ufrag:dG9rZW4=\r\n", "a=ice-pwd:relaykey\r\n",
		"a=fingerprint:" + WADTLSFingerprint + "\r\n", "a=max-message-size:1500\r\n",
		"a=candidate:2 1 udp 2122262783 157.240.1.1 3478 typ host generation 0 network-cost 5\r\na=end-of-candidates\r\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("answer lacks %q:\n%s", want, got)
		}
	}
	for _, gone := range []string{"ice-options", "192.168.0.2", "actpass", "localpwd", "AA:BB"} {
		if strings.Contains(got, gone) {
			t.Fatalf("answer still carries %q:\n%s", gone, got)
		}
	}
	if localUfragOf(offer) != "LOCALUFRAG" {
		t.Fatalf("local ufrag = %q", localUfragOf(offer))
	}
}
