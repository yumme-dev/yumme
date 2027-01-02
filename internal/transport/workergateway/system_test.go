package workergateway

import (
	"math"
	"testing"
)

func TestValidOptionalBoundedInt64(t *testing.T) {
	int64Ptr := func(v int64) *int64 { return &v }

	cases := []struct {
		name string
		val  *int64
		max  int64
		want bool
	}{
		{name: "nil cpu", val: nil, max: maxSystemComponentCPUMilli, want: true},
		{name: "zero cpu", val: int64Ptr(0), max: maxSystemComponentCPUMilli, want: true},
		{name: "max cpu", val: int64Ptr(maxSystemComponentCPUMilli), max: maxSystemComponentCPUMilli, want: true},
		{name: "cpu negative", val: int64Ptr(-1), max: maxSystemComponentCPUMilli, want: false},
		{name: "cpu over max", val: int64Ptr(maxSystemComponentCPUMilli + 1), max: maxSystemComponentCPUMilli, want: false},
		{name: "cpu max int64", val: int64Ptr(math.MaxInt64), max: maxSystemComponentCPUMilli, want: false},
		{name: "nil bytes", val: nil, max: maxSystemComponentBytes, want: true},
		{name: "zero bytes", val: int64Ptr(0), max: maxSystemComponentBytes, want: true},
		{name: "max bytes", val: int64Ptr(maxSystemComponentBytes), max: maxSystemComponentBytes, want: true},
		{name: "bytes negative", val: int64Ptr(-1), max: maxSystemComponentBytes, want: false},
		{name: "bytes over max", val: int64Ptr(maxSystemComponentBytes + 1), max: maxSystemComponentBytes, want: false},
		{name: "bytes max int64", val: int64Ptr(math.MaxInt64), max: maxSystemComponentBytes, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := validOptionalBoundedInt64(tc.val, tc.max); got != tc.want {
				t.Fatalf("validOptionalBoundedInt64(%v, %d) = %v, want %v", tc.val, tc.max, got, tc.want)
			}
		})
	}
}
