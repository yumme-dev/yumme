package runtimeconfig

import (
	"slices"
	"strings"
	"testing"
)

func httpBase() Input {
	return Input{Type: TypeHTTP, Port: 8080, Probe: Probe{Path: "/health", PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 3}, Resources: Resources{CPURequestMilli: 100, CPULimitMilli: 500, MemoryRequestMiB: 128, MemoryLimitMiB: 512}}
}

func tcpBase() Input {
	return Input{Type: TypeTCP, Port: 5432, Resources: Resources{CPURequestMilli: 100, CPULimitMilli: 500, MemoryRequestMiB: 128, MemoryLimitMiB: 512}}
}

func workerBase() Input {
	return Input{Type: TypeWorker, Resources: Resources{CPURequestMilli: 100, CPULimitMilli: 500, MemoryRequestMiB: 128, MemoryLimitMiB: 512}}
}

func mustOK(t *testing.T, in Input) Input {
	t.Helper()
	out, err := Validate(in)
	if err != nil {
		t.Fatalf("Validate(%+v) unexpected error: %v", in, err)
	}
	return out
}

func mustFail(t *testing.T, in Input) {
	t.Helper()
	if _, err := Validate(in); err == nil {
		t.Fatalf("Validate(%+v) expected error, got nil", in)
	}
}

func TestValidateHTTPAcceptsBase(t *testing.T) {
	out := mustOK(t, httpBase())
	if out.Type != TypeHTTP || out.Port != 8080 {
		t.Fatalf("unexpected output: %+v", out)
	}
}

func TestValidateRejectsUnknownType(t *testing.T) {
	in := httpBase()
	in.Type = "GRPC"
	mustFail(t, in)
	in.Type = ""
	mustFail(t, in)
	in.Type = "tcp"
	mustFail(t, in)
}

func TestValidateHTTPPortRange(t *testing.T) {
	for _, port := range []int32{0, -1, 65536, 70000} {
		in := httpBase()
		in.Port = port
		mustFail(t, in)
	}
	for _, port := range []int32{1, 8080, 65535} {
		in := httpBase()
		in.Port = port
		mustOK(t, in)
	}
}

func TestValidateHTTPRequiresAbsolutePath(t *testing.T) {
	for _, p := range []string{"", "health", "http://x/y", "/a?b=c", "/a#f", "/a\n"} {
		in := httpBase()
		in.Probe.Path = p
		mustFail(t, in)
	}
	in := httpBase()
	in.Probe.Path = "/api/health"
	mustOK(t, in)
}

func TestValidateHTTPProbeTimingRanges(t *testing.T) {
	cases := []Probe{
		{Path: "/health", InitialDelaySeconds: -1, PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 3},
		{Path: "/health", InitialDelaySeconds: 601, PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 3},
		{Path: "/health", PeriodSeconds: 0, TimeoutSeconds: 2, FailureThreshold: 3},
		{Path: "/health", PeriodSeconds: 301, TimeoutSeconds: 2, FailureThreshold: 3},
		{Path: "/health", PeriodSeconds: 10, TimeoutSeconds: 0, FailureThreshold: 3},
		{Path: "/health", PeriodSeconds: 10, TimeoutSeconds: 31, FailureThreshold: 3},
		{Path: "/health", PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 0},
		{Path: "/health", PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 31},
	}
	for _, probe := range cases {
		in := httpBase()
		in.Probe = probe
		mustFail(t, in)
	}
	in := httpBase()
	in.Probe = Probe{Path: "/health", InitialDelaySeconds: 600, PeriodSeconds: 300, TimeoutSeconds: 30, FailureThreshold: 30}
	mustOK(t, in)
}

func TestValidateTCPAcceptsAndNormalizesProbeDefaults(t *testing.T) {
	out := mustOK(t, tcpBase())
	if out.Probe.PeriodSeconds != 10 || out.Probe.TimeoutSeconds != 2 || out.Probe.FailureThreshold != 3 {
		t.Fatalf("TCP probe defaults not normalized: %+v", out.Probe)
	}
	if out.Probe.Path != "" {
		t.Fatalf("TCP probe path should stay empty: %+v", out.Probe)
	}

	// InitialDelaySeconds is preserved while the other timings normalize.
	in := tcpBase()
	in.Probe = Probe{InitialDelaySeconds: 20}
	out = mustOK(t, in)
	if out.Probe.InitialDelaySeconds != 20 || out.Probe.PeriodSeconds != 10 || out.Probe.TimeoutSeconds != 2 || out.Probe.FailureThreshold != 3 {
		t.Fatalf("unexpected normalized probe: %+v", out.Probe)
	}

	// Fully specified timings must be kept as supplied.
	in = tcpBase()
	in.Probe = Probe{InitialDelaySeconds: 15, PeriodSeconds: 30, TimeoutSeconds: 5, FailureThreshold: 6}
	out = mustOK(t, in)
	if out.Probe.PeriodSeconds != 30 || out.Probe.TimeoutSeconds != 5 || out.Probe.FailureThreshold != 6 {
		t.Fatalf("explicit TCP probe timings were altered: %+v", out.Probe)
	}
}

func TestValidateTCPPortRange(t *testing.T) {
	for _, port := range []int32{0, -1, 65536} {
		in := tcpBase()
		in.Port = port
		mustFail(t, in)
	}
}

func TestValidateTCPRejectsDomains(t *testing.T) {
	in := tcpBase()
	in.Domains = []string{"db.example.com"}
	mustFail(t, in)
}

func TestValidateTCPRejectsProbePath(t *testing.T) {
	in := tcpBase()
	in.Probe = Probe{Path: "/health", PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 3}
	mustFail(t, in)
}

func TestValidateTCPProbeTimingRanges(t *testing.T) {
	in := tcpBase()
	in.Probe = Probe{PeriodSeconds: 301, TimeoutSeconds: 2, FailureThreshold: 3}
	mustFail(t, in)
	in = tcpBase()
	in.Probe = Probe{InitialDelaySeconds: 601}
	mustFail(t, in)
}

func TestValidateWorkerRejectsNetworking(t *testing.T) {
	in := workerBase()
	in.Port = 8080
	mustFail(t, in)
	in = workerBase()
	in.Probe = Probe{Path: "/health", PeriodSeconds: 10, TimeoutSeconds: 2, FailureThreshold: 3}
	mustFail(t, in)
	in = workerBase()
	in.Domains = []string{"a.example.com"}
	mustFail(t, in)
	in = workerBase()
	in.ExtraPorts = []ExtraPort{{Name: "metrics", Port: 9090}}
	mustFail(t, in)
}

func TestValidateWorkerAcceptsBare(t *testing.T) {
	out := mustOK(t, workerBase())
	if out.Port != 0 || out.Probe.Path != "" || len(out.Domains) != 0 || len(out.ExtraPorts) != 0 {
		t.Fatalf("unexpected worker output: %+v", out)
	}
}

func TestValidateExtraPortsOnHTTP(t *testing.T) {
	in := httpBase()
	in.ExtraPorts = []ExtraPort{{Name: "metrics", Port: 9090}}
	out := mustOK(t, in)
	if len(out.ExtraPorts) != 1 || out.ExtraPorts[0].Name != "metrics" || out.ExtraPorts[0].Port != 9090 {
		t.Fatalf("extra ports not preserved: %+v", out.ExtraPorts)
	}
}

func TestValidateExtraPortsMaxEight(t *testing.T) {
	in := httpBase()
	for i := 0; i < 8; i++ {
		in.ExtraPorts = append(in.ExtraPorts, ExtraPort{Name: string(rune('a' + i)), Port: int32(10000 + i)})
	}
	mustOK(t, in)
	in.ExtraPorts = append(in.ExtraPorts, ExtraPort{Name: "z", Port: 10008})
	mustFail(t, in)
}

func TestValidateExtraPortNameRules(t *testing.T) {
	valid := []string{"a", "metrics", "admin-1", "x9", "console"}
	for _, name := range valid {
		in := tcpBase()
		in.ExtraPorts = []ExtraPort{{Name: name, Port: 8080}}
		mustOK(t, in)
	}
	invalid := []string{"", "9abc", "-abc", "ABC", "with space", "a_b", "http", "tcp", "trailing-", "sixteen-char-name-x"}
	for _, name := range invalid {
		in := tcpBase()
		in.ExtraPorts = []ExtraPort{{Name: name, Port: 8080}}
		mustFail(t, in)
	}
}

func TestValidateExtraPortNumberRules(t *testing.T) {
	for _, port := range []int32{0, -1, 65536} {
		in := tcpBase()
		in.ExtraPorts = []ExtraPort{{Name: "admin", Port: port}}
		mustFail(t, in)
	}
	// Equal to the primary container port is rejected.
	in := tcpBase()
	in.ExtraPorts = []ExtraPort{{Name: "admin", Port: 5432}}
	mustFail(t, in)
	// Duplicate port numbers are rejected.
	in = tcpBase()
	in.ExtraPorts = []ExtraPort{{Name: "admin", Port: 8080}, {Name: "metrics", Port: 8080}}
	mustFail(t, in)
	// Duplicate names are rejected.
	in = tcpBase()
	in.ExtraPorts = []ExtraPort{{Name: "admin", Port: 8080}, {Name: "admin", Port: 8081}}
	mustFail(t, in)
}

func TestValidateKeepsExistingChecksForHTTP(t *testing.T) {
	// Resource bounds still enforced for TCP.
	in := tcpBase()
	in.Resources = Resources{CPURequestMilli: 10, CPULimitMilli: 16000, MemoryRequestMiB: 32, MemoryLimitMiB: 32768}
	mustOK(t, in)
	in.Resources = Resources{CPURequestMilli: 5, CPULimitMilli: 500, MemoryRequestMiB: 128, MemoryLimitMiB: 512}
	mustFail(t, in)

	// Negative revision rejected regardless of type.
	in = tcpBase()
	in.ExpectedRevision = -1
	mustFail(t, in)
}

func TestDefaultInputReplicas(t *testing.T) {
	if got := DefaultInput().Replicas; got != DefaultReplicas {
		t.Fatalf("DefaultInput().Replicas = %d, want %d", got, DefaultReplicas)
	}
}

func TestEffectiveReplicasNormalizesZero(t *testing.T) {
	if got := EffectiveReplicas(0); got != DefaultReplicas {
		t.Fatalf("EffectiveReplicas(0) = %d, want %d", got, DefaultReplicas)
	}
	for _, n := range []int32{1, 2, 16, -1, 17} {
		if got := EffectiveReplicas(n); got != n {
			t.Fatalf("EffectiveReplicas(%d) = %d, want %d", n, got, n)
		}
	}
}

func TestValidateReplicasOmittedNormalizesToOne(t *testing.T) {
	for _, base := range []func() Input{httpBase, tcpBase, workerBase} {
		in := base()
		out := mustOK(t, in)
		if out.Replicas != DefaultReplicas {
			t.Fatalf("omitted replicas normalized to %d, want %d: %+v", out.Replicas, DefaultReplicas, out)
		}
	}
}

func TestValidateReplicasRangeAccepted(t *testing.T) {
	for replicas := int32(1); replicas <= MaxReplicas; replicas++ {
		for _, base := range []func() Input{httpBase, tcpBase, workerBase} {
			in := base()
			in.Replicas = replicas
			out := mustOK(t, in)
			if out.Replicas != replicas {
				t.Fatalf("replicas %d not preserved: %+v", replicas, out)
			}
		}
	}
}

func TestValidateReplicasRangeRejected(t *testing.T) {
	for _, replicas := range []int32{-1, 0 - 1, 17, 100} {
		for _, base := range []func() Input{httpBase, tcpBase, workerBase} {
			in := base()
			in.Replicas = replicas
			_, err := Validate(in)
			if err == nil || err.Error() != "副本数必须为1～16" {
				t.Fatalf("Validate(replicas=%d) error = %v, want 副本数必须为1～16", replicas, err)
			}
		}
	}
}

func TestValidateVolumesRequireSingleReplica(t *testing.T) {
	withVolume := func(in Input) Input {
		in.Volumes = []Volume{{Name: "data", MountPath: "/data", SizeGiB: 1}}
		return in
	}

	// One replica with a volume is accepted.
	in := withVolume(httpBase())
	in.Replicas = 1
	mustOK(t, in)

	// More than one replica with a volume fails closed with the RWO message.
	for replicas := int32(2); replicas <= MaxReplicas; replicas++ {
		in = withVolume(httpBase())
		in.Replicas = replicas
		_, err := Validate(in)
		if err == nil || err.Error() != "挂载持久卷的应用暂仅支持 1 副本，避免 RWO 卷多节点挂载冲突" {
			t.Fatalf("Validate(replicas=%d, volumes) error = %v, want RWO single-replica message", replicas, err)
		}
	}

	// The invariant also holds for TCP and WORKER runtimes.
	for _, base := range []func() Input{tcpBase, workerBase} {
		in = withVolume(base())
		in.Replicas = 2
		mustFail(t, in)
	}
}

func TestValidateProbeOverridesAndResolveProbes(t *testing.T) {
	// Default HTTP view without overrides keeps startup failureThreshold=30.
	base := httpBase()
	mustOK(t, base)
	r, l, s := ResolveProbes(View{Type: TypeHTTP, Probe: base.Probe})
	if r == nil || l == nil || s == nil {
		t.Fatalf("expected all three probes resolved: r=%+v l=%+v s=%+v", r, l, s)
	}
	if r.Path != "/health" || r.FailureThreshold != 3 || l.FailureThreshold != 3 || s.FailureThreshold != 30 {
		t.Fatalf("unexpected default resolved probes: r=%+v l=%+v s=%+v", r, l, s)
	}

	// Custom per-probe overrides and disabling startup probe.
	custom := httpBase()
	custom.Probe.Readiness = &ProbeOverride{Path: "/readyz", PeriodSeconds: 5, TimeoutSeconds: 1, FailureThreshold: 2}
	custom.Probe.Liveness = &ProbeOverride{Path: "/livez", InitialDelaySeconds: 15}
	custom.Probe.Startup = &ProbeOverride{Disabled: true}
	out := mustOK(t, custom)
	r, l, s = ResolveProbes(View{Type: TypeHTTP, Probe: out.Probe})
	if r == nil || r.Path != "/readyz" || r.PeriodSeconds != 5 || r.TimeoutSeconds != 1 || r.FailureThreshold != 2 {
		t.Fatalf("unexpected readiness override: %+v", r)
	}
	if l == nil || l.Path != "/livez" || l.InitialDelaySeconds != 15 || l.PeriodSeconds != 10 {
		t.Fatalf("unexpected liveness override: %+v", l)
	}
	if s != nil {
		t.Fatalf("disabled startup probe must resolve to nil: %+v", s)
	}

	// Disabled override allows empty path and zero timings.
	disabled := httpBase()
	disabled.Probe.Liveness = &ProbeOverride{Disabled: true}
	mustOK(t, disabled)

	// Invalid HTTP override path or out-of-range timing fails validation.
	for _, ov := range []*ProbeOverride{
		{Path: "relative"},
		{Path: "/ok?a=1"},
		{PeriodSeconds: 301},
		{TimeoutSeconds: 31},
		{FailureThreshold: 31},
		{InitialDelaySeconds: 601},
	} {
		bad := httpBase()
		bad.Probe.Readiness = ov
		mustFail(t, bad)
	}

	// TCP allows timing overrides and disabling, rejects HTTP path.
	tcpOK := tcpBase()
	tcpOK.Probe.Startup = &ProbeOverride{FailureThreshold: 20}
	tcpOK.Probe.Liveness = &ProbeOverride{Disabled: true}
	tcpOut := mustOK(t, tcpOK)
	r, l, s = ResolveProbes(View{Type: TypeTCP, Probe: tcpOut.Probe})
	if r == nil || l != nil || s == nil || s.FailureThreshold != 20 {
		t.Fatalf("unexpected TCP resolved probes: r=%+v l=%+v s=%+v", r, l, s)
	}
	tcpBad := tcpBase()
	tcpBad.Probe.Readiness = &ProbeOverride{Path: "/ready"}
	mustFail(t, tcpBad)

	// WORKER rejects any probe override and resolves to (nil, nil, nil).
	wBad := workerBase()
	wBad.Probe.Readiness = &ProbeOverride{Disabled: true}
	mustFail(t, wBad)
	if wr, wl, ws := ResolveProbes(View{Type: TypeWorker}); wr != nil || wl != nil || ws != nil {
		t.Fatalf("worker must resolve no probes: r=%+v l=%+v s=%+v", wr, wl, ws)
	}
}

func cronBase() Input {
	in := workerBase()
	in.Type = TypeCronJob
	in.Cron = &CronSchedule{Schedule: "*/5 * * * *"}
	return in
}

func hookBase() *PreDeployHook {
	return &PreDeployHook{Command: []string{"/app/migrate"}, Args: []string{"--up"}, TimeoutSeconds: 120}
}

func TestValidateCronJobAcceptsBaseAndNormalizes(t *testing.T) {
	out := mustOK(t, cronBase())
	if out.Replicas != 1 || out.Cron.ConcurrencyPolicy != "Forbid" {
		t.Fatalf("cron normalization failed: %+v", out)
	}
	in := cronBase()
	in.Replicas = 1
	in.Cron.ConcurrencyPolicy = "Replace"
	in.Cron.TimeZone = "Asia/Shanghai"
	in.Cron.ActiveDeadlineSeconds = 600
	in.Cron.StartingDeadlineSeconds = 30
	in.Cron.SuccessfulJobsHistoryLimit = 5
	in.Cron.FailedJobsHistoryLimit = 20
	out = mustOK(t, in)
	if out.Cron.ConcurrencyPolicy != "Replace" || out.Cron.TimeZone != "Asia/Shanghai" || out.Cron.FailedJobsHistoryLimit != 20 {
		t.Fatalf("cron fields lost: %+v", out.Cron)
	}
}

func TestValidateCronJobRejectsServiceSurface(t *testing.T) {
	for _, mutate := range []func(*Input){
		func(in *Input) { in.Port = 8080 },
		func(in *Input) { in.Probe.Path = "/health" },
		func(in *Input) { in.Probe.Readiness = &ProbeOverride{Disabled: true} },
		func(in *Input) { in.Probe.Liveness = &ProbeOverride{Disabled: true} },
		func(in *Input) { in.Probe.Startup = &ProbeOverride{Disabled: true} },
		func(in *Input) { in.Domains = []string{"cron.example.com"} },
		func(in *Input) { in.ExtraPorts = []ExtraPort{{Name: "admin", Port: 8081}} },
		func(in *Input) { in.PreDeployHook = hookBase() },
		func(in *Input) { in.Replicas = 2 },
		func(in *Input) { in.Replicas = -1 },
		func(in *Input) { in.Cron = nil },
	} {
		in := cronBase()
		mutate(&in)
		mustFail(t, in)
	}
}

func TestValidateCronJobScheduleAndLimits(t *testing.T) {
	for _, cron := range []CronSchedule{
		{Schedule: "61 * * * *"},
		{Schedule: "* * *"},
		{Schedule: ""},
		{Schedule: "*/5 * * * *", TimeZone: "Local"},
		{Schedule: "*/5 * * * *", TimeZone: "Asia/Shanghai "},
		{Schedule: "*/5 * * * *", TimeZone: strings.Repeat("a", 65)},
		{Schedule: "*/5 * * * *", TimeZone: "Mars/Olympus"},
		{Schedule: "*/5 * * * *", ConcurrencyPolicy: "Always"},
		{Schedule: "*/5 * * * *", ActiveDeadlineSeconds: 9},
		{Schedule: "*/5 * * * *", ActiveDeadlineSeconds: 86401},
		{Schedule: "*/5 * * * *", StartingDeadlineSeconds: 5},
		{Schedule: "*/5 * * * *", StartingDeadlineSeconds: 100000},
		{Schedule: "*/5 * * * *", SuccessfulJobsHistoryLimit: 21},
		{Schedule: "*/5 * * * *", FailedJobsHistoryLimit: -1},
	} {
		in := cronBase()
		in.Cron = &cron
		mustFail(t, in)
	}
	// Boundary values stay accepted.
	for _, cron := range []CronSchedule{
		{Schedule: "0 0 1 1 0", ActiveDeadlineSeconds: 10, StartingDeadlineSeconds: 86400},
		{Schedule: "*/5 * * * *", SuccessfulJobsHistoryLimit: 20, FailedJobsHistoryLimit: 0},
		{Schedule: "*/5 * * * *", TimeZone: "UTC"},
	} {
		in := cronBase()
		in.Cron = &cron
		mustOK(t, in)
	}
}

func TestValidateOtherTypesRejectCron(t *testing.T) {
	for _, in := range []Input{httpBase(), tcpBase(), workerBase()} {
		in.Cron = &CronSchedule{Schedule: "*/5 * * * *"}
		mustFail(t, in)
	}
}

// rep129Args builds 129 arguments to exceed the hook argument-count limit.
func rep129Args() []string {
	args := make([]string, 129)
	for i := range args {
		args[i] = "a"
	}
	return args
}

func TestValidatePreDeployHook(t *testing.T) {
	// Valid on worker with normalization of the omitted timeout.
	in := workerBase()
	in.PreDeployHook = hookBase()
	out := mustOK(t, in)
	if out.PreDeployHook.TimeoutSeconds != 120 {
		t.Fatalf("hook timeout lost: %+v", out.PreDeployHook)
	}
	in.PreDeployHook = &PreDeployHook{Command: []string{"/app/migrate"}}
	out = mustOK(t, in)
	if out.PreDeployHook.TimeoutSeconds != 300 {
		t.Fatalf("hook timeout default: %+v", out.PreDeployHook)
	}
	in.PreDeployHook = &PreDeployHook{Command: []string{"/app/migrate"}, WorkingDir: "/work"}
	mustOK(t, in)

	// Also valid on HTTP and TCP.
	h := httpBase()
	h.PreDeployHook = hookBase()
	mustOK(t, h)
	tc := tcpBase()
	tc.PreDeployHook = hookBase()
	mustOK(t, tc)

	// Invalid shapes.
	for _, hook := range []PreDeployHook{
		{Command: nil},
		{Command: []string{}},
		{Command: []string{"  "}},
		{Command: []string{"/bin/sh", "x"}, Args: rep129Args()},
		{Command: []string{"\x00cmd"}},
		{Command: []string{"cmd"}, Args: []string{"\x00"}},
		{Command: []string{strings.Repeat("a", 8193)}},
		{Command: []string{string([]byte{0xff, 0xfe})}},
		{Command: []string{"/app/migrate"}, TimeoutSeconds: 9},
		{Command: []string{"/app/migrate"}, TimeoutSeconds: 1801},
		{Command: []string{"/app/migrate"}, TimeoutSeconds: -5},
		{Command: []string{"/app/migrate"}, WorkingDir: "relative/dir"},
		{Command: []string{"/app/migrate"}, WorkingDir: "/work/../etc"},
		{Command: []string{"/app/migrate"}, WorkingDir: "/work/\x00"},
		{Command: []string{"/app/migrate"}, WorkingDir: "/work\n"},
		{Command: []string{"/app/migrate"}, WorkingDir: "/" + strings.Repeat("a", 512)},
	} {
		in := workerBase()
		in.PreDeployHook = &hook
		mustFail(t, in)
	}
}

// TestValidatePreDeployHookAppliesToHTTPAndTCP guards the Round-1 review
// regression: hook validation and normalization must run for HTTP and TCP,
// not only WORKER.
func TestValidatePreDeployHookAppliesToHTTPAndTCP(t *testing.T) {
	bases := map[string]func() Input{"http": httpBase, "tcp": tcpBase, "worker": workerBase}
	for name, base := range bases {
		for _, hook := range []PreDeployHook{
			{Command: []string{}},
			{Command: []string{"  "}},
			{Command: []string{"cmd"}, Args: rep129Args()},
			{Command: []string{"cmd"}, TimeoutSeconds: 9},
			{Command: []string{"cmd"}, WorkingDir: "relative"},
		} {
			in := base()
			in.PreDeployHook = &hook
			if _, err := Validate(in); err == nil {
				t.Fatalf("%s must reject invalid hook %+v", name, hook)
			}
		}
		// Omitted timeout normalizes to 300 on every non-cron type.
		in := base()
		in.PreDeployHook = &PreDeployHook{Command: []string{"/app/migrate"}}
		out, err := Validate(in)
		if err != nil {
			t.Fatalf("%s valid hook rejected: %v", name, err)
		}
		if out.PreDeployHook == nil || out.PreDeployHook.TimeoutSeconds != 300 {
			t.Fatalf("%s hook timeout must normalize to 300: %+v", name, out.PreDeployHook)
		}
	}
}

// TestValidateDoesNotMutateCallerPointers proves normalization works on
// private copies: the caller's PreDeployHook and Cron structs keep their
// original values after Validate.
func TestValidateDoesNotMutateCallerPointers(t *testing.T) {
	hook := &PreDeployHook{Command: []string{"/app/migrate"}, Args: []string{"--fast"}}
	hookCommandCopy := slices.Clone(hook.Command)
	hookArgsCopy := slices.Clone(hook.Args)
	hookIn := workerBase()
	hookIn.PreDeployHook = hook
	workerOut, err := Validate(hookIn)
	if err != nil {
		t.Fatal(err)
	}
	if hook.TimeoutSeconds != 0 {
		t.Fatalf("caller hook mutated: TimeoutSeconds=%d", hook.TimeoutSeconds)
	}
	if !slices.Equal(hook.Command, hookCommandCopy) || !slices.Equal(hook.Args, hookArgsCopy) {
		t.Fatalf("caller hook command/args mutated: %v %v", hook.Command, hook.Args)
	}

	cron := &CronSchedule{Schedule: "*/5 * * * *"}
	cronIn := cronBase()
	cronIn.Cron = cron
	out, err := Validate(cronIn)
	if err != nil {
		t.Fatal(err)
	}
	if cron.ConcurrencyPolicy != "" {
		t.Fatalf("caller cron mutated: ConcurrencyPolicy=%q", cron.ConcurrencyPolicy)
	}
	if out.Cron == nil || out.Cron.ConcurrencyPolicy != "Forbid" {
		t.Fatalf("returned cron must carry normalized policy: %+v", out.Cron)
	}
	// The returned slices are copies too: mutating them must not touch the
	// caller's backing arrays.
	workerOut.PreDeployHook.Command[0] = "/tampered"
	workerOut.PreDeployHook.Args[0] = "--tampered"
	if hook.Command[0] != "/app/migrate" || hook.Args[0] != "--fast" {
		t.Fatalf("returned hook aliases the caller's slices: %v %v", hook.Command, hook.Args)
	}
}
