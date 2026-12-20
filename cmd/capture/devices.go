package main

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// sdrDevice is a detected RTL-SDR dongle. `index` is its current librtlsdr index
// (passed to rtl_tcp -d); `source` is a STABLE id used to tag readings — the
// serial when unique, so it survives USB reordering across reboots.
type sdrDevice struct {
	index  int
	serial string
	name   string
	tuner  string
	source string
	// external is the host:port of an external rtl_tcp server (RTL_TCP_SERVER);
	// empty for a locally-owned USB dongle.
	external string
	// msgtypes is the per-source rtlamr -msgtype from RTLAMR_MSGTYPES (external only).
	msgtypes string
}

var (
	foundRe   = regexp.MustCompile(`Found (\d+) device`)
	devLineRe = regexp.MustCompile(`^\s*(\d+):\s+(.*?),\s+(.*?),\s+SN:\s+(.*)$`)
	tunerRe   = regexp.MustCompile(`Found (.+) tuner`)
)

// enumerateRTL lists connected RTL-SDR dongles. `rtl_test` prints the full
// device list before it tries to open device 0, so we read that list and stop
// as soon as we've seen the reported count (then it's killed by the timeout).
func enumerateRTL(ctx context.Context) []sdrDevice {
	// rtl_test opens device 0, which resets it — so enumeration is a USB open and
	// goes through the same bus gate as capture. begin() uses the parent ctx (its
	// backoff may be minutes) and must run BEFORE the 6s command timeout starts.
	if !bus.begin(ctx) {
		return nil
	}
	defer bus.end()
	c, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(c, "rtl_test")
	// Stop rtl_test with SIGINT (not the default SIGKILL) so its handler runs
	// rtlsdr_cancel_async + rtlsdr_close and the dongle is closed cleanly. rtl_test
	// opens (and resets) device 0 to probe the tuner; a SIGKILL mid-test leaves it
	// wedged, so the rtl_tcp open that immediately follows fails with
	// rtlsdr_write_reg -7. WaitDelay force-kills if it ignores SIGINT.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGINT) }
	cmd.WaitDelay = 3 * time.Second
	out, err := cmd.StderrPipe()
	if err != nil {
		bus.fail()
		return nil
	}
	if err := cmd.Start(); err != nil {
		log.Printf("[capture] rtl_test not available: %v", err)
		bus.fail()
		return nil
	}
	var devs []sdrDevice
	want := -1
	tuner := ""
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		line := sc.Text()
		if m := foundRe.FindStringSubmatch(line); m != nil {
			want, _ = strconv.Atoi(m[1])
		}
		if m := devLineRe.FindStringSubmatch(line); m != nil {
			idx, _ := strconv.Atoi(m[1])
			name := strings.TrimSpace(m[2]) + " " + strings.TrimSpace(m[3])
			devs = append(devs, sdrDevice{index: idx, name: strings.TrimSpace(name), serial: strings.TrimSpace(m[4])})
		}
		if m := tunerRe.FindStringSubmatch(line); m != nil {
			tuner = strings.TrimSpace(m[1])
		}
		// the tuner line prints after the device list, so keep reading a little
		// past the count to pick it up, then stop.
		if want >= 0 && len(devs) >= want && tuner != "" {
			break
		}
	}
	cancel()
	_ = cmd.Wait()
	if len(devs) > 0 {
		// rtl_test opened and reset device 0; let it settle before the gate releases
		// and the capture rtl_tcp opens it, or that open catches it mid-reset.
		sleepCtx(ctx, usbSettle)
	}
	for i := range devs {
		devs[i].tuner = tuner
	}
	assignSources(devs)
	// Enumeration success is a WEAK signal — rtl_test can list a dongle that's
	// still too sick for rtl_tcp to capture (we've seen it enumerate as "dev0"
	// mid-failure). So a found device is neutral to the backoff; only a sustained
	// capture run (superviseSDR) clears the penalty. An empty bus still backs off.
	if len(devs) == 0 {
		bus.fail()
	}
	return devs
}

// assignSources gives each dongle a stable source id: its serial when unique,
// otherwise the index (with a hint to set a unique serial via rtl_eeprom).
func assignSources(devs []sdrDevice) {
	counts := map[string]int{}
	for _, d := range devs {
		counts[d.serial]++
	}
	for i := range devs {
		if s := devs[i].serial; s != "" && counts[s] == 1 {
			devs[i].source = s
		} else {
			devs[i].source = fmt.Sprintf("dev%d", devs[i].index)
			log.Printf("[capture] device %d has an empty/duplicate serial (%q); tagging it %q. "+
				"For an id that's stable across reboots, set a unique serial: rtl_eeprom -d %d -s <name>",
				devs[i].index, devs[i].serial, devs[i].source, devs[i].index)
		}
	}
}

func describe(devs []sdrDevice) string {
	var parts []string
	for _, d := range devs {
		parts = append(parts, fmt.Sprintf("[%d] %s (%s)", d.index, d.name, d.source))
	}
	return strings.Join(parts, ", ")
}

// resolveDevices returns the dongles to capture. RTL_DEVICES=auto (the default)
// auto-detects every connected RTL-SDR; an explicit comma list of indices is
// still honored for back-compat.
func resolveDevices(ctx context.Context) []sdrDevice {
	raw := strings.TrimSpace(env("RTL_DEVICES", "auto"))
	if raw == "" || strings.EqualFold(raw, "auto") {
		for ctx.Err() == nil {
			if devs := enumerateRTL(ctx); len(devs) > 0 {
				log.Printf("[capture] auto-detected %d SDR(s): %s", len(devs), describe(devs))
				return devs
			}
			// enumerateRTL paces itself via the bus gate; no extra sleep needed.
			log.Printf("[capture] no SDRs detected; retrying")
		}
		return nil
	}
	var devs []sdrDevice
	for _, tok := range splitCSV(raw) {
		idx, _ := strconv.Atoi(tok)
		devs = append(devs, sdrDevice{index: idx, source: tok})
	}
	log.Printf("[capture] using explicit RTL_DEVICES=%s", raw)
	return devs
}
