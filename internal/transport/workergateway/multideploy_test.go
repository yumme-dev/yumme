package workergateway

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
)

// The deployment slot must ride on every wire command: WorkerDeploymentCommand
// (top level plus the embedded RuntimeConfig) and WorkerCleanupCommand (slot
// plus environment slug) so the worker derives the <app>-<deployment> workload
// and the right namespace for per-deployment cleanup.
func TestDeploymentCommandCarriesDeploymentSlot(t *testing.T) {
	value := deployment.Dispatch{
		WorkspaceID:    "201",
		ApplicationID:  "301",
		EnvironmentID:  "42",
		DeploymentName: "worker",
		Config:         runtimeconfig.Materialized{View: runtimeconfig.View{DeploymentName: "worker"}},
	}
	command := deploymentCommand(value)
	if command.DeploymentName != "worker" {
		t.Fatalf("deployment_name not mapped on WorkerDeploymentCommand: %+v", command)
	}
	if command.Config == nil || command.Config.DeploymentName != "worker" {
		t.Fatalf("deployment_name not mapped on embedded RuntimeConfig: %+v", command.Config)
	}
	// The built-in default slot keeps the normalized "default" slug verbatim
	// instead of an empty field, matching the proto contract.
	value.DeploymentName = "default"
	value.Config.View.DeploymentName = "default"
	command = deploymentCommand(value)
	if command.DeploymentName != "default" || command.Config.DeploymentName != "default" {
		t.Fatalf("default slot must stay normalized on the wire: %+v", command)
	}
}

type slotCleanupBackend struct {
	claim application.CleanupDispatch
}

func (b *slotCleanupBackend) ClaimCleanup(context.Context, application.CleanupWorker) (application.CleanupDispatch, error) {
	return b.claim, nil
}

func (b *slotCleanupBackend) CheckCleanup(context.Context, application.CleanupWorker, application.CleanupLease) error {
	return nil
}

func (b *slotCleanupBackend) CompleteCleanup(context.Context, application.CleanupWorker, application.CleanupLease, application.CleanupResult) error {
	return nil
}

// A per-deployment cleanup dispatch must reach the worker with its deployment
// slot and environment slug so the cleanup Job targets exactly that workload.
func TestCleanupCommandCarriesDeploymentSlotAndEnvironmentSlug(t *testing.T) {
	backend := &slotCleanupBackend{claim: application.CleanupDispatch{
		Lease:           application.CleanupLease{ID: "cleanup-slot", Revision: 3},
		WorkspaceID:     "space",
		ApplicationID:   "app",
		SpaceSlug:       "space",
		AppName:         "app",
		DeploymentName:  "worker",
		EnvironmentSlug: "staging",
	}}
	env := setupTLS(t, func(config *Config) { config.ApplicationCleanup = backend })
	if err := env.db.Exec("UPDATE clusters SET cluster_uid = 'kube-node' WHERE id = ?", env.identity.ClusterID).Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := platformv1connect.NewWorkerGatewayClient(env.client, env.url, connect.WithGRPC())
	stream := client.Connect(ctx)
	defer stream.CloseResponse()
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Hello{Hello: &platformv1.WorkerHello{NodeId: env.identity.ClusterID, WorkerId: env.identity.WorkerID, Version: "test", ApplicationCleanup: true}}}); err != nil {
		t.Fatal(err)
	}
	welcome, err := stream.Receive()
	if err != nil || welcome.GetWelcome() == nil {
		t.Fatalf("handshake: %v %v", welcome, err)
	}
	message, err := stream.Receive()
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	command := message.GetApplicationCleanup()
	if command == nil {
		t.Fatal("expected a cleanup command for the per-deployment job")
	}
	if command.GetDeploymentName() != "worker" {
		t.Fatalf("WorkerCleanupCommand.DeploymentName = %q, want %q", command.GetDeploymentName(), "worker")
	}
	if command.GetEnvironmentSlug() != "staging" {
		t.Fatalf("WorkerCleanupCommand.EnvironmentSlug = %q, want %q", command.GetEnvironmentSlug(), "staging")
	}
}

// Observation, runtime log, and runtime metric frames must round-trip the
// deployment slot label from the worker envelope onto the deployment inputs.
func TestGatewayCarriesDeploymentSlotOnObservationLogMetric(t *testing.T) {
	backend := &fakeRuntimeBackend{}
	env := setupTLS(t, func(config *Config) { config.Deployments = backend })
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimeLog{RuntimeLog: &platformv1.WorkerRuntimeLog{WorkspaceId: "ws", ApplicationId: "app", EnvironmentId: "env-42", DeploymentName: "worker", OperationId: "op", ReleaseId: "rel", Generation: 1, PodUid: "pod-1", Container: "app", RestartCount: 2, Seq: 3, Content: []byte("hello")}}}); err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimeMetric{RuntimeMetric: &platformv1.WorkerRuntimeMetric{WorkspaceId: "ws", ApplicationId: "app", EnvironmentId: "env-42", DeploymentName: "worker", ReleaseId: "rel", Generation: 1, PodUid: "pod-1", CpuNanoCores: 5, CpuWindowMillis: 1000, MemoryWorkingSetBytes: 4096, CollectedUnixMilli: 1700000000000}}}); err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: &platformv1.WorkerDeploymentObservation{WorkspaceId: "ws", ApplicationId: "app", EnvironmentId: "env-42", DeploymentName: "worker", OperationId: "op", ReleaseId: "rel", Generation: 1, Seq: 1, Kind: "OBSERVE", CollectedUnixMilli: 1700000000000}}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := stream.Receive(); err != nil {
			t.Fatalf("ack %d: %v", i, err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		backend.mu.Lock()
		done := len(backend.logs) == 1 && len(backend.metrics) == 1 && len(backend.observations) == 1
		backend.mu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.logs) != 1 || backend.logs[0].DeploymentName != "worker" {
		t.Fatalf("runtime log deployment slot lost: %+v", backend.logs)
	}
	if len(backend.metrics) != 1 || backend.metrics[0].DeploymentName != "worker" {
		t.Fatalf("runtime metric deployment slot lost: %+v", backend.metrics)
	}
	if len(backend.observations) != 1 || backend.observations[0].DeploymentName != "worker" {
		t.Fatalf("observation deployment slot lost: %+v", backend.observations)
	}
}
