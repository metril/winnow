package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// External rtl_tcp mode (RTL_TCP_SERVER): the dongle is owned by another stack
// that exposes an rtl_tcp-compatible fan-out mux. winnow only connects rtlamr to
// it. The mux honors just the owner's tune/gain/sample-rate and drops ours, so an
// external source is never retuned: it always runs at the owner's center
// frequency with the stream's symbol length (RTLAMR_SYMBOLLENGTH, default 32).
const (
	externalTuner = "external"
	externalFreq  = "912600155" // the only frequency the shared mux is tuned to
	// externalSymbolLength matches the shared stream's 1.024 MS/s (symbol length
	// 32); winnow's own 72 would overrun a Pi 4 ("not keeping up with rtl_tcp").
	externalSymbolLength = "32"
	// externalRestartDelay paces rtlamr respawns (no USB to protect, just a
	// reconnect loop that must not spin when the mux is down).
	externalRestartDelay = 5 * time.Second
)

// externalSource is the stable source/dongle id for one external server.
func externalSource(addr string) string { return "ext:" + addr }

// parseExternalServers parses RTL_TCP_SERVER (comma-separated host:port) into
// pseudo-devices. Empty input yields none. Duplicates are collapsed.
//
// msgtypes (RTLAMR_MSGTYPES) sets rtlamr -msgtype per source: one value (e.g.
// "scm,scm+") applies to all; otherwise a ';'-separated list aligned with the
// servers ("scm;scm+,idm"), where an empty entry means the default.
func parseExternalServers(raw, msgtypes string) ([]sdrDevice, error) {
	var devs []sdrDevice
	seen := map[string]bool{}
	for _, tok := range strings.Split(raw, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" || seen[tok] {
			continue
		}
		host, port, err := net.SplitHostPort(tok)
		if err != nil || host == "" {
			return nil, fmt.Errorf("RTL_TCP_SERVER entry %q: want host:port", tok)
		}
		if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("RTL_TCP_SERVER entry %q: invalid port", tok)
		}
		seen[tok] = true
		devs = append(devs, sdrDevice{
			index: len(devs), serial: tok, source: externalSource(tok),
			name: "External rtl_tcp " + tok, tuner: externalTuner, external: tok,
		})
	}
	if msgtypes = strings.TrimSpace(msgtypes); msgtypes != "" {
		parts := strings.Split(msgtypes, ";")
		if len(parts) != 1 && len(parts) != len(devs) {
			return nil, fmt.Errorf("RTLAMR_MSGTYPES has %d ';'-separated entries for %d RTL_TCP_SERVER sources", len(parts), len(devs))
		}
		for i := range devs {
			pt := parts[0]
			if len(parts) > 1 {
				pt = parts[i]
			}
			devs[i].msgtypes = strings.Join(splitMsgTypes(pt), ",")
		}
	}
	return devs, nil
}

func splitMsgTypes(s string) []string {
	var out []string
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// externalSymbolLen returns RTLAMR_SYMBOLLENGTH or the external default (32).
func externalSymbolLen() string {
	if v := strings.TrimSpace(os.Getenv("RTLAMR_SYMBOLLENGTH")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return v
		}
		log.Printf("[capture] invalid RTLAMR_SYMBOLLENGTH %q; using %s", v, externalSymbolLength)
	}
	return externalSymbolLength
}

// externalDevices reads RTL_TCP_SERVER; a bad value is fatal at startup.
func externalDevices() []sdrDevice {
	devs, err := parseExternalServers(os.Getenv("RTL_TCP_SERVER"), os.Getenv("RTLAMR_MSGTYPES"))
	if err != nil {
		log.Fatalf("[capture] %v", err)
	}
	return devs
}

// externalArgs builds the rtlamr argv for an external source: -server= points at
// the mux, the center frequency is pinned and the symbol length matches the shared stream.
func externalArgs(p scanParams) []string {
	msgtype := p.msgtype
	if msgtype == "" {
		msgtype = "scm,scm+,idm"
	}
	args := []string{"-server=" + p.external, "-msgtype=" + msgtype, "-format=json", "-centerfreq=" + externalFreq, "-symbollength=" + externalSymbolLen()}
	if p.filt != "" {
		args = append(args, "-filterid="+p.filt)
	}
	return args
}

// externalFreqWarning returns a warning when the configured frequency differs
// from the fixed one (we cannot retune the shared mux), else "".
func externalFreqWarning(source, configured string) string {
	if configured == "" || configured == externalFreq {
		return ""
	}
	return fmt.Sprintf("source=%s is an external rtl_tcp: configured freq %s ignored; the mux is fixed at %s (gain/ppm/sample-rate are also owned by the mux)",
		source, configured, externalFreq)
}

func spawnRtlamr(ctx context.Context, args []string) *exec.Cmd {
	return exec.CommandContext(ctx, "rtlamr", args...)
}

// superviseExternal runs only rtlamr against an external server, restarting it on
// exit or silence (CAPTURE_SILENCE_TIMEOUT). There is no rtl_tcp to kill and no
// USB to reset, so it bypasses the bus gate and the dead-run container exit.
func superviseExternal(ctx context.Context, d Sink, source string, p scanParams, up *atomic.Bool,
	spawn func(context.Context, []string) *exec.Cmd, delay time.Duration) {
	defer up.Store(false)
	if w := externalFreqWarning(source, p.freq); w != "" {
		log.Printf("[capture] WARNING: %s", w)
	}
	args := externalArgs(p)
	for ctx.Err() == nil {
		up.Store(false)
		log.Printf("[capture] source=%s starting rtlamr against external rtl_tcp %s", source, p.external)
		amr := spawn(ctx, args)
		amr.Stderr = prefixWriter("rtlamr:" + source)
		stdout, _ := amr.StdoutPipe()
		if err := amr.Start(); err != nil {
			log.Printf("[capture] source=%s rtlamr start: %v", source, err)
		} else {
			up.Store(true)
			stalled, pkts := ingest(ctx, d, source, stdout)
			up.Store(false)
			if stalled {
				log.Printf("[capture] source=%s no rtlamr output in %s (%d pkts this run) — restarting rtlamr", source, captureSilenceTimeout, pkts)
			}
			_ = amr.Process.Kill()
			_ = amr.Wait()
		}
		if !sleepCtx(ctx, delay) {
			return
		}
	}
}
