package meowcaller

import (
	"github.com/purpshell/meowcaller/diag"
	"github.com/rs/zerolog"
)

// Option configures optional, non-behavioral aspects of the call/media types —
// currently the diagnostic logger. The zero configuration logs nothing.
type Option func(*config)

type config struct {
	log                  zerolog.Logger
	diag                 *diag.Recorder
	announceRelayLatency bool
	legacyRelay          bool
}

func resolveConfig(opts []Option) config {
	c := config{log: zerolog.Nop()}
	for _, opt := range opts {
		opt(&c)
	}
	return c
}

// WithLogger sets the zerolog logger for debug/trace diagnostics. The library never
// configures logging itself; without this option the types are silent at zero cost.
// Pass the logger from a context, e.g. WithLogger(*zerolog.Ctx(ctx)).
func WithLogger(l zerolog.Logger) Option {
	return func(c *config) { c.log = l }
}

// WithRelayLatencyAnnounce makes the callee send one <relaylatency> naming the relay it is
// on once that relay answered the allocate. Off by default: the official clients and the
// working third-party callees send none, and a server that refuses it answers with an
// error ack. Received relay latency reports are acknowledged either way.
func WithRelayLatencyAnnounce() Option {
	return func(c *config) { c.announceRelayLatency = true }
}

// WithLegacyRelayTransport keeps the pre-v0.0.26 media transport for 1:1 calls: one relay
// leg over DTLS directly, the WASM allocate without a peer subscription, and the downlink
// watchdog with redial and endpoint switch. The default is the web client's relay pool.
func WithLegacyRelayTransport() Option {
	return func(c *config) { c.legacyRelay = true }
}

// WithDiagnostics attaches a developer-only *diag.Recorder that dumps exact,
// per-category call diagnostics (including raw secrets and media) to JSONL files.
// This is an opt-in maintainer carve-out from the library's sanitized logging and
// must never be enabled in production. Without it the recorder is nil and every
// diag emit is a no-op at zero cost.
func WithDiagnostics(rec *diag.Recorder) Option {
	return func(c *config) { c.diag = rec }
}
