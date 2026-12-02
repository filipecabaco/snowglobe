package oci

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

// An image unpacks to at most its budget, whatever its entries say they hold: past it the copy
// fails, saying how to allow more
func TestAnImageUnpacksToNoMoreThanItsBudget(t *testing.T) {
	b := &budget{left: 10, max: 10}
	var out bytes.Buffer
	if err := b.copy(&out, strings.NewReader("123456")); err != nil || out.String() != "123456" {
		t.Fatalf("within the budget: %q, %v", out.String(), err)
	}
	if err := b.copy(&out, strings.NewReader("7890")); err != nil {
		t.Fatalf("up to the budget exactly: %v", err)
	}
	err := b.copy(io.Discard, strings.NewReader("x"))
	if err == nil || !strings.Contains(err.Error(), "SNOWGLOBE_MAX_IMAGE_GB") {
		t.Fatalf("past the budget: %v", err)
	}

	// SNOWGLOBE_MAX_IMAGE_GB sets it; anything but a positive number keeps the default
	t.Setenv("SNOWGLOBE_MAX_IMAGE_GB", "2")
	if b := newBudget(); b.max != 2<<30 {
		t.Errorf("SNOWGLOBE_MAX_IMAGE_GB=2: %d", b.max)
	}
	for _, v := range []string{"", "0", "-1", "lots"} {
		t.Setenv("SNOWGLOBE_MAX_IMAGE_GB", v)
		if b := newBudget(); b.max != maxImageGB<<30 {
			t.Errorf("SNOWGLOBE_MAX_IMAGE_GB=%q: %d", v, b.max)
		}
	}
}
