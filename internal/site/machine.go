package site

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// MachineOptions are armless's options for how a page's machine runs its guest's code, by armless's
// names for them. They change its speed and never what the guest computes, and armless's defaults
// suit nearly every site. nil: armless's default.
type MachineOptions struct {
	// How often a block of code runs before it is compiled
	JITThreshold *int `json:"jit_threshold,omitempty"`
	// "loop" or false. Not true (tail calls): armless uses them where they are safe, and Safari 27.0
	// to 27.2 can crash on them
	JITLink any `json:"jit_link,omitempty"`
	// false: NEON without wasm's SIMD
	JITSIMD *bool `json:"jit_simd,omitempty"`
}

// ParseMachineOptions reads a JSON object of them; nil if it sets none.
func ParseMachineOptions(s string) (*MachineOptions, error) {
	if s == "" {
		return nil, nil
	}
	m := &MachineOptions{}
	d := json.NewDecoder(bytes.NewReader([]byte(s)))
	d.DisallowUnknownFields()
	if err := d.Decode(m); err != nil {
		return nil, fmt.Errorf("machine options %s: %w", s, err)
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("machine options %s: more than one JSON object", s)
	}
	if m.JITThreshold != nil && (*m.JITThreshold < 1 || *m.JITThreshold > 1<<30) {
		return nil, fmt.Errorf("machine options %s: jit_threshold is a number of runs, 1 or more", s)
	}
	if m.JITLink != nil && m.JITLink != "loop" && m.JITLink != false {
		return nil, fmt.Errorf(`machine options %s: jit_link is "loop" or false`, s)
	}
	if *m == (MachineOptions{}) {
		return nil, nil
	}
	return m, nil
}
