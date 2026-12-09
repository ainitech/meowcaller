package relay

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
)

// Pool defaults: the web client dials up to three relays and keeps two open; we keep every
// dialled leg, since the relay that opens slowest for us was the nearest one by the
// server's RTT on every traced call, and the one the phone is most likely on. Ping every
// 1.1 s, ICE consent about every 5 s, 20 s for a leg to open.
const (
	PoolMaxDial           = 3
	PoolMaxOpen           = 3
	PoolConnectTimeout    = 20 * time.Second
	PoolKeepaliveInterval = 1100 * time.Millisecond
	PoolConsentBasePeriod = 5 * time.Second
)

// poolRegistrationRetries are the delays after a leg opens at which its registration
// packets are sent again.
var poolRegistrationRetries = []time.Duration{50 * time.Millisecond, 150 * time.Millisecond, 500 * time.Millisecond, 3 * time.Second}

// ErrPoolClosed is returned by Recv once the pool is closed.
var ErrPoolClosed = errors.New("relay pool closed")

// ErrNoRelayLeg is returned by Dial when no leg opened.
var ErrNoRelayLeg = errors.New("no relay leg opened")

// LegEndpoint is one relay to dial: its address, the ICE credentials the relay expects
// (ufrag = the auth token or token, base64; pwd = the relay key) and a name for logs.
type LegEndpoint struct {
	ID       string
	Name     string
	IP       string
	Port     int
	ICEUfrag string
	ICEPwd   string
}

// poolLeg is one open relay connection; the pool only sends on it and closes it.
type poolLeg interface {
	Send([]byte) error
	Close() error
	LocalUfrag() string
}

// legDialer opens one leg. onMessage receives every packet the relay sends on the leg;
// onClose fires once when the leg ends on its own. It returns once the data channel is
// open, or an error.
type legDialer func(ctx context.Context, ep LegEndpoint, onMessage func([]byte), onClose func(error)) (poolLeg, error)

// PoolConfig configures a Pool. Registration returns the packets to send on a leg when it
// opens (and again at poolRegistrationRetries and on Resubscribe); Consent returns the
// periodic consent bindings; Ping returns a fresh keepalive ping.
type PoolConfig struct {
	Endpoints    []LegEndpoint
	MaxDial      int
	MaxOpen      int
	Registration func(ep LegEndpoint, localUfrag string) [][]byte
	Consent      func(ep LegEndpoint, localUfrag string) [][]byte
	Ping         func() []byte
	OnLegOpen    func(ep LegEndpoint)
	OnLegFailed  func(ep LegEndpoint, err error)
	OnLegCapped  func(ep LegEndpoint) // the leg opened after MaxOpen others and was closed

	dial legDialer
}

type poolEntry struct {
	ep     LegEndpoint
	leg    poolLeg
	open   bool
	stopCh chan struct{}
}

// Pool is the media transport over several relays at once: every packet is sent on each
// open leg, and what any leg receives is read through Recv. It is the web client's relay
// layer: no single elected relay, no redial, no port flip.
type Pool struct {
	cfg  PoolConfig
	log  zerolog.Logger
	recv chan []byte
	done chan struct{}
	mu   sync.Mutex
	legs map[string]*poolEntry

	dropped atomic.Uint64
	closed  atomic.Bool
}

// NewPool builds a Pool from cfg; Dial opens the legs.
func NewPool(cfg PoolConfig, opts ...Option) *Pool {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L103-L111
	if cfg.MaxDial <= 0 {
		cfg.MaxDial = PoolMaxDial
	}
	if cfg.MaxOpen <= 0 {
		cfg.MaxOpen = PoolMaxOpen
	}
	if cfg.dial == nil {
		cfg.dial = dialWebRTCLeg
	}
	return &Pool{
		cfg:  cfg,
		log:  resolveConfig(opts).log,
		recv: make(chan []byte, 2048),
		done: make(chan struct{}),
		legs: make(map[string]*poolEntry),
	}
}

// Dial connects up to MaxDial endpoints in parallel and returns once the first leg is
// open; the others keep connecting in the background. It fails when every dial failed or
// ctx ended before any leg opened.
func (p *Pool) Dial(ctx context.Context) error {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L148-L177
	var dialed int
	firstOpen := make(chan struct{}, 1)
	var pending atomic.Int32
	allDone := make(chan struct{}, 1)
	for _, ep := range p.cfg.Endpoints {
		if dialed >= p.cfg.MaxDial {
			break
		}
		p.mu.Lock()
		_, exists := p.legs[ep.ID]
		p.mu.Unlock()
		if exists {
			continue
		}
		dialed++
		pending.Add(1)
		go func(ep LegEndpoint) {
			defer func() {
				if pending.Add(-1) == 0 {
					select {
					case allDone <- struct{}{}:
					default:
					}
				}
			}()
			if p.connectLeg(ctx, ep) {
				select {
				case firstOpen <- struct{}{}:
				default:
				}
			}
		}(ep)
	}
	if dialed == 0 {
		return ErrNoRelayLeg
	}
	for {
		select {
		case <-firstOpen:
			return nil
		case <-allDone:
			if p.OpenCount() > 0 {
				return nil
			}
			return ErrNoRelayLeg
		case <-ctx.Done():
			return ctx.Err()
		case <-p.done:
			return ErrPoolClosed
		}
	}
}

// connectLeg dials ep, registers it and starts its keepalive. It reports whether the leg
// opened and stayed within the open cap.
func (p *Pool) connectLeg(ctx context.Context, ep LegEndpoint) bool {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L179-L282
	entry := &poolEntry{ep: ep, stopCh: make(chan struct{})}
	p.mu.Lock()
	if p.closed.Load() {
		p.mu.Unlock()
		return false
	}
	p.legs[ep.ID] = entry
	p.mu.Unlock()

	dialCtx, cancel := context.WithTimeout(ctx, PoolConnectTimeout)
	defer cancel()
	leg, err := p.cfg.dial(dialCtx, ep, p.onMessage, func(err error) { p.dropLeg(ep.ID, err) })
	if err != nil {
		p.dropLeg(ep.ID, err)
		return false
	}

	p.mu.Lock()
	if p.closed.Load() {
		p.mu.Unlock()
		_ = leg.Close()
		return false
	}
	if p.openCountLocked() >= p.cfg.MaxOpen {
		delete(p.legs, ep.ID)
		p.mu.Unlock()
		p.log.Info().Str("relay_name", ep.Name).Int("cap", p.cfg.MaxOpen).Msg("relay leg over the open cap; closing it")
		_ = leg.Close()
		if p.cfg.OnLegCapped != nil {
			p.cfg.OnLegCapped(ep)
		}
		return false
	}
	entry.leg = leg
	entry.open = true
	p.mu.Unlock()
	p.log.Info().Str("relay_name", ep.Name).Str("relay_addr", ep.IP).Int("port", ep.Port).Msg("relay leg open")
	if p.cfg.OnLegOpen != nil {
		p.cfg.OnLegOpen(ep)
	}
	p.register(entry, true)
	go p.keepalive(entry)
	return true
}

// register sends the leg's registration packets now and, when scheduleRetries is set,
// again at each of poolRegistrationRetries while the leg is open.
func (p *Pool) register(entry *poolEntry, scheduleRetries bool) {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L311-L385
	if p.cfg.Registration == nil {
		return
	}
	send := func() {
		if !p.isOpen(entry) {
			return
		}
		for _, packet := range p.cfg.Registration(entry.ep, entry.leg.LocalUfrag()) {
			p.sendOn(entry, packet)
		}
	}
	send()
	if !scheduleRetries {
		return
	}
	for _, delay := range poolRegistrationRetries {
		go func(delay time.Duration) {
			select {
			case <-time.After(delay):
				send()
			case <-entry.stopCh:
			}
		}(delay)
	}
}

// keepalive pings the leg every PoolKeepaliveInterval and refreshes consent every
// PoolConsentBasePeriod scaled by a random factor in [0.8, 1.2).
func (p *Pool) keepalive(entry *poolEntry) {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L387-L455
	if p.cfg.Ping != nil {
		p.sendOn(entry, p.cfg.Ping())
	}
	ticker := time.NewTicker(PoolKeepaliveInterval)
	defer ticker.Stop()
	consent := time.NewTimer(consentInterval())
	defer consent.Stop()
	for {
		select {
		case <-ticker.C:
			if !p.isOpen(entry) {
				return
			}
			if p.cfg.Ping != nil {
				p.sendOn(entry, p.cfg.Ping())
			}
		case <-consent.C:
			if !p.isOpen(entry) {
				return
			}
			if p.cfg.Consent != nil {
				for _, packet := range p.cfg.Consent(entry.ep, entry.leg.LocalUfrag()) {
					p.sendOn(entry, packet)
				}
			}
			consent.Reset(consentInterval())
		case <-entry.stopCh:
			return
		case <-p.done:
			return
		}
	}
}

func consentInterval() time.Duration {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L419-L422
	factor := 0.8 + rand.Float64()*0.4
	return time.Duration(float64(PoolConsentBasePeriod) * factor)
}

// Resubscribe sends the registration packets again on every open leg, for when the
// subscribed SSRCs changed (the peer device that answered differs from the offered one).
func (p *Pool) Resubscribe() {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L126-L138
	for _, entry := range p.openLegs() {
		p.register(entry, false)
	}
}

// Send writes data on every open leg. It fails only when no leg is open.
func (p *Pool) Send(data []byte) (int, error) {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L466-L476
	if p.closed.Load() {
		return 0, &CallTransportError{Op: "send", Err: ErrPoolClosed}
	}
	legs := p.openLegs()
	if len(legs) == 0 {
		return 0, &CallTransportError{Op: "send", Err: ErrNoRelayLeg}
	}
	for _, entry := range legs {
		p.sendOn(entry, data)
	}
	return len(data), nil
}

// Recv copies the next packet any leg received into buf.
func (p *Pool) Recv(buf []byte) (int, error) {
	select {
	case packet := <-p.recv:
		n := copy(buf, packet)
		return n, nil
	case <-p.done:
		return 0, &CallTransportError{Op: "recv", Err: ErrPoolClosed}
	}
}

// Close tears every leg down. Recv then returns ErrPoolClosed.
func (p *Pool) Close() error {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L571-L586
	if !p.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(p.done)
	p.mu.Lock()
	legs := make([]*poolEntry, 0, len(p.legs))
	for _, entry := range p.legs {
		legs = append(legs, entry)
	}
	p.legs = make(map[string]*poolEntry)
	p.mu.Unlock()
	var firstErr error
	for _, entry := range legs {
		p.stopEntry(entry)
		if entry.leg != nil {
			if err := entry.leg.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// OpenCount reports how many legs are open.
func (p *Pool) OpenCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.openCountLocked()
}

// Dropped reports how many received packets were discarded because Recv fell behind.
func (p *Pool) Dropped() uint64 { return p.dropped.Load() }

func (p *Pool) openCountLocked() int {
	n := 0
	for _, entry := range p.legs {
		if entry.open {
			n++
		}
	}
	return n
}

func (p *Pool) openLegs() []*poolEntry {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*poolEntry, 0, len(p.legs))
	for _, entry := range p.legs {
		if entry.open {
			out = append(out, entry)
		}
	}
	return out
}

func (p *Pool) isOpen(entry *poolEntry) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	current, ok := p.legs[entry.ep.ID]
	return ok && current == entry && entry.open
}

func (p *Pool) sendOn(entry *poolEntry, data []byte) {
	if !p.isOpen(entry) || len(data) == 0 {
		return
	}
	if err := entry.leg.Send(data); err != nil {
		p.log.Debug().Err(err).Str("relay_name", entry.ep.Name).Int("packet_bytes", len(data)).Msg("relay leg send failed")
	}
}

func (p *Pool) onMessage(data []byte) {
	packet := append([]byte(nil), data...)
	select {
	case p.recv <- packet:
	case <-p.done:
	default:
		p.dropped.Add(1)
	}
}

// dropLeg removes a leg that failed or closed on its own and tells the caller.
func (p *Pool) dropLeg(id string, err error) {
	// Source of truth: https://github.com/AstraOnlineWeb/AstraCalls/blob/b13ea9367d71c3737405cb50f5e839cf668f1b74/internal/voip/transport/sctprelay.go#L529-L569
	p.mu.Lock()
	entry, ok := p.legs[id]
	if ok {
		delete(p.legs, id)
	}
	p.mu.Unlock()
	if !ok {
		return
	}
	p.stopEntry(entry)
	if entry.leg != nil {
		_ = entry.leg.Close()
	}
	p.log.Warn().Err(err).Str("relay_name", entry.ep.Name).Msg("relay leg lost")
	if p.cfg.OnLegFailed != nil {
		p.cfg.OnLegFailed(entry.ep, err)
	}
}

func (p *Pool) stopEntry(entry *poolEntry) {
	select {
	case <-entry.stopCh:
	default:
		close(entry.stopCh)
	}
}
