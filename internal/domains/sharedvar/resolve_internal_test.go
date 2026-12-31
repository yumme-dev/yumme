package sharedvar

import (
	"strings"
	"testing"
)

func TestResolvedCacheEnforcesSubtreeDepth(t *testing.T) {
	r := &resolver{memo: map[string]resolvedValue{"1/default/X": {Value: "ok", maxDepth: 4}}}
	if _, err := r.resolveKey("1", "default", "X", 2); err == nil {
		t.Fatal("cached subtree bypassed depth limit")
	}
	if _, err := r.resolveKey("1", "default", "X", 1); err != nil {
		t.Fatal(err)
	}
}

func TestResolveBoundsExpansion(t *testing.T) {
	r := &resolver{memo: map[string]resolvedValue{}, visiting: map[string]bool{}, winners: map[string]map[string]candidate{"1/default": {"X": {RawValue: strings.Repeat("x", (900<<10)+1)}}}}
	if _, err := r.resolveKey("1", "default", "X", 1); err == nil {
		t.Fatal("oversized expansion accepted")
	}
}
