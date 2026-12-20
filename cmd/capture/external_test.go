package main

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseExternalServers(t *testing.T) {
	t.Parallel()
	devs, err := parseExternalServers(" rtl-amr:1234, 10.0.0.5:1235 ,rtl-amr:1234,", "")
	if err != nil || len(devs) != 2 {
		t.Fatalf("got %v, %v", devs, err)
	}
	if devs[0].source != "ext:rtl-amr:1234" || devs[0].external != "rtl-amr:1234" || devs[0].tuner != externalTuner {
		t.Fatalf("bad identity: %+v", devs[0])
	}
	if devs[1].index != 1 || devs[1].source != "ext:10.0.0.5:1235" {
		t.Fatalf("bad second: %+v", devs[1])
	}
	if d, err := parseExternalServers("", ""); err != nil || len(d) != 0 {
		t.Fatalf("empty: %v %v", d, err)
	}
	for _, bad := range []string{"nohost", ":1234", "h:abc", "h:0", "h:70000"} {
		if _, err := parseExternalServers(bad, ""); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestExternalArgs(t *testing.T) {
	t.Parallel()
	got := strings.Join(externalArgs(scanParams{external: "rtl-amr:1234", freq: "868000000", gain: "40", filt: "42"}), " ")
	want := "-server=rtl-amr:1234 -msgtype=scm,scm+,idm -format=json -centerfreq=912600155 -symbollength=32 -filterid=42"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if strings.Contains(got, "-samplerate") {
		t.Fatal("sample rate must stay default")
	}
}

func TestExternalFreqWarning(t *testing.T) {
	t.Parallel()
	if externalFreqWarning("s", "") != "" || externalFreqWarning("s", externalFreq) != "" {
		t.Fatal("no warning expected for default/matching freq")
	}
	if w := externalFreqWarning("s", "868000000"); !strings.Contains(w, "868000000") || !strings.Contains(w, externalFreq) {
		t.Fatalf("warning missing details: %q", w)
	}
}

// Only rtlamr is (re)spawned, with -server=, and a clean exit restarts it.
func TestSuperviseExternalRestartsOnlyRtlamr(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var calls [][]string
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	spawn := func(c context.Context, args []string) *exec.Cmd {
		mu.Lock()
		calls = append(calls, args)
		n := len(calls)
		mu.Unlock()
		if n >= 3 {
			cancel()
		}
		return exec.CommandContext(c, "sh", "-c", "echo '"+amrLine(1, 5)+"'")
	}
	done := make(chan struct{})
	go func() {
		superviseExternal(ctx, &memSink{}, "ext:x:1", scanParams{external: "x:1"}, &atomic.Bool{}, spawn, 10*time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not stop")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) < 3 {
		t.Fatalf("expected rtlamr respawns, got %d", len(calls))
	}
	for _, a := range calls {
		if a[0] != "-server=x:1" {
			t.Fatalf("bad args %v", a)
		}
	}
}

func TestExternalSymbolLengthEnv(t *testing.T) {
	// not parallel: t.Setenv
	t.Setenv("RTLAMR_SYMBOLLENGTH", "")
	if externalSymbolLen() != "32" {
		t.Fatal("default must be 32")
	}
	t.Setenv("RTLAMR_SYMBOLLENGTH", "72")
	if externalSymbolLen() != "72" {
		t.Fatal("env override ignored")
	}
	t.Setenv("RTLAMR_SYMBOLLENGTH", "junk")
	if externalSymbolLen() != "32" {
		t.Fatal("invalid value must fall back to 32")
	}
}

func TestExternalMsgTypes(t *testing.T) {
	t.Parallel()
	d, err := parseExternalServers("a:1,b:2", "scm, scm+")
	if err != nil || d[0].msgtypes != "scm,scm+" || d[1].msgtypes != "scm,scm+" {
		t.Fatalf("single value should apply to all: %+v %v", d, err)
	}
	d, err = parseExternalServers("a:1,b:2", "scm;scm+,idm")
	if err != nil || d[0].msgtypes != "scm" || d[1].msgtypes != "scm+,idm" {
		t.Fatalf("per-source list: %+v %v", d, err)
	}
	d, err = parseExternalServers("a:1,b:2", ";idm")
	if err != nil || d[0].msgtypes != "" || d[1].msgtypes != "idm" {
		t.Fatalf("empty entry = default: %+v %v", d, err)
	}
	if _, err = parseExternalServers("a:1,b:2", "scm;idm;r900"); err == nil {
		t.Fatal("misaligned list must error")
	}
}
