package workergateway

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	configdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/infra/workerexec"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"github.com/yumme-dev/yumme/internal/transport/workerclient"
)

type budgetMaterializer struct{}

func (budgetMaterializer) MaterializeDeployment(context.Context, enrollment.Identity, *x509.Certificate, deployment.Dispatch) (*platformv1.WorkerRegistryCredential, error) {
	return &platformv1.WorkerRegistryCredential{
		Origin:   "https://registry.example.com",
		Username: "robot",
		Password: []byte("token-material"),
	}, nil
}

type budgetExecutor struct {
	received chan *platformv1.WorkerDeploymentCommand
	onDeploy func(*platformv1.WorkerDeploymentCommand, workerexec.Emitter) error
}

func (*budgetExecutor) Build(context.Context, *platformv1.WorkerBuildCommand, bool, workerexec.Emitter) error {
	return nil
}
func (e *budgetExecutor) Deploy(_ context.Context, cmd *platformv1.WorkerDeploymentCommand, _ bool, out workerexec.Emitter) error {
	if e.received != nil {
		e.received <- cmd
	}
	if e.onDeploy != nil {
		return e.onDeploy(cmd, out)
	}
	return nil
}

type toggleableLogStore struct {
	victoria.LogStore
	failErr atomic.Pointer[error]
	calls   atomic.Int64
}

func (s *toggleableLogStore) setError(err error) {
	if err == nil {
		s.failErr.Store(nil)
		return
	}
	s.failErr.Store(&err)
}

func (s *toggleableLogStore) WriteEvent(ctx context.Context, entries ...victoria.EventEntry) error {
	s.calls.Add(1)
	if p := s.failErr.Load(); p != nil {
		return *p
	}
	return s.LogStore.WriteEvent(ctx, entries...)
}

type persistedJournal struct {
	Entries []struct {
		Channel     string
		ExecutionID string
		Seq         int64
	}
	Executions map[string]struct {
		Done bool
	}
}

func readPersistedJournal(t *testing.T, dir string) persistedJournal {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "journal.json"))
	if err != nil {
		t.Fatalf("read journal.json: %v", err)
	}
	var out persistedJournal
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal journal.json: %v", err)
	}
	return out
}

type oversizeInterceptBackend struct {
	*deployment.Service
	inflateNext atomic.Bool
	inflate     func(deployment.Dispatch) deployment.Dispatch
}

func (b *oversizeInterceptBackend) ClaimPending(ctx context.Context, worker deployment.WorkerIdentity) (deployment.Dispatch, error) {
	disp, err := b.Service.ClaimPending(ctx, worker)
	if err != nil {
		return disp, err
	}
	if b.inflateNext.Load() {
		return b.inflate(disp), nil
	}
	return disp, nil
}

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatal("等待条件超时")
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestStreamBudgetDeploymentAndOversizeKeepHeartbeat(t *testing.T) {
	pair := setupRelayPair(t)
	access, principal := seedCronService(t, pair)
	ctx := context.Background()
	if err := pair.db.Exec("DELETE FROM application_runtime_states WHERE application_id=301").Error; err != nil {
		t.Fatal(err)
	}
	if err := pair.db.Exec("DELETE FROM application_releases WHERE id=7001").Error; err != nil {
		t.Fatal(err)
	}
	if err := pair.db.Exec("UPDATE clusters SET cluster_uid=?,os='linux',arch='amd64',last_seen=NOW(),runtime_ready=TRUE,ingress_ready=TRUE,build_ready=TRUE,metrics_ready=TRUE WHERE id=?", pair.clusterUID, pair.clusterID).Error; err != nil {
		t.Fatal(err)
	}
	if err := pair.db.Exec("UPDATE environments SET auto_recovery_enabled = TRUE WHERE is_default = TRUE").Error; err != nil {
		t.Fatal(err)
	}
	var regID string
	if err := pair.db.Raw("SELECT id FROM registries LIMIT 1").Scan(&regID).Error; err != nil || regID == "" {
		t.Fatalf("load registry: %q %v", regID, err)
	}
	if err := pair.db.Exec("UPDATE registries SET repository_prefix = 'team', verified_at = NOW(), verified_revision = revision WHERE id = ?", regID).Error; err != nil {
		t.Fatal(err)
	}

	random := func(n int) string {
		b := make([]byte, n*3/4)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		return base64.RawStdEncoding.EncodeToString(b)
	}
	configs := configdomain.NewService(pair.db, access, newTestSecretBox(t))
	input := runtimeconfig.DefaultInput()
	input.Type = runtimeconfig.TypeWorker
	input.Port = 0
	input.Probe = runtimeconfig.Probe{}
	input.Domains = nil
	input.ExtraPorts = nil
	input.Confirmed = true
	input.Files = []runtimeconfig.FileInput{{Path: "/app/blob", Content: random(800 << 10)}}
	for i := 0; i < 5; i++ {
		input.Variables = append(input.Variables, runtimeconfig.VariableInput{Name: fmt.Sprintf("V%d", i), Value: random(60 << 10)})
	}
	saved, err := configs.Save(ctx, principal, "201", "301", input)
	if err != nil {
		t.Fatal(err)
	}
	service := deployment.NewService(pair.db, access, configs, nil, nil).WithFrozenConfig(configs)
	intercept := &oversizeInterceptBackend{
		Service: service,
		inflate: func(disp deployment.Dispatch) deployment.Dispatch {
			disp.Config.Files = map[string]string{"/app/blob": random(workerprotocol.MaxStreamMessageBytes + 1024)}
			return disp
		},
	}
	pair.a.gateway.config.Deployments = intercept
	pair.a.gateway.config.DeploymentMaterial = budgetMaterializer{}

	journal, err := workerclient.OpenJournal(filepath.Join(t.TempDir(), "journal"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	executor := &budgetExecutor{received: make(chan *platformv1.WorkerDeploymentCommand, 4)}
	heartbeats := make(chan struct{}, 100)
	client, err := workerclient.NewWorkerClient(workerclient.WorkerConfig{
		URL:                pair.a.url,
		NodeID:             pair.clusterID,
		WorkerID:           "worker-1",
		TLS:                pair.a.client.Transport.(*http.Transport).TLSClientConfig,
		Journal:            journal,
		Executor:           executor,
		HeartbeatInterval:  100 * time.Millisecond,
		RetransmitInterval: time.Hour,
		Qualification: func(nonce string) *platformv1.WorkerQualification {
			return &platformv1.WorkerQualification{Nonce: nonce, ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64", Build: true, Runtime: true, Ingress: true, Metrics: true}
		},
		Heartbeat: func() *platformv1.WorkerHeartbeat {
			select {
			case heartbeats <- struct{}{}:
			default:
			}
			return &platformv1.WorkerHeartbeat{ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64", ReportedBuildCapacity: 500}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- client.Run(runCtx) }()
	defer func() { cancel(); <-done }()
	waitUntil(t, func() bool {
		var ready bool
		return pair.db.Raw("SELECT runtime_ready AND metrics_ready FROM clusters WHERE id = ?", pair.clusterID).Scan(&ready).Error == nil && ready
	})
	select {
	case <-heartbeats:
	case <-time.After(10 * time.Second):
		t.Fatal("initial heartbeat not received")
	}
	pair.a.gateway.mu.Lock()
	s := pair.a.gateway.sessions[pair.clusterID]
	pair.a.gateway.mu.Unlock()
	if s == nil {
		t.Fatal("session not found after heartbeat")
	}

	// 1. Valid DEPLOY (with registry credential) is dispatched by the real
	// gateway scheduler and reaches the worker intact.
	first, err := service.CreateDeployment(ctx, principal, "201", "301", deployment.CreateInput{
		ImageRef:               "registry.example.com/team/app:v1",
		RegistryID:             regID,
		RuntimeConfigRevision:  saved.Revision,
		ExpectedPolicyRevision: 1,
		Expected:               deployment.Expected{ConfigRevision: saved.Revision},
		IdempotencyKey:         "budget-valid-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	workerID := deploymentIdentity(s.identity, s.certificate)
	select {
	case got := <-executor.received:
		if got.OperationId != first.Operation.ID || got.Action != deployment.Deploy || got.Registry == nil || got.Registry.Username != "robot" || len(got.MaterializedVariables) != 5 || len(got.MaterializedFiles["/app/blob"]) == 0 {
			t.Fatalf("unexpected valid DEPLOY command: op=%s reg=%v vars=%d file=%d", got.OperationId, got.Registry != nil, len(got.MaterializedVariables), len(got.MaterializedFiles["/app/blob"]))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("valid DEPLOY not received")
	}
	// Mark the first DEPLOY ready so the slot is idle for the oversize test.
	if _, err := service.ApplyObservation(ctx, workerID, deployment.Observation{
		WorkspaceID: "201", ApplicationID: "301", OperationID: first.Operation.ID, ReleaseID: first.Release.ID,
		Generation: first.Operation.Generation, Seq: 1, ClusterUID: pair.clusterUID,
		DeploymentUID: "dep-1", PodUID: "pod-1", Digest: "sha256:" + strings.Repeat("a", 64),
		CorrectGeneration: true, Replicas: 1, ReadyReplicas: 1, OldPodsGone: true,
		Kind: "OBSERVED", CollectedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Deterministic oversize DEPLOY is claimed by the real gateway
	// scheduler, transitions cleanly to terminal FAILED with
	// DISPATCH_PAYLOAD_TOO_LARGE, clears ActiveOperationID, does NOT trigger
	// auto-recovery, and keeps the exact same mTLS stream alive.
	intercept.inflateNext.Store(true)
	second, err := service.CreateDeployment(ctx, principal, "201", "301", deployment.CreateInput{
		ImageRef:               "registry.example.com/team/app:v2",
		RegistryID:             regID,
		RuntimeConfigRevision:  saved.Revision,
		ExpectedPolicyRevision: 1,
		Expected:               deployment.Expected{Generation: first.Operation.Generation, ServingReleaseID: first.Release.ID, ConfigRevision: saved.Revision},
		IdempotencyKey:         "budget-oversize-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	var failedOp struct {
		State     string
		ErrorCode string
	}
	waitForCondition(t, 10*time.Second, func() bool {
		if err := pair.db.Raw("SELECT state, error_code FROM deployment_operations WHERE id = ?", second.Operation.ID).Scan(&failedOp).Error; err != nil {
			return false
		}
		return failedOp.State == deployment.Failed && failedOp.ErrorCode == "DISPATCH_PAYLOAD_TOO_LARGE"
	})
	intercept.inflateNext.Store(false)
	st, err := service.GetStatus(ctx, principal, "201", "301")
	if err != nil {
		t.Fatal(err)
	}
	if st.ActiveOperationID != "" || st.Generation != second.Operation.Generation || st.ServingReleaseID != first.Release.ID {
		t.Fatalf("oversize failure left active op or triggered auto-recovery: %+v", st)
	}
	if _, err := service.ClaimPending(ctx, workerID); !errors.Is(err, deployment.ErrNoPending) {
		t.Fatalf("expected no retry pending after oversize failure, got %v", err)
	}

	// Same stream keeps heartbeating.
	if err := pair.db.Exec("UPDATE clusters SET auto_capacity = 1 WHERE id = ?", pair.clusterID).Error; err != nil {
		t.Fatal(err)
	}
	for len(heartbeats) > 0 {
		<-heartbeats
	}
	select {
	case <-heartbeats:
	case <-time.After(3 * time.Second):
		t.Fatal("heartbeat stopped")
	}
	waitUntil(t, func() bool {
		var capacity int
		return pair.db.Raw("SELECT auto_capacity FROM clusters WHERE id = ?", pair.clusterID).Scan(&capacity).Error == nil && capacity == 500
	})
	pair.a.gateway.mu.Lock()
	current := pair.a.gateway.sessions[pair.clusterID]
	pair.a.gateway.mu.Unlock()
	if current != s {
		t.Fatal("stream disconnected")
	}

	// 3. Subsequent valid DEPLOY is dispatched cleanly by the real gateway
	// scheduler over the same stream.
	third, err := service.CreateDeployment(ctx, principal, "201", "301", deployment.CreateInput{
		ImageRef:               "registry.example.com/team/app:v3",
		RegistryID:             regID,
		RuntimeConfigRevision:  saved.Revision,
		ExpectedPolicyRevision: 1,
		Expected:               deployment.Expected{Generation: st.Generation, ServingReleaseID: first.Release.ID, ConfigRevision: saved.Revision},
		IdempotencyKey:         "budget-valid-3",
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-executor.received:
		if got.OperationId != third.Operation.ID {
			t.Fatalf("expected subsequent op %s, got %s", third.Operation.ID, got.OperationId)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("subsequent valid DEPLOY not received")
	}
}

func TestPostCommitLogWriteFailureRetryLaterAndJournalLifecycle(t *testing.T) {
	pair := setupRelayPair(t)
	access, principal := seedCronService(t, pair)
	ctx := context.Background()
	if err := pair.db.Exec("DELETE FROM application_runtime_states WHERE application_id=301").Error; err != nil {
		t.Fatal(err)
	}
	if err := pair.db.Exec("DELETE FROM application_releases WHERE id=7001").Error; err != nil {
		t.Fatal(err)
	}
	if err := pair.db.Exec("UPDATE clusters SET cluster_uid=?,os='linux',arch='amd64',last_seen=NOW(),runtime_ready=TRUE,ingress_ready=TRUE,build_ready=TRUE,metrics_ready=TRUE WHERE id=?", pair.clusterUID, pair.clusterID).Error; err != nil {
		t.Fatal(err)
	}
	configs := configdomain.NewService(pair.db, access, newTestSecretBox(t))
	input := runtimeconfig.DefaultInput()
	input.Type = runtimeconfig.TypeWorker
	input.Port = 0
	input.Probe = runtimeconfig.Probe{}
	input.Domains = nil
	input.ExtraPorts = nil
	input.Confirmed = true
	saved, err := configs.Save(ctx, principal, "201", "301", input)
	if err != nil {
		t.Fatal(err)
	}
	logStore := &toggleableLogStore{LogStore: victoria.NewMemoryStore(1024)}
	service := deployment.NewService(pair.db, access, configs, nil, nil).
		WithFrozenConfig(configs).
		WithObservability(logStore, victoria.NewMemoryStore(1024))
	pair.a.gateway.config.Deployments = service
	pair.a.gateway.config.DeploymentMaterial = budgetMaterializer{}

	journalDir := filepath.Join(t.TempDir(), "journal")
	journal, err := workerclient.OpenJournal(journalDir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if journal != nil {
			_ = journal.Close()
		}
	}()

	var mu sync.Mutex
	reports := make([]string, 0, 16)
	var emitMode atomic.Value
	emitMode.Store("FAILED")
	exec := &budgetExecutor{onDeploy: func(cmd *platformv1.WorkerDeploymentCommand, out workerexec.Emitter) error {
		kind, _ := emitMode.Load().(string)
		switch kind {
		case "FAILED":
			return out.Observation(&platformv1.WorkerDeploymentObservation{
				WorkspaceId: "201", ApplicationId: "301", OperationId: cmd.OperationId, ReleaseId: cmd.ReleaseId,
				Generation: cmd.Generation, ClusterNodeUid: pair.clusterUID, Kind: "FAILED", ErrorCode: "IMAGE_PULL_FAILED",
				CollectedUnixMilli: time.Now().UTC().UnixMilli(),
			})
		case "STOPPED":
			return out.Observation(&platformv1.WorkerDeploymentObservation{
				WorkspaceId: "201", ApplicationId: "301", OperationId: cmd.OperationId, ReleaseId: cmd.ReleaseId,
				Generation: cmd.Generation, ClusterNodeUid: pair.clusterUID, Kind: "STOPPED",
				CorrectGeneration: true, Replicas: 0, ReadyReplicas: 0, OldPodsGone: true,
				CollectedUnixMilli: time.Now().UTC().UnixMilli(),
			})
		case "LOST":
			return out.Observation(&platformv1.WorkerDeploymentObservation{
				WorkspaceId: "201", ApplicationId: "301", OperationId: cmd.OperationId, ReleaseId: cmd.ReleaseId,
				Generation: cmd.Generation, ClusterNodeUid: pair.clusterUID, Kind: "LOST",
				CollectedUnixMilli: time.Now().UTC().UnixMilli(),
			})
		case "REJECTED":
			// Deliberately emit a STOP observation with missing zero-replica proof
			// so the backend returns a real business rejection (REJECTED).
			return out.Observation(&platformv1.WorkerDeploymentObservation{
				WorkspaceId: "201", ApplicationId: "301", OperationId: cmd.OperationId, ReleaseId: cmd.ReleaseId,
				Generation: cmd.Generation, ClusterNodeUid: pair.clusterUID, Kind: "STOPPED",
				CorrectGeneration: true, Replicas: 1, ReadyReplicas: 1, OldPodsGone: false,
				CollectedUnixMilli: time.Now().UTC().UnixMilli(),
			})
		default:
			return out.Observation(&platformv1.WorkerDeploymentObservation{
				WorkspaceId: "201", ApplicationId: "301", OperationId: cmd.OperationId, ReleaseId: cmd.ReleaseId,
				Generation: cmd.Generation, ClusterNodeUid: pair.clusterUID, Kind: "OBSERVED",
				DeploymentUid: "dep-" + cmd.OperationId, PodUid: "pod-" + cmd.OperationId,
				CorrectGeneration: true, Replicas: 1, ReadyReplicas: 1, OldPodsGone: true,
				CollectedUnixMilli: time.Now().UTC().UnixMilli(),
			})
		}
	}}
	newClient := func(j *workerclient.Journal) (*workerclient.WorkerClient, error) {
		return workerclient.NewWorkerClient(workerclient.WorkerConfig{
			URL: pair.a.url, NodeID: pair.clusterID, WorkerID: "worker-1",
			TLS:     pair.a.client.Transport.(*http.Transport).TLSClientConfig,
			Journal: j, Executor: exec,
			HeartbeatInterval: 100 * time.Millisecond, ReconnectDelay: 100 * time.Millisecond, RetransmitInterval: 100 * time.Millisecond,
			Qualification: func(nonce string) *platformv1.WorkerQualification {
				return &platformv1.WorkerQualification{Nonce: nonce, ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64", Build: true, Runtime: true, Ingress: true, Metrics: true}
			},
			Heartbeat: func() *platformv1.WorkerHeartbeat {
				return &platformv1.WorkerHeartbeat{ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64"}
			},
			OnError: func(err error) {
				mu.Lock()
				reports = append(reports, err.Error())
				mu.Unlock()
			},
		})
	}
	hasReport := func(substr string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, r := range reports {
			if strings.Contains(r, substr) {
				return true
			}
		}
		return false
	}

	client, err := newClient(journal)
	if err != nil {
		t.Fatal(err)
	}
	var cancel context.CancelFunc
	var done chan error
	stopClient := func() {
		if cancel != nil {
			cancel()
			<-done
			cancel = nil
			waitUntil(t, func() bool {
				var owner string
				pair.a.gateway.mu.Lock()
				noSession := pair.a.gateway.sessions[pair.clusterID] == nil
				pair.a.gateway.mu.Unlock()
				return noSession && pair.db.Raw("SELECT connection_owner FROM clusters WHERE id = ?", pair.clusterID).Scan(&owner).Error == nil && owner == ""
			})
		}
	}
	defer stopClient()
	startClient := func() {
		var prevEpoch int64
		if err := pair.db.Raw("SELECT connection_epoch FROM clusters WHERE id = ?", pair.clusterID).Scan(&prevEpoch).Error; err != nil {
			t.Fatal(err)
		}
		var runCtx context.Context
		runCtx, cancel = context.WithCancel(ctx)
		done = make(chan error, 1)
		go func() { done <- client.Run(runCtx) }()
		waitUntil(t, func() bool {
			var ready bool
			pair.a.gateway.mu.Lock()
			hasSession := pair.a.gateway.sessions[pair.clusterID] != nil
			pair.a.gateway.mu.Unlock()
			return hasSession && pair.db.Raw("SELECT connection_epoch > ? AND runtime_ready AND metrics_ready FROM clusters WHERE id = ?", prevEpoch, pair.clusterID).Scan(&ready).Error == nil && ready
		})
	}
	startClient()

	// 1. First FAILED (no serving) with VictoriaLogs failing: RETRY_LATER keeps
	// the entry pending, recovery replays exact seq and seals Done = true.
	logStore.setError(errors.New("victoria logs unavailable"))
	emitMode.Store("FAILED")
	first, err := service.CreateDeployment(ctx, principal, "201", "301", deployment.CreateInput{
		ImageRef: "registry.example.com/team/app:v1", RuntimeConfigRevision: saved.Revision,
		ExpectedPolicyRevision: 1, Expected: deployment.Expected{ConfigRevision: saved.Revision}, IdempotencyKey: "retry-failed",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return hasReport("code=RETRY_LATER") && hasReport("execution="+first.Operation.ID)
	})
	_ = journal.Flush()
	snap := readPersistedJournal(t, journalDir)
	if len(snap.Entries) != 1 || snap.Entries[0].ExecutionID != first.Operation.ID || snap.Entries[0].Seq != 1 {
		t.Fatalf("RETRY_LATER must keep pending FAILED entry on disk: %+v", snap.Entries)
	}
	if snap.Executions["deployment:"+first.Operation.ID].Done {
		t.Fatal("FAILED entry must not be sealed Done before terminal ack")
	}

	// Recover VictoriaLogs and reconnect so pending() replays the exact seq immediately.
	stopClient()
	logStore.setError(nil)
	client, err = newClient(journal)
	if err != nil {
		t.Fatal(err)
	}
	startClient()
	waitUntil(t, func() bool {
		_ = journal.Flush()
		p := readPersistedJournal(t, journalDir)
		return len(p.Entries) == 0 && p.Executions["deployment:"+first.Operation.ID].Done
	})

	// 2. STOPPED with VictoriaLogs failing: live retransmit replays exact seq
	// after recovery and seals Done = true (and persists across reopen).
	emitMode.Store("STOPPED")
	logStore.setError(errors.New("victoria logs temporary outage"))
	stopped, err := service.Stop(ctx, principal, "201", "301", deployment.ChangeInput{
		Expected: deployment.Expected{Generation: first.Operation.Generation, ConfigRevision: saved.Revision}, IdempotencyKey: "retry-stopped",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return hasReport("code=RETRY_LATER") && hasReport("execution="+stopped.Operation.ID)
	})
	_ = journal.Flush()
	snap = readPersistedJournal(t, journalDir)
	if len(snap.Entries) != 1 || snap.Entries[0].ExecutionID != stopped.Operation.ID || snap.Entries[0].Seq != 1 {
		t.Fatalf("RETRY_LATER must keep pending STOPPED entry on disk: %+v", snap.Entries)
	}
	if snap.Executions["deployment:"+stopped.Operation.ID].Done {
		t.Fatal("STOPPED entry must not be sealed Done before terminal ack")
	}
	logStore.setError(nil)
	// Live retransmit obeys workerclient.retransmitCooldown (5s), so allow up
	// to 12s for the exact-seq replay to arrive and seal Done = true.
	deadline := time.Now().Add(12 * time.Second)
	for {
		_ = journal.Flush()
		p := readPersistedJournal(t, journalDir)
		if len(p.Entries) == 0 && p.Executions["deployment:"+stopped.Operation.ID].Done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("STOPPED entry did not replay and seal Done after recovery: %+v", p)
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Reopen journal from disk to verify persistence of Done = true.
	stopClient()
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	journal, err = workerclient.OpenJournal(journalDir, 0)
	if err != nil {
		t.Fatal(err)
	}
	snap = readPersistedJournal(t, journalDir)
	if !snap.Executions["deployment:"+first.Operation.ID].Done || !snap.Executions["deployment:"+stopped.Operation.ID].Done {
		t.Fatalf("Done flags did not persist across reopen: %+v", snap.Executions)
	}

	// 3. Metrics-only (victoria.ErrNotConfigured) must NOT emit RETRY_LATER.
	client, err = newClient(journal)
	if err != nil {
		t.Fatal(err)
	}
	startClient()
	logStore.setError(victoria.ErrNotConfigured)
	emitMode.Store("OBSERVED")
	metricsOnly, err := service.CreateDeployment(ctx, principal, "201", "301", deployment.CreateInput{
		ImageRef: "registry.example.com/team/app:v2", RuntimeConfigRevision: saved.Revision,
		ExpectedPolicyRevision: 1, Expected: deployment.Expected{Generation: stopped.Operation.Generation, ConfigRevision: saved.Revision}, IdempotencyKey: "metrics-only",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		_ = journal.Flush()
		p := readPersistedJournal(t, journalDir)
		return len(p.Entries) == 0 && p.Executions["deployment:"+metricsOnly.Operation.ID].Done
	})
	if hasReport("execution=" + metricsOnly.Operation.ID) {
		t.Fatalf("ErrNotConfigured must not trigger RETRY_LATER: %+v", reports)
	}

	// 4. Contrast: LOST (RECONCILING) does NOT seal Done.
	logStore.setError(nil)
	emitMode.Store("LOST")
	lostOp, err := service.CreateDeployment(ctx, principal, "201", "301", deployment.CreateInput{
		ImageRef: "registry.example.com/team/app:v3", RuntimeConfigRevision: saved.Revision,
		ExpectedPolicyRevision: 1, Expected: deployment.Expected{Generation: metricsOnly.Operation.Generation, ServingReleaseID: metricsOnly.Release.ID, ConfigRevision: saved.Revision}, IdempotencyKey: "contrast-lost",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		st, err := service.GetStatus(ctx, principal, "201", "301")
		return err == nil && st.ObservedState == deployment.Unknown && st.ActiveOperationID == lostOp.Operation.ID
	})
	_ = journal.Flush()
	snap = readPersistedJournal(t, journalDir)
	if snap.Executions["deployment:"+lostOp.Operation.ID].Done {
		t.Fatal("LOST/RECONCILING must not seal Done")
	}

	// 5. Contrast: real business rejection (REJECTED) discards without sealing Done.
	emitMode.Store("REJECTED")
	rejOp, err := service.Stop(ctx, principal, "201", "301", deployment.ChangeInput{
		Expected: deployment.Expected{Generation: lostOp.Operation.Generation, ServingReleaseID: metricsOnly.Release.ID, ConfigRevision: saved.Revision}, IdempotencyKey: "contrast-rejected",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return hasReport("code=REJECTED") && hasReport("execution="+rejOp.Operation.ID)
	})
	_ = journal.Flush()
	snap = readPersistedJournal(t, journalDir)
	for _, entry := range snap.Entries {
		if entry.ExecutionID == rejOp.Operation.ID {
			t.Fatalf("REJECTED entry was not discarded: %+v", snap.Entries)
		}
	}
	if snap.Executions["deployment:"+rejOp.Operation.ID].Done {
		t.Fatal("REJECTED must not seal Done")
	}

	// 6. Verify >1,024 distinct slots accept new tasks cleanly after compaction
	// when completed executions were sealed Done.
	stopClient()
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	journal = nil
	scaleDir := filepath.Join(t.TempDir(), "scale-journal")
	scaleJournal, err := workerclient.OpenJournal(scaleDir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer scaleJournal.Close()
	scaleExec := &budgetExecutor{onDeploy: func(cmd *platformv1.WorkerDeploymentCommand, out workerexec.Emitter) error {
		return out.Observation(&platformv1.WorkerDeploymentObservation{
			WorkspaceId: "201", ApplicationId: cmd.ApplicationId, OperationId: cmd.OperationId, ReleaseId: cmd.ReleaseId,
			Generation: cmd.Generation, ClusterNodeUid: pair.clusterUID, Kind: "FAILED", ErrorCode: "IMAGE_PULL_FAILED",
			CollectedUnixMilli: time.Now().UTC().UnixMilli(),
		})
	}}
	// Use a dedicated fake deployment backend returning terminal FAILED acks
	// quickly so all 1,030 distinct executions exercise the real WorkerClient
	// + Gateway + Journal ack/seal/compaction path.
	scaleBackend := &scaleTerminalBackend{}
	pair.a.gateway.config.Deployments = scaleBackend
	var scaleErrs atomic.Int64
	var scaleQualified atomic.Bool
	pair.a.gateway.mu.Lock()
	prevSession := pair.a.gateway.sessions[pair.clusterID]
	pair.a.gateway.mu.Unlock()
	scaleClient, err := workerclient.NewWorkerClient(workerclient.WorkerConfig{
		URL: pair.a.url, NodeID: pair.clusterID, WorkerID: "worker-1",
		TLS:     pair.a.client.Transport.(*http.Transport).TLSClientConfig,
		Journal: scaleJournal, Executor: scaleExec, MaxExecutions: 64,
		HeartbeatInterval: time.Second, ReconnectDelay: 100 * time.Millisecond, RetransmitInterval: 15 * time.Millisecond,
		Qualification: func(nonce string) *platformv1.WorkerQualification {
			scaleQualified.Store(true)
			return &platformv1.WorkerQualification{Nonce: nonce, ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64", Build: true, Runtime: true, Ingress: true, Metrics: true}
		},
		Heartbeat: func() *platformv1.WorkerHeartbeat {
			return &platformv1.WorkerHeartbeat{ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64"}
		},
		OnError: func(err error) {
			scaleErrs.Add(1)
			t.Logf("scale worker error: %v", err)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	scaleCtx, scaleCancel := context.WithCancel(ctx)
	scaleDone := make(chan error, 1)
	go func() { scaleDone <- scaleClient.Run(scaleCtx) }()
	defer func() { scaleCancel(); <-scaleDone }()
	var scaleSession *session
	waitUntil(t, func() bool {
		if !scaleQualified.Load() {
			return false
		}
		var ready bool
		pair.a.gateway.mu.Lock()
		cur := pair.a.gateway.sessions[pair.clusterID]
		pair.a.gateway.mu.Unlock()
		if cur != nil && cur != prevSession && pair.db.Raw("SELECT runtime_ready AND metrics_ready FROM clusters WHERE id = ?", pair.clusterID).Scan(&ready).Error == nil && ready {
			scaleSession = cur
			return true
		}
		return false
	})

	const totalOps = 1030
	for i := 1; i <= totalOps; i++ {
		opID := fmt.Sprintf("scale-%d", i)
		disp := deployment.Dispatch{
			WorkspaceID: "201", ApplicationID: fmt.Sprintf("app-%d", i),
			DeploymentID: fmt.Sprintf("slot-%d", i), DeploymentName: "default",
			OperationID: opID, ReleaseID: fmt.Sprintf("rel-%d", i),
			Action: deployment.Reconcile, Generation: 1,
			Placement: deployment.Placement{ClusterID: pair.clusterID, WorkerID: "worker-1", ClusterUID: pair.clusterUID},
		}
		if err := pair.a.gateway.sendDeployment(scaleCtx, scaleSession, disp); err != nil {
			t.Fatalf("send scale op %d: %v", i, err)
		}
		if i%32 == 0 || i == totalOps {
			waitForCondition(t, 25*time.Second, func() bool { return scaleBackend.acked.Load() >= int64(i) })
		}
	}
	// ApplyObservation increments acked just before the server sends the
	// WorkerAck frame back over HTTP/2, so wait until the worker drains all
	// acks and compacts the journal snapshot.
	waitForCondition(t, 20*time.Second, func() bool {
		if err := scaleJournal.Flush(); err != nil {
			t.Fatal(err)
		}
		return len(readPersistedJournal(t, scaleDir).Entries) == 0
	})
	if n := scaleErrs.Load(); n != 0 {
		t.Fatalf("expected 0 worker errors during %d distinct executions, got %d", totalOps, n)
	}
	scaleSnap := readPersistedJournal(t, scaleDir)
	if len(scaleSnap.Executions) > 256 {
		t.Fatalf("expected completed executions compacted to <=256, got %d", len(scaleSnap.Executions))
	}
}

type scaleTerminalBackend struct {
	acked atomic.Int64
}

func (*scaleTerminalBackend) ClaimPending(context.Context, deployment.WorkerIdentity) (deployment.Dispatch, error) {
	return deployment.Dispatch{}, deployment.ErrNoPending
}
func (b *scaleTerminalBackend) ApplyObservation(_ context.Context, _ deployment.WorkerIdentity, obs deployment.Observation) (deployment.Ack, error) {
	b.acked.Add(1)
	return deployment.Ack{Seq: obs.Seq, State: deployment.Failed}, nil
}
func (*scaleTerminalBackend) ApplyRuntimeMetric(context.Context, deployment.WorkerIdentity, deployment.RuntimeMetricInput) (deployment.Ack, error) {
	return deployment.Ack{}, nil
}
func (*scaleTerminalBackend) FailOversizeDispatch(context.Context, deployment.WorkerIdentity, string, int64) error {
	return nil
}

func TestPostCommitLogWriteFailureOverFiveMinutesReplayAndCompaction(t *testing.T) {
	pair := setupRelayPair(t)
	access, principal := seedCronService(t, pair)
	ctx := context.Background()
	if err := pair.db.Exec("DELETE FROM application_runtime_states WHERE application_id=301").Error; err != nil {
		t.Fatal(err)
	}
	if err := pair.db.Exec("DELETE FROM application_releases WHERE id=7001").Error; err != nil {
		t.Fatal(err)
	}
	if err := pair.db.Exec("UPDATE clusters SET cluster_uid=?,os='linux',arch='amd64',last_seen=NOW(),runtime_ready=TRUE,ingress_ready=TRUE,build_ready=TRUE,metrics_ready=TRUE WHERE id=?", pair.clusterUID, pair.clusterID).Error; err != nil {
		t.Fatal(err)
	}
	configs := configdomain.NewService(pair.db, access, newTestSecretBox(t))
	input := runtimeconfig.DefaultInput()
	input.Type = runtimeconfig.TypeWorker
	input.Port = 0
	input.Probe = runtimeconfig.Probe{}
	input.Domains = nil
	input.ExtraPorts = nil
	input.Confirmed = true
	saved, err := configs.Save(ctx, principal, "201", "301", input)
	if err != nil {
		t.Fatal(err)
	}

	var clockMu sync.Mutex
	baseTime := time.Now().UTC().Truncate(time.Millisecond)
	currentTime := baseTime
	setClock := func(ts time.Time) {
		clockMu.Lock()
		currentTime = ts
		clockMu.Unlock()
	}
	getClock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentTime
	}

	logStore := &toggleableLogStore{LogStore: victoria.NewMemoryStore(1024)}
	service := deployment.NewService(pair.db, access, configs, nil, nil).
		WithFrozenConfig(configs).
		WithObservability(logStore, victoria.NewMemoryStore(1024)).
		WithClock(getClock)
	pair.a.gateway.config.Deployments = service
	pair.a.gateway.config.DeploymentMaterial = budgetMaterializer{}

	journalDir := filepath.Join(t.TempDir(), "journal-5m")
	journal, err := workerclient.OpenJournal(journalDir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if journal != nil {
			_ = journal.Close()
		}
	}()

	var mu sync.Mutex
	reports := make([]string, 0, 16)
	var emitMode atomic.Value
	emitMode.Store("FAILED")
	exec := &budgetExecutor{onDeploy: func(cmd *platformv1.WorkerDeploymentCommand, out workerexec.Emitter) error {
		kind, _ := emitMode.Load().(string)
		ts := getClock().UnixMilli()
		switch kind {
		case "FAILED":
			return out.Observation(&platformv1.WorkerDeploymentObservation{
				WorkspaceId: "201", ApplicationId: "301", OperationId: cmd.OperationId, ReleaseId: cmd.ReleaseId,
				Generation: cmd.Generation, ClusterNodeUid: pair.clusterUID, Kind: "FAILED", ErrorCode: "IMAGE_PULL_FAILED",
				CollectedUnixMilli: ts,
			})
		case "STOPPED":
			return out.Observation(&platformv1.WorkerDeploymentObservation{
				WorkspaceId: "201", ApplicationId: "301", OperationId: cmd.OperationId, ReleaseId: cmd.ReleaseId,
				Generation: cmd.Generation, ClusterNodeUid: pair.clusterUID, Kind: "STOPPED",
				CorrectGeneration: true, Replicas: 0, ReadyReplicas: 0, OldPodsGone: true,
				CollectedUnixMilli: ts,
			})
		case "LOST":
			return out.Observation(&platformv1.WorkerDeploymentObservation{
				WorkspaceId: "201", ApplicationId: "301", OperationId: cmd.OperationId, ReleaseId: cmd.ReleaseId,
				Generation: cmd.Generation, ClusterNodeUid: pair.clusterUID, Kind: "LOST",
				CollectedUnixMilli: ts,
			})
		case "REJECTED":
			return out.Observation(&platformv1.WorkerDeploymentObservation{
				WorkspaceId: "201", ApplicationId: "301", OperationId: cmd.OperationId, ReleaseId: cmd.ReleaseId,
				Generation: cmd.Generation, ClusterNodeUid: pair.clusterUID, Kind: "STOPPED",
				CorrectGeneration: true, Replicas: 1, ReadyReplicas: 1, OldPodsGone: false,
				CollectedUnixMilli: ts,
			})
		default:
			return out.Observation(&platformv1.WorkerDeploymentObservation{
				WorkspaceId: "201", ApplicationId: "301", OperationId: cmd.OperationId, ReleaseId: cmd.ReleaseId,
				Generation: cmd.Generation, ClusterNodeUid: pair.clusterUID, Kind: "OBSERVED",
				DeploymentUid: "dep-" + cmd.OperationId, PodUid: "pod-" + cmd.OperationId,
				CorrectGeneration: true, Replicas: 1, ReadyReplicas: 1, OldPodsGone: true,
				CollectedUnixMilli: ts,
			})
		}
	}}
	newClient := func(j *workerclient.Journal) (*workerclient.WorkerClient, error) {
		return workerclient.NewWorkerClient(workerclient.WorkerConfig{
			URL: pair.a.url, NodeID: pair.clusterID, WorkerID: "worker-1",
			TLS:     pair.a.client.Transport.(*http.Transport).TLSClientConfig,
			Journal: j, Executor: exec,
			HeartbeatInterval: 100 * time.Millisecond, ReconnectDelay: 100 * time.Millisecond, RetransmitInterval: 100 * time.Millisecond,
			Qualification: func(nonce string) *platformv1.WorkerQualification {
				return &platformv1.WorkerQualification{Nonce: nonce, ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64", Build: true, Runtime: true, Ingress: true, Metrics: true}
			},
			Heartbeat: func() *platformv1.WorkerHeartbeat {
				return &platformv1.WorkerHeartbeat{ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64"}
			},
			OnError: func(err error) {
				mu.Lock()
				reports = append(reports, err.Error())
				mu.Unlock()
			},
		})
	}
	hasReport := func(substr string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, r := range reports {
			if strings.Contains(r, substr) {
				return true
			}
		}
		return false
	}

	var cancel context.CancelFunc
	var done chan error
	stopClient := func() {
		if cancel != nil {
			cancel()
			<-done
			cancel = nil
			waitUntil(t, func() bool {
				var owner string
				pair.a.gateway.mu.Lock()
				noSession := pair.a.gateway.sessions[pair.clusterID] == nil
				pair.a.gateway.mu.Unlock()
				return noSession && pair.db.Raw("SELECT connection_owner FROM clusters WHERE id = ?", pair.clusterID).Scan(&owner).Error == nil && owner == ""
			})
		}
	}
	defer stopClient()
	startClient := func() {
		client, err := newClient(journal)
		if err != nil {
			t.Fatal(err)
		}
		var prevEpoch int64
		if err := pair.db.Raw("SELECT connection_epoch FROM clusters WHERE id = ?", pair.clusterID).Scan(&prevEpoch).Error; err != nil {
			t.Fatal(err)
		}
		var runCtx context.Context
		runCtx, cancel = context.WithCancel(ctx)
		done = make(chan error, 1)
		go func() { done <- client.Run(runCtx) }()
		waitUntil(t, func() bool {
			var ready bool
			pair.a.gateway.mu.Lock()
			hasSession := pair.a.gateway.sessions[pair.clusterID] != nil
			pair.a.gateway.mu.Unlock()
			return hasSession && pair.db.Raw("SELECT connection_epoch > ? AND runtime_ready AND metrics_ready FROM clusters WHERE id = ?", prevEpoch, pair.clusterID).Scan(&ready).Error == nil && ready
		})
	}
	startClient()

	// 1. FAILED during VictoriaLogs outage, advance clock >5m, reopen journal,
	// reconnect and recover VictoriaLogs -> exact-seq replay succeeds & seals Done.
	logStore.setError(errors.New("victoria logs >5m outage"))
	emitMode.Store("FAILED")
	failedOp, err := service.CreateDeployment(ctx, principal, "201", "301", deployment.CreateInput{
		ImageRef: "registry.example.com/team/app:v1", RuntimeConfigRevision: saved.Revision,
		ExpectedPolicyRevision: 1, Expected: deployment.Expected{ConfigRevision: saved.Revision}, IdempotencyKey: "gt5m-failed",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return hasReport("code=RETRY_LATER") && hasReport("execution="+failedOp.Operation.ID)
	})
	stopClient()
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	journal, err = workerclient.OpenJournal(journalDir, 0)
	if err != nil {
		t.Fatal(err)
	}
	setClock(baseTime.Add(10 * time.Minute))
	logStore.setError(nil)
	startClient()
	waitUntil(t, func() bool {
		_ = journal.Flush()
		p := readPersistedJournal(t, journalDir)
		return len(p.Entries) == 0 && p.Executions["deployment:"+failedOp.Operation.ID].Done
	})

	// 2. STOPPED during VictoriaLogs outage, advance clock >5m, reopen journal,
	// reconnect and recover VictoriaLogs -> exact-seq replay succeeds & seals Done.
	emitMode.Store("STOPPED")
	logStore.setError(errors.New("victoria logs >5m outage stop"))
	stoppedOp, err := service.Stop(ctx, principal, "201", "301", deployment.ChangeInput{
		Expected: deployment.Expected{Generation: failedOp.Operation.Generation, ConfigRevision: saved.Revision}, IdempotencyKey: "gt5m-stopped",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return hasReport("code=RETRY_LATER") && hasReport("execution="+stoppedOp.Operation.ID)
	})
	stopClient()
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	journal, err = workerclient.OpenJournal(journalDir, 0)
	if err != nil {
		t.Fatal(err)
	}
	setClock(baseTime.Add(20 * time.Minute))
	logStore.setError(nil)
	startClient()
	waitUntil(t, func() bool {
		_ = journal.Flush()
		p := readPersistedJournal(t, journalDir)
		return len(p.Entries) == 0 && p.Executions["deployment:"+stoppedOp.Operation.ID].Done
	})

	// 3. Contrast: OBSERVED -> LOST stays open (Done=false), REJECTED discards (Done=false).
	emitMode.Store("OBSERVED")
	servedOp, err := service.CreateDeployment(ctx, principal, "201", "301", deployment.CreateInput{
		ImageRef: "registry.example.com/team/app:v2", RuntimeConfigRevision: saved.Revision,
		ExpectedPolicyRevision: 1, Expected: deployment.Expected{Generation: stoppedOp.Operation.Generation, ConfigRevision: saved.Revision}, IdempotencyKey: "gt5m-served",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		_ = journal.Flush()
		p := readPersistedJournal(t, journalDir)
		return len(p.Entries) == 0 && p.Executions["deployment:"+servedOp.Operation.ID].Done
	})
	emitMode.Store("LOST")
	lostOp, err := service.CreateDeployment(ctx, principal, "201", "301", deployment.CreateInput{
		ImageRef: "registry.example.com/team/app:v3", RuntimeConfigRevision: saved.Revision,
		ExpectedPolicyRevision: 1, Expected: deployment.Expected{Generation: servedOp.Operation.Generation, ServingReleaseID: servedOp.Release.ID, ConfigRevision: saved.Revision}, IdempotencyKey: "gt5m-lost",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		st, err := service.GetStatus(ctx, principal, "201", "301")
		return err == nil && st.ObservedState == deployment.Unknown && st.ActiveOperationID == lostOp.Operation.ID
	})
	_ = journal.Flush()
	if readPersistedJournal(t, journalDir).Executions["deployment:"+lostOp.Operation.ID].Done {
		t.Fatal("LOST must not seal Done")
	}
	emitMode.Store("REJECTED")
	rejOp, err := service.Stop(ctx, principal, "201", "301", deployment.ChangeInput{
		Expected: deployment.Expected{Generation: lostOp.Operation.Generation, ServingReleaseID: servedOp.Release.ID, ConfigRevision: saved.Revision}, IdempotencyKey: "gt5m-rejected",
	})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		return hasReport("code=REJECTED") && hasReport("execution="+rejOp.Operation.ID)
	})
	_ = journal.Flush()
	snap := readPersistedJournal(t, journalDir)
	for _, entry := range snap.Entries {
		if entry.ExecutionID == rejOp.Operation.ID {
			t.Fatalf("REJECTED entry was not discarded: %+v", snap.Entries)
		}
	}
	if snap.Executions["deployment:"+rejOp.Operation.ID].Done {
		t.Fatal("REJECTED must not seal Done")
	}

	// Verify both >5m repaired executions persisted Done=true across final reopen.
	stopClient()
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	journal, err = workerclient.OpenJournal(journalDir, 0)
	if err != nil {
		t.Fatal(err)
	}
	snap = readPersistedJournal(t, journalDir)
	if !snap.Executions["deployment:"+failedOp.Operation.ID].Done || !snap.Executions["deployment:"+stoppedOp.Operation.ID].Done {
		t.Fatalf(">5m Done flags did not persist across reopen: %+v", snap.Executions)
	}
}
