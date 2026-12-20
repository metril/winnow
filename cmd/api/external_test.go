package main

import (
	"testing"

	"winnow/internal/config"
)

func TestExternalTuningError(t *testing.T) {
	t.Parallel()
	if externalTuningError("external", config.DeviceConfig{Freq: "868000000"}) == "" ||
		externalTuningError("external", config.DeviceConfig{Gain: "10"}) == "" ||
		externalTuningError("external", config.DeviceConfig{PPM: "1"}) == "" {
		t.Fatal("freq/gain/ppm must be rejected for external sources")
	}
	if externalTuningError("external", config.DeviceConfig{Label: "x", MsgType: "scm", FilterID: "1"}) != "" {
		t.Fatal("rtlamr-side settings stay editable")
	}
	if externalTuningError("R820T", config.DeviceConfig{Freq: "868000000"}) != "" {
		t.Fatal("local dongles remain tunable")
	}
}
