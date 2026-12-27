package site

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseMachineOptions(t *testing.T) {
	for _, same := range []string{
		`{"jit_threshold":8192}`, `{"jit_link":"loop","large_tlb":false}`, `{"jit_link":false,"jit_merge":true}`,
		`{"jit_simd":false,"jit_sqrt":false,"jit_smp_stores":false,"long_runs":false,"write_filter":false}`,
	} {
		m, err := ParseMachineOptions(same)
		if err != nil {
			t.Fatalf("%s: %v", same, err)
		}
		if got, _ := json.Marshal(m); string(got) != same {
			t.Errorf("%s became %s", same, got)
		}
	}
	for _, none := range []string{"", "{}", "null"} {
		if m, err := ParseMachineOptions(none); m != nil || err != nil {
			t.Errorf("%q: %+v, %v", none, m, err)
		}
	}
	for _, bad := range []string{`{"jit_treshold":1}`, `{"memory_mb":1}`, `{"jit_threshold":0}`, `{"jit_threshold":-1}`, `{"jit_threshold":"1"}`, `{"jit_link":true}`, `{"jit_merge":1}`, `{} {}`, `fast`, `[]`} {
		if m, err := ParseMachineOptions(bad); err == nil {
			t.Errorf("%s was taken as %+v", bad, m)
		}
	}
}

func TestMachineOptionsReachThePage(t *testing.T) {
	m, err := ParseMachineOptions(`{"jit_threshold":8192,"jit_link":false}`)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := render(t, Page{Title: "Demo", MemoryMB: 256, Network: "none", CPUs: 1, JIT: true, Machine: m})
	if !strings.Contains(page, `...{"jit_threshold":8192,"jit_link":false},`) {
		t.Error("the page's machine lacks its options")
	}
	if page, _ = render(t, Page{Title: "Demo", MemoryMB: 256, Network: "none", CPUs: 1, JIT: true}); strings.Contains(page, "jit_threshold") || strings.Contains(page, "...null") {
		t.Error("options nobody asked for")
	}
}
