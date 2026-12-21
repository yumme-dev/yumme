package buildconcurrency

import (
	"testing"
)

func TestConstants(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"role none", RoleNone, "NONE"},
		{"role shared", RoleShared, "SHARED"},
		{"role dedicated", RoleDedicated, "DEDICATED"},
		{"mode auto", ModeAuto, "AUTO"},
		{"mode manual", ModeManual, "MANUAL"},
		{"label build node", LabelBuildNode, "yumme.dev/build-node"},
		{"label build node value", LabelBuildNodeValue, "true"},
		{"taint build only key", TaintBuildOnlyKey, "yumme.dev/build-only"},
		{"taint build only value", TaintBuildOnlyValue, "true"},
		{"annotation build concurrency", AnnotationBuildConcurrency, "yumme.dev/build-concurrency"},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}

	intCases := []struct {
		name string
		got  int
		want int
	}{
		{"max manual concurrency", MaxManualConcurrency, 32},
		{"max auto shared concurrency", MaxAutoSharedConcurrency, 8},
		{"max auto dedicated concurrency", MaxAutoDedicatedConcurrency, 16},
	}
	for _, tc := range intCases {
		if tc.got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, tc.got, tc.want)
		}
	}
}

func TestValidBuildRole(t *testing.T) {
	for _, role := range []string{RoleNone, RoleShared, RoleDedicated} {
		if !ValidBuildRole(role) {
			t.Errorf("ValidBuildRole(%q) = false, want true", role)
		}
	}
	for _, role := range []string{"", "none", "shared", "SHARED ", "UNKNOWN", "BUILD"} {
		if ValidBuildRole(role) {
			t.Errorf("ValidBuildRole(%q) = true, want false", role)
		}
	}
}

func TestValidConcurrencyMode(t *testing.T) {
	for _, mode := range []string{ModeAuto, ModeManual} {
		if !ValidConcurrencyMode(mode) {
			t.Errorf("ValidConcurrencyMode(%q) = false, want true", mode)
		}
	}
	for _, mode := range []string{"", "auto", "AUTO ", "STATIC", "NONE"} {
		if ValidConcurrencyMode(mode) {
			t.Errorf("ValidConcurrencyMode(%q) = true, want false", mode)
		}
	}
}

// TestAutoConcurrency covers common machine shapes in both roles plus
// clamping, memory-bound, and degenerate inputs. Each slot assumes 2 vCPU
// (2000 millis) and 2 GiB (2048 MiB); shared reserves 2048 MiB and caps at 8,
// dedicated reserves 1024 MiB and caps at 16.
func TestAutoConcurrency(t *testing.T) {
	cases := []struct {
		name      string
		cpuMillis int64
		memMiB    int64
		dedicated bool
		want      int
	}{
		// Common shapes: 2C4G, 4C8G, 8C16G, 16C32G.
		{"2C4G shared", 2000, 4096, false, 1},
		{"2C4G dedicated", 2000, 4096, true, 1},
		{"4C8G shared", 4000, 8192, false, 2},
		{"4C8G dedicated", 4000, 8192, true, 2},
		{"8C16G shared", 8000, 16384, false, 4},
		{"8C16G dedicated", 8000, 16384, true, 4},
		{"16C32G shared", 16000, 32768, false, 8},
		{"16C32G dedicated", 16000, 32768, true, 8},
		// CPU-bound vs memory-bound differences.
		{"16C4G dedicated memory-bound", 16000, 4096, true, 1},
		{"8C6G shared memory-bound", 8000, 6144, false, 2},
		{"8C32G shared cpu-bound", 8000, 32768, false, 4},
		// Upper clamp: shared caps at 8, dedicated at 16.
		{"32C64G shared clamps to 8", 32000, 65536, false, 8},
		{"32C64G dedicated reaches 16", 32000, 65536, true, 16},
		{"64C128G dedicated clamps to 16", 64000, 131072, true, 16},
		{"16C64G dedicated cpu-bound to 8", 16000, 65536, true, 8},
		{"64C64G shared cpu-bound clamps to 8", 64000, 65536, false, 8},
		// Memory below or exactly at the reservation degrades to one slot.
		{"1C1G shared below reservation", 1000, 1024, false, 1},
		{"2C2G shared exact reservation", 2000, 2048, false, 1},
		{"4C2G dedicated exact reservation", 4000, 2048, true, 1},
		{"2C3G shared just above reservation", 2000, 3072, false, 1},
		// Degenerate inputs always yield one usable slot.
		{"zero cpu", 0, 4096, false, 1},
		{"zero memory", 2000, 0, true, 1},
		{"negative cpu", -2000, 4096, true, 1},
		{"negative memory", 2000, -4096, false, 1},
		{"both zero", 0, 0, true, 1},
	}
	for _, tc := range cases {
		if got := AutoConcurrency(tc.cpuMillis, tc.memMiB, tc.dedicated); got != tc.want {
			t.Errorf("AutoConcurrency(%d, %d, dedicated=%v) = %d, want %d",
				tc.cpuMillis, tc.memMiB, tc.dedicated, got, tc.want)
		}
	}
}

func TestEffectiveConcurrency(t *testing.T) {
	cases := []struct {
		name        string
		role        string
		recommended int
		override    int
		want        int
	}{
		// Role NONE never runs builds, even with an override.
		{"none no override", RoleNone, 4, 0, 0},
		{"none with override", RoleNone, 4, 12, 0},
		// No override: recommended wins with a floor of 1.
		{"shared recommended", RoleShared, 4, 0, 4},
		{"dedicated recommended", RoleDedicated, 8, 0, 8},
		{"recommended zero floors to one", RoleShared, 0, 0, 1},
		{"recommended negative floors to one", RoleDedicated, -3, 0, 1},
		// Positive override wins and clamps to [1, MaxManualConcurrency].
		{"override one", RoleShared, 4, 1, 1},
		{"override below max", RoleDedicated, 4, 20, 20},
		{"override at max", RoleShared, 4, MaxManualConcurrency, 32},
		{"override above max clamps", RoleDedicated, 4, 33, 32},
		{"override far above max clamps", RoleShared, 4, 1000, 32},
	}
	for _, tc := range cases {
		if got := EffectiveConcurrency(tc.role, tc.recommended, tc.override); got != tc.want {
			t.Errorf("EffectiveConcurrency(%q, %d, %d) = %d, want %d",
				tc.role, tc.recommended, tc.override, got, tc.want)
		}
	}
}

func TestEffectiveNodeCapacity(t *testing.T) {
	cases := []struct {
		name           string
		mode           string
		autoCapacity   int
		manualCapacity int
		want           int
	}{
		{"manual uses manual capacity", ModeManual, 4, 7, 7},
		{"manual zero floors to one", ModeManual, 4, 0, 1},
		{"manual negative floors to one", ModeManual, 4, -2, 1},
		{"auto uses auto capacity", ModeAuto, 4, 7, 4},
		{"empty mode behaves as auto", "", 4, 7, 4},
		{"auto zero floors to one", ModeAuto, 0, 7, 1},
		{"auto negative floors to one", ModeAuto, -5, 7, 1},
		{"auto ignores manual", ModeAuto, 3, 0, 3},
	}
	for _, tc := range cases {
		if got := EffectiveNodeCapacity(tc.mode, tc.autoCapacity, tc.manualCapacity); got != tc.want {
			t.Errorf("EffectiveNodeCapacity(%q, %d, %d) = %d, want %d",
				tc.mode, tc.autoCapacity, tc.manualCapacity, got, tc.want)
		}
	}
}
