package runtimeconfig

import (
	"fmt"
	"strings"
	"testing"
)

func TestValidateMaterializedBudgets(t *testing.T) {
	t.Run("variable count", func(t *testing.T) {
		m := Materialized{Variables: map[string]string{}}
		for i := 0; i < 201; i++ {
			m.Variables[fmt.Sprint(i)] = ""
		}
		if ValidateMaterialized(m) == nil {
			t.Fatal("accepted 201 variables")
		}
	})
	t.Run("expanded value", func(t *testing.T) {
		m := Materialized{Variables: map[string]string{"A": strings.Repeat("x", 65537)}}
		if ValidateMaterialized(m) == nil {
			t.Fatal("accepted oversized value")
		}
	})
	t.Run("secret includes files and environment keys", func(t *testing.T) {
		m := Materialized{Variables: map[string]string{}, Files: map[string]string{"/f": strings.Repeat("x", 900<<10)}}
		m.View.Files = []ConfigFile{{Path: "/f", Sensitive: true}}
		m.View.Variables = []Variable{{Name: "A", Sensitive: true}}
		m.Variables["A"] = "x"
		if ValidateMaterialized(m) == nil {
			t.Fatal("accepted oversized Secret")
		}
	})
}

func TestValidateMaterializedValueEncodingAndTotal(t *testing.T) {
	for _, value := range []string{"bad\x00value", string([]byte{0xff})} {
		if ValidateMaterialized(Materialized{Variables: map[string]string{"A": value}}) == nil {
			t.Fatal("invalid encoding accepted")
		}
	}
	m := Materialized{Variables: map[string]string{}, Files: map[string]string{}}
	for i := 0; i < 33; i++ {
		m.Variables[fmt.Sprint(i)] = strings.Repeat("a", 64<<10)
	}
	if ValidateMaterialized(m) == nil {
		t.Fatal("oversized total accepted")
	}
}

func TestEstimatedMaterializedDispatchBytesAndBudget(t *testing.T) {
	part := strings.Repeat("a", 8<<10)
	cmd := make([]string, 63)
	args := make([]string, 128)
	for i := range cmd {
		cmd[i] = part
	}
	for i := range args {
		args[i] = part
	}
	vars := make(map[string]string, 5)
	viewVars := make([]Variable, 0, 5)
	for i := 0; i < 5; i++ {
		name := fmt.Sprintf("SHARED_%d", i)
		vars[name] = strings.Repeat("v", 60<<10)
		viewVars = append(viewVars, Variable{Name: name, Sensitive: false, Configured: true})
	}
	oversize := Materialized{
		View: View{
			DeploymentName: "worker",
			Type:           TypeWorker,
			Command:        cmd,
			Args:           args,
			PreDeployHook: &PreDeployHook{
				Command:        cmd,
				Args:           args,
				WorkingDir:     "/app",
				TimeoutSeconds: 300,
			},
			Variables:  viewVars,
			Files:      []ConfigFile{{Path: "/app/blob", Sensitive: false, Configured: true}},
			Domains:    nil,
			Volumes:    []Volume{{Name: "data", MountPath: "/data", SizeGiB: 10}},
			Probe:      Probe{Path: "/health", Readiness: &ProbeOverride{Path: "/ready"}},
			ExtraPorts: []ExtraPort{{Name: "metrics", Port: 9090}},
		},
		Variables: vars,
		Files:     map[string]string{"/app/blob": strings.Repeat("f", 800<<10)},
	}
	if got := EstimatedMaterializedDispatchBytes(oversize); got <= MaxDispatchPayloadBytes {
		t.Fatalf("expected oversize estimate > %d, got %d", MaxDispatchPayloadBytes, got)
	}
	if err := ValidateMaterialized(oversize); err == nil {
		t.Fatal("expected oversized dispatch payload to be rejected")
	}

	// Trim the hook command/args down so the full materialized payload sits
	// near (but strictly within) the 3.5 MiB dispatch budget.
	nearBoundary := oversize
	nearBoundary.View.PreDeployHook = &PreDeployHook{
		Command:        cmd[:16],
		Args:           args[:32],
		WorkingDir:     "/app",
		TimeoutSeconds: 300,
	}
	if got := EstimatedMaterializedDispatchBytes(nearBoundary); got > MaxDispatchPayloadBytes || got < (2<<20) {
		t.Fatalf("expected near-boundary estimate in [2MiB, 3.5MiB], got %d", got)
	}
	if err := ValidateMaterialized(nearBoundary); err != nil {
		t.Fatalf("expected near-boundary config to pass: %v", err)
	}
}

func TestValidateReleaseDomains(t *testing.T) {
	domains := make([]string, MaxReleaseDomains)
	for i := range domains {
		domains[i] = fmt.Sprintf("d%d.example.com", i)
	}
	if err := ValidateReleaseDomains(TypeHTTP, domains[:9]); err != nil {
		t.Fatalf("9 domains rejected: %v", err)
	}
	if err := ValidateReleaseDomains(TypeHTTP, domains[:MaxUserDomains]); err != nil {
		t.Fatalf("10 domains rejected: %v", err)
	}
	if err := ValidateReleaseDomains(TypeHTTP, domains); err != nil {
		t.Fatalf("11 release domains (10 custom + default) rejected: %v", err)
	}
	twelve := append(append([]string{}, domains...), "d11.example.com")
	if err := ValidateReleaseDomains(TypeHTTP, twelve); err == nil {
		t.Fatal("12 release domains accepted")
	}
	dup := append([]string{}, domains[:10]...)
	dup = append(dup, domains[0])
	if err := ValidateReleaseDomains(TypeHTTP, dup); err == nil {
		t.Fatal("duplicate release domains accepted")
	}
	if err := ValidateReleaseDomains(TypeHTTP, []string{"APP.EXAMPLE.COM"}); err == nil {
		t.Fatal("non-canonical release domain accepted")
	}
	for _, rt := range []string{TypeWorker, TypeTCP, TypeCronJob} {
		if err := ValidateReleaseDomains(rt, nil); err != nil {
			t.Fatalf("%s with 0 domains rejected: %v", rt, err)
		}
		if err := ValidateReleaseDomains(rt, []string{"d0.example.com"}); err == nil {
			t.Fatalf("%s with domain accepted", rt)
		}
	}
	if err := ValidateMaterialized(Materialized{View: View{Type: TypeHTTP, Domains: twelve}}); err == nil {
		t.Fatal("ValidateMaterialized accepted 12 release domains")
	}
	if err := ValidateMaterialized(Materialized{View: View{Type: TypeWorker, Domains: []string{"d0.example.com"}}}); err == nil {
		t.Fatal("ValidateMaterialized accepted domain on WORKER")
	}
}
