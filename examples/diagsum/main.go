// diagsum summarizes a meowcaller diagnostics directory (MEOWCALLER_DIAG_DIR) into the
// few facts that tell a mute outbound call apart: which relay legs opened, what the pool
// subscribed, whether the peer accepted, whether anything came back from the relay and
// whether it authenticated.
//
// Usage: go run ./examples/diagsum <diag-dir>
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type record map[string]any

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: diagsum <diag-dir>")
		os.Exit(2)
	}
	dir := os.Args[1]
	streams := map[string][]record{}
	for _, name := range []string{"meta", "relay", "srtp", "rtp", "stun", "media_in", "media_out", "keying", "ssrc"} {
		records, err := readStream(filepath.Join(dir, name+".jsonl"))
		if err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
		}
		streams[name] = records
	}

	calls := map[string]bool{}
	for _, name := range []string{"meta", "relay"} {
		for _, r := range streams[name] {
			if id := str(r["call_id"]); id != "" {
				calls[id] = true
			}
		}
	}
	ids := make([]string, 0, len(calls))
	for id := range calls {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) == 0 {
		ids = []string{""}
	}
	for _, id := range ids {
		summarize(id, streams)
	}
}

func summarize(callID string, streams map[string][]record) {
	match := func(r record) bool {
		id := str(r["call_id"])
		return callID == "" || id == "" || id == callID
	}
	fmt.Printf("== call %s\n", orDash(callID))

	events := map[string]int{}
	var firstTS int64
	for _, name := range []string{"meta", "relay", "srtp"} {
		for _, r := range streams[name] {
			if ts := num(r["ts_ms"]); match(r) && ts != 0 && (firstTS == 0 || ts < firstTS) {
				firstTS = ts
			}
		}
	}
	note := func(r record, line string) {
		ts := num(r["ts_ms"])
		if line != "" {
			fmt.Printf("  %8s  %s\n", rel(ts, firstTS), line)
		}
	}
	for _, r := range streams["meta"] {
		if !match(r) {
			continue
		}
		ev := str(r["event"])
		events["meta."+ev]++
		switch ev {
		case "offer_sent", "peer_preaccept", "peer_accept", "accept_peer_election", "send_loop_released",
			"first_rtp_sent", "media_start", "caller_transport_sent", "accepted_elsewhere_sent",
			"accepted_elsewhere_skipped", "accept_callkey_differs", "relay_participants", "offer_device_skipped":
			note(r, fmt.Sprintf("%-26s %s", ev, fields(r, "direction", "from", "platform", "accept_from", "relay_elected", "media_peer", "rekey", "participants", "self_lid", "peer_lid", "accepting_device", "non_answering", "reason", "device")))
		}
	}
	for _, r := range streams["relay"] {
		if !match(r) {
			continue
		}
		ev := str(r["event"])
		events["relay."+ev]++
		switch ev {
		case "pool_dial", "pool_leg_open", "pool_leg_failed", "pool_leg_capped", "pool_registration", "peer_ssrc_adopted", "downlink_stalled", "endpoint":
			note(r, fmt.Sprintf("%-26s %s", ev, fields(r, "relays", "endpoints", "relay_name", "relay_addr", "port", "error", "self_ssrcs", "peer_ssrcs", "packets", "ssrc", "open_legs", "dropped")))
		case "packet_in":
			note(r, "")
		}
	}
	for _, r := range streams["srtp"] {
		if !match(r) {
			continue
		}
		ev := str(r["event"])
		events["srtp."+ev]++
		if ev == "media_keys_input" {
			note(r, fmt.Sprintf("%-26s %s", ev, fields(r, "self_participant_id", "peer_participant_id", "ssrc")))
		}
	}
	for _, r := range streams["rtp"] {
		if !match(r) {
			continue
		}
		events["rtp."+str(r["event"])]++
	}
	for _, r := range streams["stun"] {
		if !match(r) {
			continue
		}
		events["stun."+str(r["event"])]++
	}
	events["media_in"] = len(streams["media_in"])
	events["media_out"] = len(streams["media_out"])

	fmt.Println("  -- counts")
	keys := make([]string, 0, len(events))
	for k := range events {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("  %-34s %d\n", k, events[k])
	}
	fmt.Println("  -- reading")
	in := events["relay.packet_in"]
	rtpIn := events["rtp.in"]
	fails := events["srtp.unprotect_failed"]
	switch {
	case events["relay.pool_leg_open"] == 0 && events["relay.pool_dial"] > 0:
		fmt.Println("  no relay leg opened: the pool never connected (see pool_leg_failed above)")
	case in == 0:
		fmt.Println("  nothing came back from the relay: it is not forwarding to us (registration/relay choice)")
	case rtpIn == 0 && fails > 0:
		fmt.Println("  packets came back but none authenticated: wrong peer key or identity")
	case rtpIn == 0:
		fmt.Println("  packets came back but no RTP decoded (see rtp.unknown_payload / dropped SSRC)")
	default:
		fmt.Printf("  %d RTP packets decoded from the peer\n", rtpIn)
	}
	fmt.Println()
}

func readStream(path string) ([]record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []record
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var r record
		if json.Unmarshal(sc.Bytes(), &r) == nil {
			out = append(out, r)
		}
	}
	return out, sc.Err()
}

func fields(r record, keys ...string) string {
	var parts []string
	for _, k := range keys {
		if v, ok := r[k]; ok && v != nil {
			parts = append(parts, fmt.Sprintf("%s=%v", k, v))
		}
	}
	return strings.Join(parts, " ")
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func num(v any) int64 {
	f, _ := v.(float64)
	return int64(f)
}

func rel(ts, first int64) string {
	if ts == 0 || first == 0 {
		return "-"
	}
	return fmt.Sprintf("+%dms", ts-first)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
