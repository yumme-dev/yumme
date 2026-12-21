package catalog

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

func allIDs() []string {
	return []string{"postgres", "redis", "mysql", "kafka", "pulsar", "rustfs", "grafana", "victoriametrics", "victorialogs"}
}

func categoryCounts() map[string]int {
	return map[string]int{
		CategoryDatabase: 3, // postgres, redis, mysql
		CategoryMQ:       2, // kafka, pulsar
		CategoryStorage:  1, // rustfs
		CategoryApp:      3, // grafana, victoriametrics, victorialogs
	}
}

func TestRegistryCompleteness(t *testing.T) {
	list := List("")
	if len(list) != 9 {
		t.Fatalf("expected 9 built-in templates, got %d", len(list))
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
	if got := len(List("")); got != 9 {
		t.Fatalf("List(\"\") = %d templates, want 9", got)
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
	built, err = BuildDeployConfig(mysql, DeployOptions{MemoryLimitMiB: 384}, nil)
	if err != nil {
		t.Fatalf("mysql memory limit error: %v", err)
	}
	if built.RuntimeInput.Resources.MemoryLimitMiB != 384 || built.RuntimeInput.Resources.MemoryRequestMiB != 384 {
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

func connectionFields(fields []ConnectionField) map[string]ConnectionField {
	out := make(map[string]ConnectionField, len(fields))
	for _, f := range fields {
		out[f.Name] = f
	}
	return out
}
