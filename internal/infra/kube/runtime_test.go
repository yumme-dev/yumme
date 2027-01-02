package kube

import (
	"errors"
	"fmt"
	"testing"

	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRuntimeApplyReleaseDomainLimits(t *testing.T) {
	makeDomains := func(n int, defaultDomain string) []string {
		domains := make([]string, 0, n+1)
		for i := 0; i < n; i++ {
			domains = append(domains, fmt.Sprintf("custom-%d.example.com", i))
		}
		if defaultDomain != "" {
			domains = append(domains, defaultDomain)
		}
		return domains
	}

	const defaultDomain = "one-abc123.apps.example.com"

	t.Run("9 custom plus default succeeds", func(t *testing.T) {
		r, client, c, _ := runtimeFixture(t)
		m := materialized(c, true)
		domains := makeDomains(9, defaultDomain)
		m.View.Domains = domains
		if _, err := r.Apply(ctx, c, m, Route{Hosts: domains}); err != nil {
			t.Fatalf("Apply with 10 domains failed: %v", err)
		}
		ing, err := client.NetworkingV1().Ingresses("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get ingress: %v", err)
		}
		if len(ing.Spec.Rules) != 10 {
			t.Fatalf("expected 10 ingress rules, got %d", len(ing.Spec.Rules))
		}
	})

	t.Run("10 distinct custom plus default succeeds", func(t *testing.T) {
		r, client, c, _ := runtimeFixture(t)
		m := materialized(c, true)
		domains := makeDomains(runtimeconfig.MaxUserDomains, defaultDomain)
		if len(domains) != runtimeconfig.MaxReleaseDomains {
			t.Fatalf("expected %d release domains, got %d", runtimeconfig.MaxReleaseDomains, len(domains))
		}
		m.View.Domains = domains
		if _, err := r.Apply(ctx, c, m, Route{Hosts: domains}); err != nil {
			t.Fatalf("Apply with 11 release domains failed: %v", err)
		}
		ing, err := client.NetworkingV1().Ingresses("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get ingress: %v", err)
		}
		if len(ing.Spec.Rules) != runtimeconfig.MaxReleaseDomains {
			t.Fatalf("expected %d ingress rules, got %d", runtimeconfig.MaxReleaseDomains, len(ing.Spec.Rules))
		}
	})

	t.Run("12 domains rejected without creating resources", func(t *testing.T) {
		r, client, c, _ := runtimeFixture(t)
		m := materialized(c, true)
		domains := makeDomains(11, defaultDomain)
		m.View.Domains = domains
		if _, err := r.Apply(ctx, c, m, Route{Hosts: domains}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected ErrInvalid for 12 domains, got %v", err)
		}
		if _, err := client.AppsV1().Deployments("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected no deployment created, got %v", err)
		}
		if _, err := client.NetworkingV1().Ingresses("runtime").Get(ctx, DeployedNameForRelease(c.Release), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected no ingress created, got %v", err)
		}
	})

	t.Run("non-HTTP with domain rejected", func(t *testing.T) {
		r, _, c, m := runtimeFixture(t)
		m.View.Domains = []string{"custom-0.example.com"}
		if _, err := r.Apply(ctx, c, m, Route{}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected ErrInvalid for WORKER with domain, got %v", err)
		}
	})

	t.Run("duplicate and non-canonical domains rejected", func(t *testing.T) {
		_, _, c, _ := runtimeFixture(t)
		m := materialized(c, true)
		m.View.Domains = []string{"dup.example.com", "dup.example.com"}
		if err := validateMaterialized(c, m); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected ErrInvalid for duplicate domains, got %v", err)
		}
		m.View.Domains = []string{"UPPER.EXAMPLE.COM"}
		if err := validateMaterialized(c, m); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected ErrInvalid for non-canonical domain, got %v", err)
		}
	})
}
