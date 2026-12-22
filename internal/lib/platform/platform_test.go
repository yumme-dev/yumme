package platform

import (
	"testing"
)

func TestSupported(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  bool
	}{
		{"canonical amd64", LinuxAMD64, true},
		{"canonical arm64", LinuxARM64, true},
		{"uppercase with whitespace", "  Linux/AMD64 ", true},
		{"uppercase arm64", "LINUX/ARM64", true},
		{"empty string", "", false},
		{"windows amd64", "windows/amd64", false},
		{"linux 386", "linux/386", false},
		{"extra path segment", "linux/arm64/v8", false},
		{"darwin arm64", "darwin/arm64", false},
		{"garbage", "not a platform!", false},
		{"os only", "linux/", false},
		{"arch only", "/amd64", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Supported(tc.input); got != tc.want {
				t.Fatalf("Supported(%q) = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}

func TestParse(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		osName string
		arch   string
		ok     bool
	}{
		{"canonical amd64", LinuxAMD64, "linux", "amd64", true},
		{"canonical arm64", LinuxARM64, "linux", "arm64", true},
		{"uppercase with whitespace", "  LINUX/AMD64\t", "linux", "amd64", true},
		{"empty string", "", "", "", false},
		{"windows amd64", "windows/amd64", "", "", false},
		{"linux 386", "linux/386", "", "", false},
		{"extra path segment", "linux/arm64/v8", "", "", false},
		{"darwin arm64", "darwin/arm64", "", "", false},
		{"os only", "linux", "", "", false},
		{"os only with slash", "linux/", "", "", false},
		{"arch only", "/amd64", "", "", false},
		{"garbage", "@#!", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			osName, arch, ok := Parse(tc.input)
			if ok != tc.ok || osName != tc.osName || arch != tc.arch {
				t.Fatalf("Parse(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.input, osName, arch, ok, tc.osName, tc.arch, tc.ok)
			}
		})
	}
}

func TestFromOSArch(t *testing.T) {
	cases := []struct {
		name   string
		osName string
		arch   string
		want   string
		wantOK bool
	}{
		{"canonical amd64", "linux", "amd64", LinuxAMD64, true},
		{"canonical arm64", "linux", "arm64", LinuxARM64, true},
		{"uppercase with whitespace", " Linux ", "ARM64", LinuxARM64, true},
		{"unsupported os", "windows", "amd64", "", false},
		{"unsupported arch", "linux", "386", "", false},
		{"empty os", "", "amd64", "", false},
		{"empty arch", "linux", "", "", false},
		{"both empty", "", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := FromOSArch(tc.osName, tc.arch)
			if got != tc.want || ok != tc.wantOK {
				t.Fatalf("FromOSArch(%q, %q) = (%q, %v), want (%q, %v)", tc.osName, tc.arch, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestEffective(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
		ok    bool
	}{
		{"canonical amd64", LinuxAMD64, LinuxAMD64, true},
		{"canonical arm64", LinuxARM64, LinuxARM64, true},
		{"normalized input", " Linux/AMD64 ", LinuxAMD64, true},
		{"empty string falls back to default", "", Default, true},
		{"whitespace only falls back to default", "   ", Default, true},
		{"windows amd64 rejected", "windows/amd64", "", false},
		{"darwin arm64 rejected", "darwin/arm64", "", false},
		{"garbage rejected", "no/slash/garbage", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Effective(tc.input)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("Effective(%q) = (%q, %v), want (%q, %v)", tc.input, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestDefaultIsCanonicalAndSupported(t *testing.T) {
	if Default != LinuxAMD64 {
		t.Fatalf("Default = %q, want %q", Default, LinuxAMD64)
	}
	if !Supported(Default) {
		t.Fatalf("Default platform %q must be supported", Default)
	}
}
