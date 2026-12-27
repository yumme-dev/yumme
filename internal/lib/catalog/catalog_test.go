package catalog

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

func allIDs() []string {
	return []string{"postgres", "redis", "mysql", "kafka", "pulsar", "rustfs", "grafana", "victoriametrics", "victorialogs", "gitea"}
}

func categoryCounts() map[string]int {
	return map[string]int{
		CategoryDatabase: 3, // postgres, redis, mysql
		CategoryMQ:       2, // kafka, pulsar
		CategoryStorage:  1, // rustfs
		CategoryApp:      4, // grafana, victoriametrics, victorialogs, gitea
	}
}

func TestRegistryCompleteness(t *testing.T) {
	list := List("")
	if len(list) != 10 {
		t.Fatalf("expected 10 built-in templates, got %d", len(list))
	}
	seen := make(map[string]bool, len(list))
	for i, tmpl := range list {
		if want := allIDs()[i]; tmpl.ID != want {
			t.Fatalf("registry order changed: index %d is %q, want %q", i, tmpl.ID, want)
		}
		if seen[tmpl.ID] {
			t.Fatalf("duplicate template id %q", tmpl.ID)
		}
		seen[tmpl.ID] = true
		if tmpl.Category == "" || tmpl.Name == "" || tmpl.Summary == "" || tmpl.ImageTemplate == "" || tmpl.ConnectionTemplate == "" {
			t.Fatalf("template %q missing required display fields", tmpl.ID)
		}
		if !strings.Contains(tmpl.ImageTemplate, "{{version}}") {
			t.Fatalf("template %q image template lacks {{version}}: %s", tmpl.ID, tmpl.ImageTemplate)
		}
		if !slices.Contains([]string{runtimeconfig.TypeHTTP, runtimeconfig.TypeTCP, runtimeconfig.TypeWorker}, tmpl.RuntimeType) {
			t.Fatalf("template %q invalid runtime type %q", tmpl.ID, tmpl.RuntimeType)
		}
		if !slices.Contains(tmpl.Versions, tmpl.DefaultVersion) {
			t.Fatalf("template %q default version %q not in versions %v", tmpl.ID, tmpl.DefaultVersion, tmpl.Versions)
		}
		if len(tmpl.Volumes) == 0 {
			t.Fatalf("template %q has no persistent volume", tmpl.ID)
		}
	}
	for _, id := range allIDs() {
		if _, ok := Get(id); !ok {
			t.Fatalf("Get(%q) not found", id)
		}
	}
	if _, ok := Get("no-such-template"); ok {
		t.Fatal("Get should report missing templates")
	}
}

func TestListFiltersByCategory(t *testing.T) {
	if got := len(List("")); got != 10 {
		t.Fatalf("List(\"\") = %d templates, want 10", got)
	}
	for category, want := range categoryCounts() {
		if got := len(List(category)); got != want {
			t.Fatalf("List(%q) = %d templates, want %d", category, got, want)
		}
	}
	for _, tmpl := range List(CategoryMQ) {
		if tmpl.Category != CategoryMQ {
			t.Fatalf("List(%q) leaked category %q", CategoryMQ, tmpl.Category)
		}
	}
	if got := len(List("NOSUCH")); got != 0 {
		t.Fatalf("List(unknown) should be empty, got %d", got)
	}
}

func TestListAndGetReturnDeepCopies(t *testing.T) {
	first := List(CategoryStorage)
	first[0].ID = "mutated"
	first[0].Versions[0] = "mutated"
	first[0].ExtraPorts = nil
	first[0].Variables = nil

	again := List(CategoryStorage)
	if again[0].ID != "rustfs" || again[0].Versions[0] != "latest" {
		t.Fatalf("registry was mutated through List copy: %+v", again[0])
	}
	if len(again[0].ExtraPorts) != 1 || again[0].ExtraPorts[0].Name != "console" {
		t.Fatalf("registry ExtraPorts were mutated through List copy: %+v", again[0].ExtraPorts)
	}

	tmpl, _ := Get("redis")
	tmpl.Args[0] = "mutated"
	tmpl.Variables[0].Name = "mutated"
	fresh, _ := Get("redis")
	if fresh.Args[0] != `exec redis-server --appendonly yes --requirepass "$REDIS_PASSWORD"` {
		t.Fatalf("registry Args were mutated through Get copy: %+v", fresh.Args)
	}
	if fresh.Variables[0].Name != "REDIS_PASSWORD" {
		t.Fatalf("registry Variables were mutated through Get copy: %+v", fresh.Variables)
	}
}

func TestHostHelpers(t *testing.T) {
	if got := InternalHost("kafka-app", "team-a"); got != "kafka-app-default.prod-team-a.svc.cluster.local" {
		t.Fatalf("InternalHost = %q", got)
	}
	if got := ShortHost("kafka-app"); got != "kafka-app-default" {
		t.Fatalf("ShortHost = %q", got)
	}
}

func TestInternalHostFor(t *testing.T) {
	tests := []struct {
		appName, deploymentSlug, envSlug, spaceSlug string
		want                                        string
	}{
		{"kafka-app", "", "", "team-a", "kafka-app-default.prod-team-a.svc.cluster.local"},
		{"kafka-app", "default", "prod", "team-a", "kafka-app-default.prod-team-a.svc.cluster.local"},
		{"myapp", "canary", "prod", "team-a", "myapp-canary.prod-team-a.svc.cluster.local"},
		{"myapp", "us-west", "staging", "team-a", "myapp-us-west.staging-team-a.svc.cluster.local"},
		{"myapp", "canary-1", "", "default", "myapp-canary-1.prod-default.svc.cluster.local"},
	}
	for _, tt := range tests {
		if got := InternalHostFor(tt.appName, tt.deploymentSlug, tt.envSlug, tt.spaceSlug); got != tt.want {
			t.Errorf("InternalHostFor(%q, %q, %q, %q) = %q, want %q", tt.appName, tt.deploymentSlug, tt.envSlug, tt.spaceSlug, got, tt.want)
		}
	}
}

func TestShortHostFor(t *testing.T) {
	tests := []struct {
		appName, deploymentSlug string
		want                    string
	}{
		{"kafka-app", "", "kafka-app-default"},
		{"kafka-app", "default", "kafka-app-default"},
		{"myapp", "canary", "myapp-canary"},
		{"myapp", " us-west ", "myapp-us-west"},
	}
	for _, tt := range tests {
		if got := ShortHostFor(tt.appName, tt.deploymentSlug); got != tt.want {
			t.Errorf("ShortHostFor(%q, %q) = %q, want %q", tt.appName, tt.deploymentSlug, got, tt.want)
		}
	}
}

func TestInternalHostForEnv(t *testing.T) {
	tests := []struct {
		appName, envSlug, spaceSlug string
		want                        string
	}{
		{"kafka-app", "prod", "team-a", "kafka-app-default.prod-team-a.svc.cluster.local"},
		{"kafka-app", "", "team-a", "kafka-app-default.prod-team-a.svc.cluster.local"},
		{"myapp", "staging", "team-a", "myapp-default.staging-team-a.svc.cluster.local"},
		{"myapp", "canary-1", "default", "myapp-default.canary-1-default.svc.cluster.local"},
	}
	for _, tt := range tests {
		if got := InternalHostForEnv(tt.appName, tt.envSlug, tt.spaceSlug); got != tt.want {
			t.Errorf("InternalHostForEnv(%q, %q, %q) = %q, want %q", tt.appName, tt.envSlug, tt.spaceSlug, got, tt.want)
		}
	}
	// The env-scoped helper must stay pinned to the built-in default deployment.
	if got := InternalHostForEnv("myapp", "staging", "s1"); got != InternalHostFor("myapp", naming.DefaultDeploymentSlug, "staging", "s1") {
		t.Errorf("InternalHostForEnv = %q, want delegation to InternalHostFor with the default deployment slug", got)
	}
}

func TestGenerateSecret(t *testing.T) {
	alphabet := regexp.MustCompile(`^[A-Za-z0-9]+$`)
	for _, length := range []int{0, -5, 24} {
		secret, err := GenerateSecret(length)
		if err != nil {
			t.Fatalf("GenerateSecret(%d) error: %v", length, err)
		}
		if len(secret) != 24 {
			t.Fatalf("GenerateSecret(%d) length = %d, want default 24", length, len(secret))
		}
		if !alphabet.MatchString(secret) {
			t.Fatalf("GenerateSecret produced non-alphanumeric value: %q", secret)
		}
	}
	secret, err := GenerateSecret(32)
	if err != nil || len(secret) != 32 {
		t.Fatalf("GenerateSecret(32) = %q, %v", secret, err)
	}
	a, _ := GenerateSecret(24)
	b, _ := GenerateSecret(24)
	if a == b {
		t.Fatalf("GenerateSecret returned identical values twice: %q", a)
	}
}

// deployBase returns common deploy options exercising the internal host path.
func deployBase() DeployOptions {
	return DeployOptions{InternalHost: InternalHost("myapp", "team-a")}
}

// TestBuildDeployConfigAllTemplates verifies every built-in template renders a
// deployment-ready, fully valid runtime config with default options.
func TestBuildDeployConfigAllTemplates(t *testing.T) {
	for _, tmpl := range List("") {
		t.Run(tmpl.ID, func(t *testing.T) {
			built, err := BuildDeployConfig(tmpl, deployBase(), nil)
			if err != nil {
				t.Fatalf("BuildDeployConfig(%s) error: %v", tmpl.ID, err)
			}
			if !strings.Contains(built.ImageRef, tmpl.DefaultVersion) {
				t.Fatalf("ImageRef %q does not contain default version %q", built.ImageRef, tmpl.DefaultVersion)
			}
			in := built.RuntimeInput
			if !in.Confirmed {
				t.Fatalf("RuntimeInput not confirmed: %+v", in)
			}
			// The builder already validates, but assert the output passes
			// runtimeconfig.Validate independently.
			if _, err := runtimeconfig.Validate(in); err != nil {
				t.Fatalf("built input fails runtimeconfig.Validate: %v", err)
			}
			if in.Type != tmpl.RuntimeType || in.Port != tmpl.Port {
				t.Fatalf("runtime type/port mismatch: got %s/%d want %s/%d", in.Type, in.Port, tmpl.RuntimeType, tmpl.Port)
			}
			if len(in.Volumes) != len(tmpl.Volumes) {
				t.Fatalf("volume count mismatch: got %d want %d", len(in.Volumes), len(tmpl.Volumes))
			}
			for i, v := range in.Volumes {
				spec := tmpl.Volumes[i]
				if v.Name != spec.Name || v.MountPath != spec.MountPath || v.SizeGiB != spec.DefaultSizeGiB {
					t.Fatalf("volume mismatch: got %+v want %+v", v, spec)
				}
			}
			if !slices.Equal(in.Command, tmpl.Command) || !slices.Equal(in.Args, tmpl.Args) {
				t.Fatalf("command/args mismatch: got %v/%v want %v/%v", in.Command, in.Args, tmpl.Command, tmpl.Args)
			}
			// TCP templates must not carry a probe path; HTTP templates must.
			if tmpl.RuntimeType == runtimeconfig.TypeTCP && in.Probe.Path != "" {
				t.Fatalf("TCP template %q has probe path %q", tmpl.ID, in.Probe.Path)
			}
			if tmpl.RuntimeType == runtimeconfig.TypeHTTP && in.Probe.Path == "" {
				t.Fatalf("HTTP template %q missing probe path", tmpl.ID)
			}
			if !slices.Equal(in.ExtraPorts, tmpl.ExtraPorts) {
				t.Fatalf("extra ports mismatch: got %+v want %+v", in.ExtraPorts, tmpl.ExtraPorts)
			}
		})
	}
}

func TestBuildDeployConfigVersionHandling(t *testing.T) {
	tmpl, _ := Get("postgres")

	// Empty version falls back to the template default.
	built, err := BuildDeployConfig(tmpl, deployBase(), nil)
	if err != nil || !strings.HasSuffix(built.ImageRef, ":18-alpine") {
		t.Fatalf("default version handling: %q, %v", built.ImageRef, err)
	}
	// Curated version is accepted.
	built, err = BuildDeployConfig(tmpl, DeployOptions{Version: "16-alpine"}, nil)
	if err != nil || !strings.HasSuffix(built.ImageRef, ":16-alpine") {
		t.Fatalf("curated version handling: %q, %v", built.ImageRef, err)
	}
	// Arbitrary well-formed OCI tag is accepted.
	built, err = BuildDeployConfig(tmpl, DeployOptions{Version: "17.6-alpine3.22"}, nil)
	if err != nil || !strings.HasSuffix(built.ImageRef, ":17.6-alpine3.22") {
		t.Fatalf("OCI tag handling: %q, %v", built.ImageRef, err)
	}
	// Malformed tags are rejected.
	for _, bad := range []string{"..bad", "-leadingdot", "with space", "bad tag$", strings.Repeat("x", 65)} {
		if _, err := BuildDeployConfig(tmpl, DeployOptions{Version: bad}, nil); err == nil {
			t.Fatalf("version %q should be rejected", bad)
		}
	}
}

func TestBuildDeployConfigStorageAndResources(t *testing.T) {
	tmpl, _ := Get("postgres")

	// Default storage uses the volume spec default (2 GiB).
	built, err := BuildDeployConfig(tmpl, deployBase(), nil)
	if err != nil || built.RuntimeInput.Volumes[0].SizeGiB != 2 {
		t.Fatalf("default storage: %+v, %v", built.RuntimeInput.Volumes, err)
	}
	// Explicit storage applies.
	built, err = BuildDeployConfig(tmpl, DeployOptions{StorageSizeGiB: 7}, nil)
	if err != nil || built.RuntimeInput.Volumes[0].SizeGiB != 7 {
		t.Fatalf("explicit storage: %+v, %v", built.RuntimeInput.Volumes, err)
	}
	// Out-of-range storage is rejected.
	if _, err := BuildDeployConfig(tmpl, DeployOptions{StorageSizeGiB: 200}, nil); err == nil {
		t.Fatal("storage 200 GiB should be rejected")
	}
	if _, err := BuildDeployConfig(tmpl, DeployOptions{StorageSizeGiB: -3}, nil); err == nil {
		t.Fatal("negative storage should be rejected")
	}

	// CPU limit lowering adjusts the request down.
	built, err = BuildDeployConfig(tmpl, DeployOptions{CPULimitMilli: 200}, nil)
	if err != nil {
		t.Fatalf("cpu limit error: %v", err)
	}
	if built.RuntimeInput.Resources.CPULimitMilli != 200 || built.RuntimeInput.Resources.CPURequestMilli != 200 {
		t.Fatalf("cpu adjustment: %+v", built.RuntimeInput.Resources)
	}
	// Memory limit lowering adjusts the request only when it exceeds the limit.
	built, err = BuildDeployConfig(tmpl, DeployOptions{MemoryLimitMiB: 384}, nil)
	if err != nil {
		t.Fatalf("memory limit error: %v", err)
	}
	if built.RuntimeInput.Resources.MemoryLimitMiB != 384 || built.RuntimeInput.Resources.MemoryRequestMiB != 256 {
		t.Fatalf("memory adjustment: %+v", built.RuntimeInput.Resources)
	}
	// A lower limit forces the request down to stay within Validate bounds.
	built, err = BuildDeployConfig(tmpl, DeployOptions{MemoryLimitMiB: 128}, nil)
	if err != nil {
		t.Fatalf("memory limit error: %v", err)
	}
	if built.RuntimeInput.Resources.MemoryLimitMiB != 128 || built.RuntimeInput.Resources.MemoryRequestMiB != 128 {
		t.Fatalf("memory adjustment: %+v", built.RuntimeInput.Resources)
	}
	// A template whose default request exceeds the new limit is adjusted down.
	mysql, _ := Get("mysql")
	built, err = BuildDeployConfig(mysql, DeployOptions{MemoryLimitMiB: 192}, nil)
	if err != nil {
		t.Fatalf("mysql memory limit error: %v", err)
	}
	if built.RuntimeInput.Resources.MemoryLimitMiB != 192 || built.RuntimeInput.Resources.MemoryRequestMiB != 192 {
		t.Fatalf("mysql memory adjustment: %+v", built.RuntimeInput.Resources)
	}
	// Out-of-bounds limits are rejected before Validate.
	if _, err := BuildDeployConfig(tmpl, DeployOptions{CPULimitMilli: 20000}, nil); err == nil {
		t.Fatal("cpu limit 20000 should be rejected")
	}
	if _, err := BuildDeployConfig(tmpl, DeployOptions{MemoryLimitMiB: 16}, nil); err == nil {
		t.Fatal("memory limit 16 MiB should be rejected")
	}
}

func TestBuildDeployConfigOverrides(t *testing.T) {
	tmpl, _ := Get("postgres")

	// Editable overrides apply.
	built, err := BuildDeployConfig(tmpl, DeployOptions{
		InternalHost: InternalHost("pg", "s1"),
		Overrides:    map[string]string{"POSTGRES_DB": "bizdb", "POSTGRES_USER": "owner"},
	}, nil)
	if err != nil {
		t.Fatalf("editable overrides rejected: %v", err)
	}
	values := variableValues(built.RuntimeInput.Variables)
	if values["POSTGRES_DB"] != "bizdb" || values["POSTGRES_USER"] != "owner" {
		t.Fatalf("editable overrides not applied: %+v", values)
	}

	// Non-editable overrides are rejected.
	if _, err := BuildDeployConfig(tmpl, DeployOptions{Overrides: map[string]string{"PGDATA": "/evil"}}, nil); err == nil {
		t.Fatal("non-editable override should be rejected")
	}
	// Sensitive auto-generated variables are not editable either.
	if _, err := BuildDeployConfig(tmpl, DeployOptions{Overrides: map[string]string{"POSTGRES_PASSWORD": "hunter2"}}, nil); err == nil {
		t.Fatal("override on auto-generated secret should be rejected")
	}
	// Unknown overrides are rejected.
	if _, err := BuildDeployConfig(tmpl, DeployOptions{Overrides: map[string]string{"NO_SUCH_VAR": "x"}}, nil); err == nil {
		t.Fatal("unknown override should be rejected")
	}
}

func TestBuildDeployConfigGeneratesSecrets(t *testing.T) {
	tmpl, _ := Get("redis")

	// A custom generator is used for auto-generated variables.
	built, err := BuildDeployConfig(tmpl, deployBase(), func() (string, error) { return "fixed-secret-value", nil })
	if err != nil {
		t.Fatalf("custom secretGen error: %v", err)
	}
	values := variableValues(built.RuntimeInput.Variables)
	if values["REDIS_PASSWORD"] != "fixed-secret-value" {
		t.Fatalf("custom secret not used: %+v", values)
	}

	// Generator errors propagate.
	if _, err := BuildDeployConfig(tmpl, deployBase(), func() (string, error) { return "", errors.New("boom") }); err == nil {
		t.Fatal("secretGen error should propagate")
	}

	// Nil generator falls back to GenerateSecret(24).
	built, err = BuildDeployConfig(tmpl, deployBase(), nil)
	if err != nil {
		t.Fatalf("nil secretGen error: %v", err)
	}
	secret := variableValues(built.RuntimeInput.Variables)["REDIS_PASSWORD"]
	if len(secret) != 24 {
		t.Fatalf("fallback secret length = %d, want 24", len(secret))
	}

	// Generated variables are stored as sensitive values.
	for _, v := range built.RuntimeInput.Variables {
		if v.Name == "REDIS_PASSWORD" && !v.Sensitive {
			t.Fatal("REDIS_PASSWORD should be sensitive")
		}
	}
}

func TestBuildDeployConfigKafkaHostSubstitution(t *testing.T) {
	tmpl, _ := Get("kafka")
	host := InternalHost("kafka-app", "team-a")
	built, err := BuildDeployConfig(tmpl, DeployOptions{InternalHost: host}, nil)
	if err != nil {
		t.Fatalf("kafka build error: %v", err)
	}
	values := variableValues(built.RuntimeInput.Variables)
	want := "PLAINTEXT://" + host + ":9092"
	if values["KAFKA_ADVERTISED_LISTENERS"] != want {
		t.Fatalf("KAFKA_ADVERTISED_LISTENERS = %q, want %q", values["KAFKA_ADVERTISED_LISTENERS"], want)
	}
	// Unrelated plumbing values stay untouched.
	if values["KAFKA_NODE_ID"] != "1" || values["KAFKA_HEAP_OPTS"] != "-Xmx256m -Xms128m" {
		t.Fatalf("unexpected kafka variables: %+v", values)
	}
}

func TestBuildDeployConfigExtraPorts(t *testing.T) {
	pulsar, _ := Get("pulsar")
	built, err := BuildDeployConfig(pulsar, deployBase(), nil)
	if err != nil {
		t.Fatalf("pulsar build error: %v", err)
	}
	if !slices.Equal(built.RuntimeInput.ExtraPorts, []runtimeconfig.ExtraPort{{Name: "admin", Port: 8080}}) {
		t.Fatalf("pulsar extra ports = %+v", built.RuntimeInput.ExtraPorts)
	}

	rustfs, _ := Get("rustfs")
	built, err = BuildDeployConfig(rustfs, deployBase(), nil)
	if err != nil {
		t.Fatalf("rustfs build error: %v", err)
	}
	if !slices.Equal(built.RuntimeInput.ExtraPorts, []runtimeconfig.ExtraPort{{Name: "console", Port: 9001}}) {
		t.Fatalf("rustfs extra ports = %+v", built.RuntimeInput.ExtraPorts)
	}

	kafka, _ := Get("kafka")
	built, err = BuildDeployConfig(kafka, deployBase(), nil)
	if err != nil {
		t.Fatalf("kafka build error: %v", err)
	}
	if len(built.RuntimeInput.ExtraPorts) != 0 {
		t.Fatalf("kafka should have no extra ports: %+v", built.RuntimeInput.ExtraPorts)
	}
}

func variableValues(vars []runtimeconfig.VariableInput) map[string]string {
	out := make(map[string]string, len(vars))
	for _, v := range vars {
		out[v.Name] = v.Value
	}
	return out
}

func TestRenderConnectionMasksSecrets(t *testing.T) {
	tmpl, _ := Get("postgres")
	host := InternalHost("pg", "s1")
	vars := map[string]string{
		"POSTGRES_USER":     "owner",
		"POSTGRES_DB":       "bizdb",
		"POSTGRES_PASSWORD": "s3cr3t-value",
	}

	hidden := RenderConnection(tmpl, host, 5432, "", vars, false)
	if hidden.SecretsRevealed {
		t.Fatal("SecretsRevealed should be false")
	}
	if hidden.ConnectionURL != "postgresql://owner:********@pg-default.prod-s1.svc.cluster.local:5432/bizdb" {
		t.Fatalf("masked URL = %q", hidden.ConnectionURL)
	}
	for _, f := range hidden.Fields {
		if f.Sensitive && f.Value != "" {
			t.Fatalf("sensitive field %q leaked value when masked", f.Name)
		}
		if !f.Sensitive && f.Value == "" {
			t.Fatalf("non-sensitive field %q lost value when masked", f.Name)
		}
	}

	revealed := RenderConnection(tmpl, host, 5432, "", vars, true)
	if !revealed.SecretsRevealed {
		t.Fatal("SecretsRevealed should be true")
	}
	if revealed.ConnectionURL != "postgresql://owner:s3cr3t-value@pg-default.prod-s1.svc.cluster.local:5432/bizdb" {
		t.Fatalf("revealed URL = %q", revealed.ConnectionURL)
	}
	byName := connectionFields(revealed.Fields)
	if byName["POSTGRES_PASSWORD"].Value != "s3cr3t-value" || !byName["POSTGRES_PASSWORD"].Sensitive {
		t.Fatalf("revealed password field = %+v", byName["POSTGRES_PASSWORD"])
	}
	if byName["POSTGRES_DB"].Value != "bizdb" || byName["POSTGRES_DB"].Sensitive {
		t.Fatalf("db field = %+v", byName["POSTGRES_DB"])
	}
}

func TestRenderConnectionOnlyExposesUserFacingFields(t *testing.T) {
	tmpl, _ := Get("kafka")
	info := RenderConnection(tmpl, "kafka-host", 9092, "", map[string]string{}, true)
	if info.ConnectionURL != "kafka-host:9092" {
		t.Fatalf("kafka URL = %q", info.ConnectionURL)
	}
	// Kafka exposes only internal plumbing variables, so the card has no fields.
	if len(info.Fields) != 0 {
		t.Fatalf("kafka fields should be empty, got %+v", info.Fields)
	}

	// Pulsar likewise has only plumbing variables.
	pulsar, _ := Get("pulsar")
	info = RenderConnection(pulsar, "pulsar-host", 6650, "", map[string]string{}, true)
	if info.ConnectionURL != "pulsar://pulsar-host:6650" || len(info.Fields) != 0 {
		t.Fatalf("pulsar info = %+v", info)
	}
}

func TestRenderConnectionDefaultDomainAndVars(t *testing.T) {
	tmpl, _ := Get("grafana")
	vars := map[string]string{
		"GF_SECURITY_ADMIN_USER":     "boss",
		"GF_SECURITY_ADMIN_PASSWORD": "pw-123456",
	}
	info := RenderConnection(tmpl, "grafana-app-default", 3000, "grafana.example.com", vars, false)
	if info.ConnectionURL != "https://grafana.example.com" {
		t.Fatalf("grafana URL = %q", info.ConnectionURL)
	}
	byName := connectionFields(info.Fields)
	if byName["GF_SECURITY_ADMIN_USER"].Value != "boss" {
		t.Fatalf("admin user field = %+v", byName["GF_SECURITY_ADMIN_USER"])
	}
	if byName["GF_SECURITY_ADMIN_PASSWORD"].Value != "" {
		t.Fatalf("masked password field = %+v", byName["GF_SECURITY_ADMIN_PASSWORD"])
	}

	// Falling back to template defaults when vars omit a value.
	rustfs, _ := Get("rustfs")
	info = RenderConnection(rustfs, "rustfs-host", 9000, "", map[string]string{"RUSTFS_SECRET_KEY": "sk-value"}, true)
	if info.ConnectionURL != "http://rustfs-host:9000" {
		t.Fatalf("rustfs URL = %q", info.ConnectionURL)
	}
	byName = connectionFields(info.Fields)
	if byName["RUSTFS_ACCESS_KEY"].Value != "yumme" {
		t.Fatalf("access key field = %+v", byName["RUSTFS_ACCESS_KEY"])
	}
	if byName["RUSTFS_SECRET_KEY"].Value != "sk-value" {
		t.Fatalf("secret key field = %+v", byName["RUSTFS_SECRET_KEY"])
	}
}

func TestBuildDeployConfigAndConnectionGitea(t *testing.T) {
	tmpl, ok := Get("gitea")
	if !ok {
		t.Fatal("gitea template missing")
	}
	built, err := BuildDeployConfig(tmpl, DeployOptions{
		InternalHost:  InternalHost("git-app", "team-a"),
		DefaultDomain: "git-abc123.apps.example.com",
		Overrides: map[string]string{
			"GITEA_ADMIN_USER":  "owner",
			"GITEA_ADMIN_EMAIL": "owner@example.com",
		},
	}, func() (string, error) { return "gitea-generated-secret-24", nil })
	if err != nil {
		t.Fatalf("BuildDeployConfig(gitea) error: %v", err)
	}
	if built.ImageRef != "docker.io/gitea/gitea:1.25.4-rootless" {
		t.Fatalf("gitea ImageRef = %q", built.ImageRef)
	}
	if built.RuntimeInput.Type != runtimeconfig.TypeHTTP || built.RuntimeInput.Port != 3000 || built.RuntimeInput.Probe.Path != "/api/healthz" {
		t.Fatalf("gitea runtime/probe = %s/%d %+v", built.RuntimeInput.Type, built.RuntimeInput.Port, built.RuntimeInput.Probe)
	}
	if len(built.RuntimeInput.Volumes) != 1 || built.RuntimeInput.Volumes[0].MountPath != "/var/lib/gitea" || built.RuntimeInput.Volumes[0].SizeGiB != 5 {
		t.Fatalf("gitea volumes = %+v", built.RuntimeInput.Volumes)
	}
	values := variableValues(built.RuntimeInput.Variables)
	for key, want := range map[string]string{
		"GITEA_ADMIN_USER":                     "owner",
		"GITEA_ADMIN_EMAIL":                    "owner@example.com",
		"GITEA_ADMIN_PASSWORD":                 "gitea-generated-secret-24",
		"GITEA__server__DOMAIN":                "git-abc123.apps.example.com",
		"GITEA__server__ROOT_URL":              "https://git-abc123.apps.example.com/",
		"GITEA__server__DISABLE_SSH":           "true",
		"GITEA__security__INSTALL_LOCK":        "true",
		"GITEA__database__DB_TYPE":             "sqlite3",
		"GITEA__service__DISABLE_REGISTRATION": "true",
	} {
		if values[key] != want {
			t.Fatalf("gitea %s = %q, want %q", key, values[key], want)
		}
	}
	if _, err := BuildDeployConfig(tmpl, DeployOptions{Overrides: map[string]string{"GITEA_APP_INI": "/tmp/app.ini"}}, nil); err == nil {
		t.Fatal("non-editable GITEA_APP_INI override should be rejected")
	}

	hidden := RenderConnection(tmpl, "git-app-default", 3000, "git-abc123.apps.example.com", values, false)
	if hidden.ConnectionURL != "https://git-abc123.apps.example.com" || hidden.SecretsRevealed {
		t.Fatalf("gitea masked connection = %+v", hidden)
	}
	if len(hidden.Fields) != 3 {
		t.Fatalf("gitea connection fields count = %d, want 3: %+v", len(hidden.Fields), hidden.Fields)
	}
	byName := connectionFields(hidden.Fields)
	if byName["GITEA_ADMIN_USER"].Value != "owner" || byName["GITEA_ADMIN_EMAIL"].Value != "owner@example.com" || byName["GITEA_ADMIN_PASSWORD"].Value != "" || !byName["GITEA_ADMIN_PASSWORD"].Sensitive {
		t.Fatalf("gitea masked fields = %+v", byName)
	}

	revealed := RenderConnection(tmpl, "git-app-default", 3000, "git-abc123.apps.example.com", values, true)
	if !revealed.SecretsRevealed || revealed.ConnectionURL != "https://git-abc123.apps.example.com" {
		t.Fatalf("gitea revealed connection = %+v", revealed)
	}
	revealedFields := connectionFields(revealed.Fields)
	if revealedFields["GITEA_ADMIN_PASSWORD"].Value != "gitea-generated-secret-24" {
		t.Fatalf("gitea revealed password = %+v", revealedFields["GITEA_ADMIN_PASSWORD"])
	}
}

func connectionFields(fields []ConnectionField) map[string]ConnectionField {
	out := make(map[string]ConnectionField, len(fields))
	for _, f := range fields {
		out[f.Name] = f
	}
	return out
}

// ============================================================================
// Builtins/BuiltinByID accessors and BackupSpec metadata
// ============================================================================

func TestBuiltinsAndBuiltinByID(t *testing.T) {
	builtins := Builtins()
	if len(builtins) != 10 {
		t.Fatalf("Builtins() = %d templates, want 10", len(builtins))
	}
	// Stable order identical to List("").
	all := List("")
	if !slices.EqualFunc(builtins, all, func(a, b Template) bool { return a.ID == b.ID }) {
		t.Fatalf("Builtins() order diverges from List(\"\"): %v vs %v", ids(builtins), ids(all))
	}

	// Mutating a returned copy must not leak into the registry, including the
	// Backup pointer.
	builtins[0].ID = "mutated"
	builtins[0].Versions[0] = "mutated"
	if builtins[0].Backup != nil {
		builtins[0].Backup.PasswordVar = "mutated"
	}
	fresh := Builtins()
	if fresh[0].ID != allIDs()[0] || fresh[0].Versions[0] == "mutated" {
		t.Fatalf("registry mutated through Builtins copy: %+v", fresh[0])
	}
	if fresh[0].Backup != nil && fresh[0].Backup.PasswordVar == "mutated" {
		t.Fatalf("registry BackupSpec mutated through Builtins copy: %+v", fresh[0].Backup)
	}

	tmpl, ok := BuiltinByID("postgres")
	if !ok || tmpl.ID != "postgres" {
		t.Fatalf("BuiltinByID(postgres) = %+v, %v", tmpl, ok)
	}
	if _, ok := BuiltinByID("no-such-template"); ok {
		t.Fatal("BuiltinByID should report missing templates")
	}
}

func ids(templates []Template) []string {
	out := make([]string, 0, len(templates))
	for _, tmpl := range templates {
		out = append(out, tmpl.ID)
	}
	return out
}

func TestBackupSpecsOnDatabaseTemplates(t *testing.T) {
	want := map[string]BackupSpec{
		"postgres": {
			Engine:      BackupEnginePostgres,
			UsernameVar: "POSTGRES_USER",
			PasswordVar: "POSTGRES_PASSWORD",
			DatabaseVar: "POSTGRES_DB",
			Port:        5432,
		},
		"mysql": {
			Engine:          BackupEngineMySQL,
			UsernameVar:     "MYSQL_USER",
			PasswordVar:     "MYSQL_PASSWORD",
			DatabaseVar:     "MYSQL_DATABASE",
			RootPasswordVar: "MYSQL_ROOT_PASSWORD",
			Port:            3306,
		},
		"redis": {
			Engine:      BackupEngineRedis,
			PasswordVar: "REDIS_PASSWORD",
			Port:        6379,
		},
	}
	for id, expected := range want {
		tmpl, ok := BuiltinByID(id)
		if !ok {
			t.Fatalf("builtin %q missing", id)
		}
		if tmpl.Backup == nil {
			t.Fatalf("builtin %q has no BackupSpec", id)
		}
		if *tmpl.Backup != expected {
			t.Fatalf("builtin %q backup = %+v, want %+v", id, *tmpl.Backup, expected)
		}
	}
	for _, tmpl := range Builtins() {
		if _, isDB := want[tmpl.ID]; !isDB && tmpl.Backup != nil {
			t.Fatalf("non-database builtin %q unexpectedly declares a backup: %+v", tmpl.ID, tmpl.Backup)
		}
	}
}

// ============================================================================
// ValidateTemplate
// ============================================================================

func TestAllBuiltinsPassValidateTemplate(t *testing.T) {
	for _, tmpl := range Builtins() {
		if err := ValidateTemplate(tmpl); err != nil {
			t.Errorf("ValidateTemplate(%s) rejected a built-in: %v", tmpl.ID, err)
		}
	}
}

func TestMySQLLightweightDefaultsAndConfigFile(t *testing.T) {
	mysql, ok := BuiltinByID("mysql")
	if !ok {
		t.Fatal("builtin mysql missing")
	}
	if mysql.DefaultResources.MemoryRequestMiB != 256 || mysql.DefaultResources.MemoryLimitMiB != 512 {
		t.Fatalf("mysql default memory = %d/%d MiB, want 256/512", mysql.DefaultResources.MemoryRequestMiB, mysql.DefaultResources.MemoryLimitMiB)
	}
	built, err := BuildDeployConfig(mysql, DeployOptions{
		InternalHost: InternalHost("db", "s1"),
	}, nil)
	if err != nil {
		t.Fatalf("BuildDeployConfig(mysql): %v", err)
	}
	if len(built.RuntimeInput.Files) != 1 {
		t.Fatalf("mysql files = %+v, want 1 drop-in config file", built.RuntimeInput.Files)
	}
	cfg := built.RuntimeInput.Files[0]
	if cfg.Path != "/etc/mysql/conf.d/yumme.cnf" || cfg.Sensitive {
		t.Fatalf("mysql config file = %+v", cfg)
	}
	for _, want := range []string{
		"[mysqld]",
		"performance_schema = OFF",
		"innodb_buffer_pool_size = 32M",
		"innodb_log_buffer_size = 8M",
		"max_connections = 50",
		"table_open_cache = 200",
	} {
		if !strings.Contains(cfg.Content, want) {
			t.Fatalf("mysql config missing %q:\n%s", want, cfg.Content)
		}
	}
}

func TestTemplateFilesPlaceholdersRoundTripCloneAndValidation(t *testing.T) {
	tmpl := validateBase()
	tmpl.Files = []FileSpec{
		{Path: "/etc/grafana/custom.ini", Content: "domain = {{default_domain}}\nhost = {{host}}:{{port}}\n"},
	}
	built, err := BuildDeployConfig(tmpl, DeployOptions{
		InternalHost:  "gf-default.prod-s1.svc.cluster.local",
		DefaultDomain: "gf-abc123.example.test",
	}, nil)
	if err != nil {
		t.Fatalf("BuildDeployConfig with files: %v", err)
	}
	if got := built.RuntimeInput.Files[0].Content; got != "domain = gf-abc123.example.test\nhost = gf-default.prod-s1.svc.cluster.local:3000\n" {
		t.Fatalf("placeholder substitution mismatch: %q", got)
	}

	raw, err := MarshalSpecJSON(tmpl)
	if err != nil {
		t.Fatalf("MarshalSpecJSON: %v", err)
	}
	decoded, err := UnmarshalSpecJSON(raw)
	if err != nil {
		t.Fatalf("UnmarshalSpecJSON: %v", err)
	}
	if len(decoded.Files) != 1 || decoded.Files[0] != tmpl.Files[0] {
		t.Fatalf("round-trip files = %+v, want %+v", decoded.Files, tmpl.Files)
	}
	// Mutating clone must not affect the source slice.
	cloned := decoded.clone()
	cloned.Files[0].Path = "/tmp/mutated"
	if decoded.Files[0].Path != "/etc/grafana/custom.ini" {
		t.Fatalf("clone did not isolate Files slice: %+v", decoded.Files)
	}

	// Reject forbidden, relative, and volume-overlapping paths.
	for _, badPath := range []string{"/proc/bad.cnf", "relative/my.cnf", "/var/lib/grafana/my.cnf"} {
		bad := validateBase()
		bad.Files = []FileSpec{{Path: badPath, Content: "x=1\n"}}
		if err := ValidateTemplate(bad); err == nil {
			t.Fatalf("ValidateTemplate accepted invalid file path %q", badPath)
		}
	}
}

// validateBase returns a valid, mutable copy of the grafana template used as
// the seed for rejection cases.
func validateBase() Template {
	tmpl, _ := BuiltinByID("grafana")
	return tmpl
}

func TestValidateTemplateRejections(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Template)
	}{
		{"empty id", func(t *Template) { t.ID = "" }},
		{"uppercase id", func(t *Template) { t.ID = "Postgres" }},
		{"id starting with digit", func(t *Template) { t.ID = "1worker" }},
		{"id with trailing hyphen", func(t *Template) { t.ID = "demo-" }},
		{"id with double hyphen", func(t *Template) { t.ID = "de--mo" }},
		{"overlong id", func(t *Template) { t.ID = strings.Repeat("a", 31) }},
		{"blank name", func(t *Template) { t.Name = "   " }},
		{"overlong name", func(t *Template) { t.Name = strings.Repeat("名", 65) }},
		{"invalid category", func(t *Template) { t.Category = "CACHE" }},
		{"empty summary", func(t *Template) { t.Summary = "" }},
		{"overlong summary", func(t *Template) { t.Summary = strings.Repeat("s", 201) }},
		{"overlong description", func(t *Template) { t.Description = strings.Repeat("d", 2001) }},
		{"empty default version", func(t *Template) { t.DefaultVersion = "" }},
		{"invalid default version tag", func(t *Template) {
			t.DefaultVersion = "bad tag"
			t.Versions = append(slices.Clone(t.Versions), "bad tag")
		}},
		{"default version missing from versions", func(t *Template) { t.DefaultVersion = "9.9.9" }},
		{"empty versions", func(t *Template) { t.Versions = []string{} }},
		{"duplicate versions", func(t *Template) { t.Versions = []string{t.DefaultVersion, t.DefaultVersion} }},
		{"invalid version tag", func(t *Template) { t.Versions = []string{t.DefaultVersion, "..bad"} }},
		{"too many versions", func(t *Template) {
			versions := []string{t.DefaultVersion}
			for i := 0; i < 20; i++ {
				versions = append(versions, fmt.Sprintf("extra-tag-%d", i))
			}
			t.Versions = versions
		}},
		{"empty image template", func(t *Template) { t.ImageTemplate = "" }},
		{"overlong image template", func(t *Template) { t.ImageTemplate = "docker.io/library/" + strings.Repeat("a", 241) }},
		{"whitespace in image template", func(t *Template) { t.ImageTemplate = "docker.io/library/grafana :{{version}}" }},
		{"control char in image template", func(t *Template) { t.ImageTemplate = "docker.io/library/\tgrafana:{{version}}" }},
		{"image ref with leading slash", func(t *Template) { t.ImageTemplate = "/{{version}}" }},
		{"image ref with trailing slash", func(t *Template) { t.ImageTemplate = "docker.io/library/grafana:{{version}}/" }},
		{"invalid runtime type", func(t *Template) { t.RuntimeType = "DAEMON" }},
		{"backup with unknown engine", func(t *Template) { t.Backup = &BackupSpec{Engine: "MONGO", Port: 27017} }},
		{"backup with out-of-range port", func(t *Template) { t.Backup = &BackupSpec{Engine: BackupEnginePostgres, Port: 70000} }},
		{"backup with negative port", func(t *Template) { t.Backup = &BackupSpec{Engine: BackupEngineRedis, Port: -1} }},
		{"backup referencing unknown variable", func(t *Template) {
			t.Backup = &BackupSpec{Engine: BackupEngineRedis, PasswordVar: "NO_SUCH_VAR", Port: 6379}
		}},
		// Structural invariant: undeployable defaults must be rejected.
		{"http template without port", func(t *Template) { t.Port = 0 }},
		{"missing default resources", func(t *Template) { t.DefaultResources = runtimeconfig.Resources{} }},
		{"volume with zero default size", func(t *Template) {
			t.Volumes = []VolumeSpec{{Name: "data", MountPath: "/data", DefaultSizeGiB: 0}}
		}},
		{"duplicate variable names", func(t *Template) { t.Variables = append(t.Variables, t.Variables[0]) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := validateBase()
			tc.mutate(&tmpl)
			if err := ValidateTemplate(tmpl); err == nil {
				t.Fatalf("ValidateTemplate accepted invalid template: %s", tc.name)
			}
		})
	}
}

// ============================================================================
// Declarative spec JSON codec
// ============================================================================

// TestSpecJSONRoundTripAllBuiltins verifies the codec round-trips every
// built-in template byte-stably and produces identical deploy output.
func TestSpecJSONRoundTripAllBuiltins(t *testing.T) {
	fixedSecret := func() (string, error) { return "fixed-secret", nil }
	opts := func() DeployOptions {
		return DeployOptions{
			InternalHost:  "app-default.prod-default.svc.cluster.local",
			DefaultDomain: "app-demo.example.test",
		}
	}
	for _, tmpl := range Builtins() {
		t.Run(tmpl.ID, func(t *testing.T) {
			data, err := MarshalSpecJSON(tmpl)
			if err != nil {
				t.Fatalf("MarshalSpecJSON(%s) error: %v", tmpl.ID, err)
			}
			decoded, err := UnmarshalSpecJSON(data)
			if err != nil {
				t.Fatalf("UnmarshalSpecJSON(%s) error: %v", tmpl.ID, err)
			}
			reencoded, err := MarshalSpecJSON(decoded)
			if err != nil {
				t.Fatalf("re-marshal(%s) error: %v", tmpl.ID, err)
			}
			if !bytes.Equal(data, reencoded) {
				t.Fatalf("spec round-trip is not byte-stable for %s:\n%s\n%s", tmpl.ID, data, reencoded)
			}
			// Decoded templates must deploy identically to the originals
			// (deterministic secretGen keeps auto-generated variables stable).
			originalBuilt, err := BuildDeployConfig(tmpl, opts(), fixedSecret)
			if err != nil {
				t.Fatalf("BuildDeployConfig(original %s) error: %v", tmpl.ID, err)
			}
			decodedBuilt, err := BuildDeployConfig(decoded, opts(), fixedSecret)
			if err != nil {
				t.Fatalf("BuildDeployConfig(decoded %s) error: %v", tmpl.ID, err)
			}
			if !reflect.DeepEqual(originalBuilt, decodedBuilt) {
				t.Fatalf("decoded %s deploys differently:\n%+v\n%+v", tmpl.ID, originalBuilt, decodedBuilt)
			}
		})
	}
}

func TestUnmarshalSpecJSONRejections(t *testing.T) {
	if _, err := UnmarshalSpecJSON([]byte(`{"id": `)); err == nil {
		t.Fatal("malformed JSON should be rejected cleanly")
	}
	if _, err := UnmarshalSpecJSON([]byte(`null`)); err == nil {
		t.Fatal("null spec should be rejected")
	}
	// A structurally complete spec with a bad slug must be rejected by the
	// validator even though it is valid JSON.
	badSlug := `{
		"id": "Bad_ID",
		"name": "Demo",
		"category": "APP",
		"summary": "demo",
		"defaultVersion": "1.0.0",
		"versions": ["1.0.0"],
		"imageTemplate": "docker.io/library/demo:{{version}}",
		"runtimeType": "WORKER",
		"defaultResources": {"cpuRequestMilli": 100, "cpuLimitMilli": 500, "memoryRequestMiB": 128, "memoryLimitMiB": 512}
	}`
	if _, err := UnmarshalSpecJSON([]byte(badSlug)); err == nil {
		t.Fatal("spec with invalid slug should be rejected")
	}
}

func TestUnmarshalSpecJSONMinimalWorkerSpec(t *testing.T) {
	minimal := `{
		"id": "demo-worker",
		"name": "Demo Worker",
		"category": "APP",
		"summary": "后台任务示例",
		"defaultVersion": "1.0.0",
		"versions": ["1.0.0"],
		"imageTemplate": "docker.io/library/demo:{{version}}",
		"runtimeType": "WORKER",
		"defaultResources": {"cpuRequestMilli": 100, "cpuLimitMilli": 500, "memoryRequestMiB": 128, "memoryLimitMiB": 512}
	}`
	tmpl, err := UnmarshalSpecJSON([]byte(minimal))
	if err != nil {
		t.Fatalf("minimal worker spec rejected: %v", err)
	}
	if tmpl.ID != "demo-worker" || tmpl.Backup != nil || tmpl.Volumes != nil || tmpl.Variables != nil {
		t.Fatalf("unexpected decoded template: %+v", tmpl)
	}
	// Unknown fields are tolerated so new optional spec fields stay compatible.
	withExtra := strings.Replace(minimal, `"id": "demo-worker",`, `"id": "demo-worker", "futureField": {"a": 1},`, 1)
	if _, err := UnmarshalSpecJSON([]byte(withExtra)); err != nil {
		t.Fatalf("unknown fields should be tolerated: %v", err)
	}
}

// TestMarshalSpecJSONCamelCaseKeys pins the declarative wire format: camelCase
// keys, backup object, and omission of unset optional fields.
func TestMarshalSpecJSONCamelCaseKeys(t *testing.T) {
	tmpl, _ := BuiltinByID("postgres")
	data, err := MarshalSpecJSON(tmpl)
	if err != nil {
		t.Fatalf("MarshalSpecJSON error: %v", err)
	}
	for _, key := range []string{
		`"id"`, `"defaultVersion"`, `"imageTemplate"`, `"runtimeType"`,
		`"defaultResources"`, `"defaultSizeGiB"`, `"defaultValue"`, `"autoGenerate"`,
		`"backup"`, `"usernameVar"`, `"passwordVar"`, `"databaseVar"`,
	} {
		if !bytes.Contains(data, []byte(key)) {
			t.Fatalf("spec JSON missing key %s: %s", key, data)
		}
	}
	if bytes.Contains(data, []byte(`"resource_note"`)) || bytes.Contains(data, []byte(`"default_version"`)) {
		t.Fatalf("spec JSON contains snake_case keys: %s", data)
	}
}
