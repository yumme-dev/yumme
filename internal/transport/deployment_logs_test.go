package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protojson"
	"gorm.io/gorm"
)

type stubRuntimeLogReader struct {
	resp           *platformv1.WorkerRuntimeLogResponse
	podsResp       *platformv1.WorkerRuntimePodsResponse
	eventsResp     *platformv1.WorkerRuntimePodEventsResponse
	restartResp    *platformv1.WorkerRuntimePodRestartResponse
	err            error
	lastCID        string
	lastReq        *platformv1.WorkerRuntimeLogRequest
	lastPodsReq    *platformv1.WorkerRuntimePodsRequest
	lastEventsReq  *platformv1.WorkerRuntimePodEventsRequest
	lastRestartReq *platformv1.WorkerRuntimePodRestartRequest
}

func (s *stubRuntimeLogReader) ReadRuntimeLogs(_ context.Context, clusterID string, req *platformv1.WorkerRuntimeLogRequest) (*platformv1.WorkerRuntimeLogResponse, error) {
	s.lastCID = clusterID
	s.lastReq = req
	return s.resp, s.err
}

func (s *stubRuntimeLogReader) ListRuntimePods(_ context.Context, clusterID string, req *platformv1.WorkerRuntimePodsRequest) (*platformv1.WorkerRuntimePodsResponse, error) {
	s.lastCID = clusterID
	s.lastPodsReq = req
	return s.podsResp, s.err
}

func (s *stubRuntimeLogReader) ListRuntimePodEvents(_ context.Context, clusterID string, req *platformv1.WorkerRuntimePodEventsRequest) (*platformv1.WorkerRuntimePodEventsResponse, error) {
	s.lastCID = clusterID
	s.lastEventsReq = req
	return s.eventsResp, s.err
}

func (s *stubRuntimeLogReader) RestartRuntimePod(_ context.Context, clusterID string, req *platformv1.WorkerRuntimePodRestartRequest) (*platformv1.WorkerRuntimePodRestartResponse, error) {
	s.lastCID = clusterID
	s.lastRestartReq = req
	return s.restartResp, s.err
}

func TestDeploymentHandlerGetRuntimeLogs(t *testing.T) {
	db := testkit.OpenDatabase(t)
	for _, row := range []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.Workspace{ID: "201", Name: "Alpha", Slug: "alpha"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "web", DeployMode: "IMAGE"},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	invSvc := inventory.NewService(db, access, box)
	cfgSvc := runtimeconfigdomain.NewService(db, access, box)
	buildSvc := build.NewService(db, access, cfgSvc)
	deploySvc := deployment.NewService(db, access, cfgSvc, buildSvc, noopDeployVerifier{})
	appSvc := application.NewService(db, access, deploySvc, buildSvc).WithConfigCloner(cfgSvc)

	root := authorization.Principal{UserID: "101", AuthVersion: 1}
	ctx := authorization.WithPrincipal(context.Background(), root)
	reader := &stubRuntimeLogReader{}
	h := &DeploymentHandler{Service: deploySvc, RuntimeLogs: reader, Log: zap.NewNop()}

	// Undeployed app returns empty response cleanly without calling worker.
	emptyResp, err := h.GetRuntimeLogs(ctx, connect.NewRequest(&platformv1.GetRuntimeLogsRequest{
		WorkspaceId: "201", ApplicationId: "301",
	}))
	if err != nil {
		t.Fatalf("undeployed GetRuntimeLogs failed: %v", err)
	}
	if len(emptyResp.Msg.Content) != 0 || len(emptyResp.Msg.Pods) != 0 || reader.lastReq != nil {
		t.Fatalf("expected empty response without worker call, got %+v req=%+v", emptyResp.Msg, reader.lastReq)
	}

	// Provision cluster/environment and assign cluster to default slot.
	cluster, err := invSvc.CreateCluster(ctx, root, inventory.ClusterInput{Name: "C1", WorkerID: "w1", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := invSvc.CreateRegistry(ctx, root, inventory.RegistryInput{
		Name: "R1", URL: "https://registry.example.com", RepositoryPrefix: "org", Username: "u", Password: "p",
	})
	if err != nil {
		t.Fatal(err)
	}
	markClusterAndRegistryReady(t, db, cluster.ID, "cluster-uid-1", reg.ID)
	invH := &InventoryHandler{Service: invSvc, Log: zap.NewNop()}
	envResp, err := invH.CreateEnvironment(ctx, connect.NewRequest(&platformv1.CreateEnvironmentRequest{
		Slug: "prod", Name: "Production", ClusterIds: []string{cluster.ID},
		DefaultClusterId: cluster.ID, RegistryId: reg.ID, BaseDomain: "prod.example.com", IsDefault: true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appSvc.EnableEnvironment(ctx, root, "201", "301", envResp.Msg.GetEnvironment().Id); err != nil {
		t.Fatal(err)
	}
	// Enabled environment without a runtime state row is still undeployed.
	stillEmpty, err := h.GetRuntimeLogs(ctx, connect.NewRequest(&platformv1.GetRuntimeLogsRequest{
		WorkspaceId: "201", ApplicationId: "301", EnvironmentId: envResp.Msg.GetEnvironment().Id,
	}))
	if err != nil || len(stillEmpty.Msg.Content) != 0 || len(stillEmpty.Msg.Pods) != 0 || reader.lastReq != nil {
		t.Fatalf("enabled undeployed app -> got %+v req=%+v err=%v", stillEmpty, reader.lastReq, err)
	}
	// Mark the slot deployed with frozen placement fields.
	if err := db.Exec(`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_name, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, observed_state, deployment_id) VALUES (201, 301, ?, 'default', ?, 'w1', 'cluster-uid-1', 1, 'HTTP', 'web-axk101.prod.example.com', 'RUNNING', 1)`, envResp.Msg.GetEnvironment().Id, cluster.ID).Error; err != nil {
		t.Fatal(err)
	}

	// Input validation errors map to InvalidArgument.
	if _, err := h.GetRuntimeLogs(ctx, connect.NewRequest(&platformv1.GetRuntimeLogsRequest{
		WorkspaceId: "201", ApplicationId: "301", TailLines: -1,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected InvalidArgument for negative tailLines, got %v", err)
	}
	if _, err := h.GetRuntimeLogs(ctx, connect.NewRequest(&platformv1.GetRuntimeLogsRequest{
		WorkspaceId: "201", ApplicationId: "301", SinceTime: "not-a-time",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected InvalidArgument for bad sinceTime, got %v", err)
	}

	// Live pod logs and pod list map through cleanly.
	reader.resp = &platformv1.WorkerRuntimeLogResponse{
		Content:   []byte("2026-12-25T12:00:00Z ok\n"),
		Truncated: true,
		PodName:   "web-default-0",
		PodUid:    "pod-uid-0",
		Container: "app",
		ReleaseId: "rel-1",
		Pods: []*platformv1.RuntimePodInfo{
			{Name: "web-default-0", Uid: "pod-uid-0", Phase: "Running", Ready: true, RestartCount: 1, Container: "app", ReleaseId: "rel-1", StartedAt: "2026-12-25T11:00:00Z"},
		},
	}
	liveResp, err := h.GetRuntimeLogs(ctx, connect.NewRequest(&platformv1.GetRuntimeLogsRequest{
		WorkspaceId: "201", ApplicationId: "301", TailLines: 100, Previous: true,
	}))
	if err != nil {
		t.Fatalf("live GetRuntimeLogs failed: %v", err)
	}
	if reader.lastCID != cluster.ID || !reader.lastReq.Timestamps || !reader.lastReq.Previous || reader.lastReq.DeploymentSlot != "default" {
		t.Fatalf("unexpected wire request: cid=%s req=%+v", reader.lastCID, reader.lastReq)
	}
	if string(liveResp.Msg.Content) != "2026-12-25T12:00:00Z ok\n" || !liveResp.Msg.Truncated || len(liveResp.Msg.Pods) != 1 || liveResp.Msg.Pods[0].Name != "web-default-0" {
		t.Fatalf("unexpected live response: %+v", liveResp.Msg)
	}

	// Error code mapping.
	for code, want := range map[string]connect.Code{
		"INVALID_ARGUMENT": connect.CodeInvalidArgument,
		"FORBIDDEN":        connect.CodePermissionDenied,
		"NOT_FOUND":        connect.CodeNotFound,
		"UNAVAILABLE":      connect.CodeUnavailable,
		"OTHER":            connect.CodeUnavailable,
	} {
		reader.resp = &platformv1.WorkerRuntimeLogResponse{ErrorCode: code}
		reader.err = nil
		_, err := h.GetRuntimeLogs(ctx, connect.NewRequest(&platformv1.GetRuntimeLogsRequest{
			WorkspaceId: "201", ApplicationId: "301",
		}))
		if connect.CodeOf(err) != want {
			t.Fatalf("errorCode %s -> got %v, want %v", code, connect.CodeOf(err), want)
		}
	}

	// Offline worker error maps to Unavailable.
	reader.resp = nil
	reader.err = errors.New("worker offline")
	if _, err := h.GetRuntimeLogs(ctx, connect.NewRequest(&platformv1.GetRuntimeLogsRequest{
		WorkspaceId: "201", ApplicationId: "301",
	})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("offline worker -> got %v, want Unavailable", connect.CodeOf(err))
	}

	// Nil RuntimeLogs reader maps to Unavailable.
	nilHandler := &DeploymentHandler{Service: deploySvc, Log: zap.NewNop()}
	if _, err := nilHandler.GetRuntimeLogs(ctx, connect.NewRequest(&platformv1.GetRuntimeLogsRequest{
		WorkspaceId: "201", ApplicationId: "301",
	})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("nil reader -> got %v, want Unavailable", connect.CodeOf(err))
	}

	// ListRuntimePods returns pods under runtime:read through the dedicated
	// worker pod-listing call without reading any log bytes.
	reader.podsResp = &platformv1.WorkerRuntimePodsResponse{
		Pods: []*platformv1.RuntimePodInfo{
			{Name: "web-default-0", Uid: "pod-uid-0", Phase: "Running", Ready: true, RestartCount: 0, Container: "app", ReleaseId: "rel-1", StartedAt: "2026-12-25T11:00:00Z"},
		},
	}
	reader.err = nil
	podsResp, err := h.ListRuntimePods(ctx, connect.NewRequest(&platformv1.ListRuntimePodsRequest{
		WorkspaceId: "201", ApplicationId: "301",
	}))
	if err != nil {
		t.Fatalf("ListRuntimePods failed: %v", err)
	}
	if reader.lastPodsReq == nil || reader.lastPodsReq.DeploymentName != "web-default" || reader.lastPodsReq.DeploymentSlot != "default" || reader.lastPodsReq.Namespace == "" || reader.lastPodsReq.WorkspaceId != "201" || reader.lastPodsReq.ApplicationId != "301" {
		t.Fatalf("unexpected ListRuntimePods wire request: %+v", reader.lastPodsReq)
	}
	if len(podsResp.Msg.Pods) != 1 || podsResp.Msg.Pods[0].Name != "web-default-0" {
		t.Fatalf("unexpected ListRuntimePods result: pods=%+v", podsResp.Msg.Pods)
	}

	// ListRuntimePods still returns discovered pods when worker reports NOT_FOUND while listing.
	reader.podsResp = &platformv1.WorkerRuntimePodsResponse{
		ErrorCode: "NOT_FOUND",
		Pods: []*platformv1.RuntimePodInfo{
			{Name: "web-default-1", Uid: "pod-uid-1", Phase: "Pending", Ready: false},
		},
	}
	podsResp, err = h.ListRuntimePods(ctx, connect.NewRequest(&platformv1.ListRuntimePodsRequest{
		WorkspaceId: "201", ApplicationId: "301",
	}))
	if err != nil || len(podsResp.Msg.Pods) != 1 || podsResp.Msg.Pods[0].Name != "web-default-1" {
		t.Fatalf("ListRuntimePods should keep pods on NOT_FOUND: pods=%+v err=%v", podsResp, err)
	}

	// Nil reader returns Unavailable for ListRuntimePods as well.
	if _, err := nilHandler.ListRuntimePods(ctx, connect.NewRequest(&platformv1.ListRuntimePodsRequest{
		WorkspaceId: "201", ApplicationId: "301",
	})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("nil reader ListRuntimePods -> got %v, want Unavailable", connect.CodeOf(err))
	}
}

// newPodsFixture provisions the workspace, application, cluster/environment,
// and a deployed default slot whose runtime state carries serving/desired
// release pointers, returning the handler, stub reader, and cluster.
func newPodsFixture(t *testing.T) (*DeploymentHandler, *stubRuntimeLogReader, *deployment.Service, *gorm.DB, string, string) {
	t.Helper()
	db := testkit.OpenDatabase(t)
	for _, row := range []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: "103", Username: "viewer", PasswordHash: "hash"},
		&model.User{ID: "104", Username: "developer", PasswordHash: "hash"},
		&model.Workspace{ID: "201", Name: "Alpha", Slug: "alpha"},
		&model.WorkspaceMember{WorkspaceID: "201", UserID: "103", Role: "member"},
		&model.WorkspaceMember{WorkspaceID: "201", UserID: "104", Role: "member"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "web", DeployMode: "IMAGE"},
		&model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "103", Role: "viewer"},
		&model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "104", Role: "developer"},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	invSvc := inventory.NewService(db, access, box)
	cfgSvc := runtimeconfigdomain.NewService(db, access, box)
	buildSvc := build.NewService(db, access, cfgSvc)
	deploySvc := deployment.NewService(db, access, cfgSvc, buildSvc, noopDeployVerifier{})
	appSvc := application.NewService(db, access, deploySvc, buildSvc).WithConfigCloner(cfgSvc)

	root := authorization.Principal{UserID: "101", AuthVersion: 1}
	ctx := authorization.WithPrincipal(context.Background(), root)
	cluster, err := invSvc.CreateCluster(ctx, root, inventory.ClusterInput{Name: "C1", WorkerID: "w1", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := invSvc.CreateRegistry(ctx, root, inventory.RegistryInput{
		Name: "R1", URL: "https://registry.example.com", RepositoryPrefix: "org", Username: "u", Password: "p",
	})
	if err != nil {
		t.Fatal(err)
	}
	markClusterAndRegistryReady(t, db, cluster.ID, "cluster-uid-1", reg.ID)
	invH := &InventoryHandler{Service: invSvc, Log: zap.NewNop()}
	envResp, err := invH.CreateEnvironment(ctx, connect.NewRequest(&platformv1.CreateEnvironmentRequest{
		Slug: "prod", Name: "Production", ClusterIds: []string{cluster.ID},
		DefaultClusterId: cluster.ID, RegistryId: reg.ID, BaseDomain: "prod.example.com", IsDefault: true,
	}))
	if err != nil {
		t.Fatal(err)
	}
	envID := envResp.Msg.GetEnvironment().Id
	if _, err := appSvc.EnableEnvironment(ctx, root, "201", "301", envID); err != nil {
		t.Fatal(err)
	}
	var deploymentID string
	if err := db.Raw(`SELECT id FROM application_deployments WHERE workspace_id = 201 AND application_id = 301 AND environment_id = ? AND slug = 'default'`, envID).Scan(&deploymentID).Error; err != nil || deploymentID == "" {
		t.Fatalf("resolve default deployment id = %q, err = %v", deploymentID, err)
	}
	if err := db.Exec(`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_name, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, observed_state, deployment_id, desired_release_id, serving_release_id) VALUES (201, 301, ?, 'default', ?, 'w1', 'cluster-uid-1', 1, 'HTTP', 'web-axk101.prod.example.com', 'RUNNING', ?, 9001, 9002)`, envID, cluster.ID, deploymentID).Error; err != nil {
		t.Fatal(err)
	}
	reader := &stubRuntimeLogReader{}
	h := &DeploymentHandler{Service: deploySvc, RuntimeLogs: reader, Log: zap.NewNop()}
	return h, reader, deploySvc, db, cluster.ID, envID
}

// TestDeploymentHandlerListRuntimePodsRichFields verifies the full 1-32 field
// projection, the is_current_release computation against desired/serving
// releases, response envelope fields, and zero namespace leakage.
func TestDeploymentHandlerListRuntimePodsRichFields(t *testing.T) {
	h, reader, _, _, clusterID, _ := newPodsFixture(t)
	root := authorization.Principal{UserID: "101", AuthVersion: 1}
	ctx := authorization.WithPrincipal(context.Background(), root)
	usage := int64(42)
	reader.podsResp = &platformv1.WorkerRuntimePodsResponse{
		Pods: []*platformv1.RuntimePodInfo{
			{
				Name: "web-default-0", Uid: "pod-uid-0", Phase: "Running", Ready: true, RestartCount: 1,
				Container: "app", ReleaseId: "9001", StartedAt: "2026-12-25T11:00:00Z",
				NodeName: "node-a", Zone: "zone-1", PodIp: "10.0.0.5", HostIp: "10.0.0.1",
				Image: "nginx:1.27", ImageId: "sha256:abc", Deleting: false, ServingTraffic: true,
				Generation: "7", StatusReason: "Running", StatusMessage: "ok",
				LastTerminationReason: "Completed", LastTerminationExitCode: 0, LastTerminatedAt: "2026-12-25T10:00:00Z",
				CreatedAt:       "2026-12-25T09:00:00Z",
				CpuRequestMilli: 100, CpuLimitMilli: 2000, MemoryRequestMib: 128, MemoryLimitMib: 2048,
				CpuUsageMilli: &usage, MemoryWorkingSetBytes: nil, MetricsCollectedAt: "2026-12-25T12:00:00Z",
				Conditions: []*platformv1.RuntimePodCondition{{Type: "Ready", Status: "True", Reason: "Ready", Message: "", LastTransitionTime: "2026-12-25T11:05:00Z"}},
				Containers: []*platformv1.RuntimePodContainer{{Name: "app", Init: false, Ready: true, RestartCount: 1, Image: "nginx:1.27", ImageId: "sha256:abc", State: "running"}},
			},
			{Name: "web-default-1", Uid: "pod-uid-1", Phase: "Running", Ready: true, ReleaseId: "9002"},
		},
	}
	resp, err := h.ListRuntimePods(ctx, connect.NewRequest(&platformv1.ListRuntimePodsRequest{WorkspaceId: "201", ApplicationId: "301"}))
	if err != nil {
		t.Fatalf("ListRuntimePods failed: %v", err)
	}
	msg := resp.Msg
	if msg.ClusterId != clusterID || msg.ClusterName != "C1" || msg.WorkloadName != "web-default" || msg.ServingReleaseId != "9002" || msg.DesiredReleaseId != "9001" {
		t.Fatalf("envelope mismatch: %+v", msg)
	}
	if len(msg.Pods) != 2 {
		t.Fatalf("pod count = %d", len(msg.Pods))
	}
	rich := msg.Pods[0]
	if !rich.IsCurrentRelease || rich.NodeName != "node-a" || rich.Zone != "zone-1" || rich.PodIp != "10.0.0.5" || rich.HostIp != "10.0.0.1" || rich.Image != "nginx:1.27" || rich.ImageId != "sha256:abc" || rich.ServingTraffic != true || rich.Generation != "7" || rich.LastTerminationExitCode != 0 || rich.CreatedAt != "2026-12-25T09:00:00Z" {
		t.Fatalf("rich pod mismatch: %+v", rich)
	}
	if rich.CpuRequestMilli != 100 || rich.CpuLimitMilli != 2000 || rich.MemoryRequestMib != 128 || rich.MemoryLimitMib != 2048 {
		t.Fatalf("resource fields mismatch: %+v", rich)
	}
	// nil vs 0 must be preserved: sampled CPU stays a pointer, unsampled memory stays nil.
	if rich.CpuUsageMilli == nil || *rich.CpuUsageMilli != 42 || rich.MemoryWorkingSetBytes != nil {
		t.Fatalf("optional usage mismatch: cpu=%v mem=%v", rich.CpuUsageMilli, rich.MemoryWorkingSetBytes)
	}
	if len(rich.Conditions) != 1 || rich.Conditions[0].Type != "Ready" || rich.Conditions[0].Status != "True" || rich.Conditions[0].LastTransitionTime != "2026-12-25T11:05:00Z" {
		t.Fatalf("conditions mismatch: %+v", rich.Conditions)
	}
	if len(rich.Containers) != 1 || rich.Containers[0].Name != "app" || rich.Containers[0].Ready != true || rich.Containers[0].RestartCount != 1 {
		t.Fatalf("containers mismatch: %+v", rich.Containers)
	}
	// The second pod runs the still-serving release while the desired release
	// is rolling out: not current.
	if msg.Pods[1].IsCurrentRelease {
		t.Fatalf("serving-release pod must not be current while desired differs: %+v", msg.Pods[1])
	}
	// namespace never appears in the public response payload.
	data, err := protojson.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "namespace") {
		t.Fatalf("response leaks namespace: %s", data)
	}

	// Nil reader maps to Unavailable.
	nilHandler := &DeploymentHandler{Service: h.Service, Log: zap.NewNop()}
	if _, err := nilHandler.ListRuntimePods(ctx, connect.NewRequest(&platformv1.ListRuntimePodsRequest{WorkspaceId: "201", ApplicationId: "301"})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("nil reader -> got %v, want Unavailable", connect.CodeOf(err))
	}
}

func TestDeploymentHandlerListRuntimePodEvents(t *testing.T) {
	h, reader, _, _, clusterID, envID := newPodsFixture(t)
	root := authorization.Principal{UserID: "101", AuthVersion: 1}
	ctx := authorization.WithPrincipal(context.Background(), root)

	// Validation: malformed pod name and negative limit map to InvalidArgument.
	if _, err := h.ListRuntimePodEvents(ctx, connect.NewRequest(&platformv1.ListRuntimePodEventsRequest{WorkspaceId: "201", ApplicationId: "301", PodName: "../evil"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad pod name -> %v, want InvalidArgument", connect.CodeOf(err))
	}
	if _, err := h.ListRuntimePodEvents(ctx, connect.NewRequest(&platformv1.ListRuntimePodEventsRequest{WorkspaceId: "201", ApplicationId: "301", PodName: "web-default-0", Limit: -1})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("negative limit -> %v, want InvalidArgument", connect.CodeOf(err))
	}

	// Round trip maps the worker event payload cleanly.
	reader.eventsResp = &platformv1.WorkerRuntimePodEventsResponse{
		PodName: "web-default-0", PodUid: "pod-uid-0", Truncated: true,
		Events: []*platformv1.RuntimePodEventInfo{
			{Type: "Warning", Reason: "BackOff", Message: "back-off restarting", Count: 3, FirstTimestamp: "2026-12-25T11:00:00Z", LastTimestamp: "2026-12-25T12:00:00Z", SourceComponent: "kubelet", InvolvedFieldPath: "spec.containers{app}"},
		},
	}
	resp, err := h.ListRuntimePodEvents(ctx, connect.NewRequest(&platformv1.ListRuntimePodEventsRequest{WorkspaceId: "201", ApplicationId: "301", EnvironmentId: envID, PodName: "web-default-0", Limit: 50}))
	if err != nil {
		t.Fatalf("ListRuntimePodEvents failed: %v", err)
	}
	if reader.lastCID != clusterID || reader.lastEventsReq.Namespace == "" || reader.lastEventsReq.DeploymentSlot != "default" || reader.lastEventsReq.PodName != "web-default-0" || reader.lastEventsReq.Limit != 50 || reader.lastEventsReq.WorkspaceId != "201" || reader.lastEventsReq.ApplicationId != "301" {
		t.Fatalf("unexpected events wire request: cid=%s req=%+v", reader.lastCID, reader.lastEventsReq)
	}
	if resp.Msg.PodName != "web-default-0" || resp.Msg.PodUid != "pod-uid-0" || !resp.Msg.Truncated || len(resp.Msg.Events) != 1 || resp.Msg.Events[0].Reason != "BackOff" || resp.Msg.Events[0].Count != 3 || resp.Msg.Events[0].SourceComponent != "kubelet" {
		t.Fatalf("unexpected events response: %+v", resp.Msg)
	}
	data, err := protojson.Marshal(resp.Msg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "namespace") {
		t.Fatalf("events response leaks namespace: %s", data)
	}

	// Worker error codes map cleanly.
	for code, want := range map[string]connect.Code{
		"INVALID_ARGUMENT": connect.CodeInvalidArgument,
		"FORBIDDEN":        connect.CodePermissionDenied,
		"NOT_FOUND":        connect.CodeNotFound,
		"OTHER":            connect.CodeUnavailable,
	} {
		reader.eventsResp = &platformv1.WorkerRuntimePodEventsResponse{ErrorCode: code}
		if _, err := h.ListRuntimePodEvents(ctx, connect.NewRequest(&platformv1.ListRuntimePodEventsRequest{WorkspaceId: "201", ApplicationId: "301", PodName: "web-default-0"})); connect.CodeOf(err) != want {
			t.Fatalf("events errorCode %s -> got %v, want %v", code, connect.CodeOf(err), want)
		}
	}
	// Offline worker maps to Unavailable.
	reader.eventsResp = nil
	reader.err = errors.New("worker offline")
	if _, err := h.ListRuntimePodEvents(ctx, connect.NewRequest(&platformv1.ListRuntimePodEventsRequest{WorkspaceId: "201", ApplicationId: "301", PodName: "web-default-0"})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("offline worker -> %v, want Unavailable", connect.CodeOf(err))
	}
	reader.err = nil

	// Viewer (runtime:read granted) may read events; a non-member is denied.
	viewerCtx := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: "103", AuthVersion: 1})
	reader.eventsResp = &platformv1.WorkerRuntimePodEventsResponse{PodName: "web-default-0"}
	if _, err := h.ListRuntimePodEvents(viewerCtx, connect.NewRequest(&platformv1.ListRuntimePodEventsRequest{WorkspaceId: "201", ApplicationId: "301", PodName: "web-default-0"})); err != nil {
		t.Fatalf("viewer events = %v", err)
	}
	ghostCtx := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: "ghost", AuthVersion: 1})
	if _, err := h.ListRuntimePodEvents(ghostCtx, connect.NewRequest(&platformv1.ListRuntimePodEventsRequest{WorkspaceId: "201", ApplicationId: "301", PodName: "web-default-0"})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("ghost events -> %v, want Unauthenticated", connect.CodeOf(err))
	}
}
func TestDeploymentHandlerRestartRuntimePod(t *testing.T) {
	h, reader, _, db, _, _ := newPodsFixture(t)
	root := authorization.Principal{UserID: "101", AuthVersion: 1}
	ctx := authorization.WithPrincipal(context.Background(), root)
	viewerCtx := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: "103", AuthVersion: 1})
	developerCtx := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: "104", AuthVersion: 1})

	// Validation failures map to InvalidArgument.
	if _, err := h.RestartRuntimePod(ctx, connect.NewRequest(&platformv1.RestartRuntimePodRequest{WorkspaceId: "201", ApplicationId: "301", PodName: "bad name!"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad pod name -> %v, want InvalidArgument", connect.CodeOf(err))
	}
	if _, err := h.RestartRuntimePod(ctx, connect.NewRequest(&platformv1.RestartRuntimePodRequest{WorkspaceId: "201", ApplicationId: "301", PodName: "web-default-0", PodUid: strings.Repeat("u", 129)})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("oversized pod uid -> %v, want InvalidArgument", connect.CodeOf(err))
	}

	// Viewer lacks deployment:write and is denied before any worker call.
	if _, err := h.RestartRuntimePod(viewerCtx, connect.NewRequest(&platformv1.RestartRuntimePodRequest{WorkspaceId: "201", ApplicationId: "301", PodName: "web-default-0"})); err == nil {
		t.Fatalf("viewer restart must be denied, got %v", connect.CodeOf(err))
	}
	if reader.lastRestartReq != nil {
		t.Fatal("viewer restart must not reach the worker")
	}

	// Developer restart succeeds and writes the audit row.
	reader.restartResp = &platformv1.WorkerRuntimePodRestartResponse{PodName: "web-default-0", PodUid: "pod-uid-0"}
	resp, err := h.RestartRuntimePod(developerCtx, connect.NewRequest(&platformv1.RestartRuntimePodRequest{WorkspaceId: "201", ApplicationId: "301", PodName: "web-default-0", PodUid: "pod-uid-0"}))
	if err != nil {
		t.Fatalf("developer restart failed: %v", err)
	}
	if resp.Msg.PodName != "web-default-0" || resp.Msg.PodUid != "pod-uid-0" {
		t.Fatalf("unexpected restart response: %+v", resp.Msg)
	}
	if reader.lastRestartReq == nil || reader.lastRestartReq.Namespace == "" || reader.lastRestartReq.DeploymentSlot != "default" || reader.lastRestartReq.PodName != "web-default-0" || reader.lastRestartReq.PodUid != "pod-uid-0" {
		t.Fatalf("unexpected restart wire request: %+v", reader.lastRestartReq)
	}
	var row struct {
		ActorID    string
		ObjectType string
		ObjectID   string
		Metadata   string
	}
	if err := db.Raw(`SELECT actor_id, object_type, object_id, metadata::text AS metadata FROM audit_events WHERE action = 'application.runtime.pod_restart'`).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	var meta map[string]string
	if err := json.Unmarshal([]byte(row.Metadata), &meta); err != nil {
		t.Fatalf("unmarshal audit metadata %q: %v", row.Metadata, err)
	}
	if row.ObjectType != "runtime_pod" || row.ObjectID != "web-default-0" || row.ActorID != "104" || meta["pod_uid"] != "pod-uid-0" || meta["pod_name"] != "web-default-0" {
		t.Fatalf("audit row mismatch: %+v meta=%+v", row, meta)
	}

	// UID precondition conflict maps to Aborted and writes no audit row.
	reader.restartResp = &platformv1.WorkerRuntimePodRestartResponse{ErrorCode: "CONFLICT", Message: "pod uid mismatch"}
	if _, err := h.RestartRuntimePod(developerCtx, connect.NewRequest(&platformv1.RestartRuntimePodRequest{WorkspaceId: "201", ApplicationId: "301", PodName: "web-default-0", PodUid: "stale-uid"})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("uid conflict -> %v, want Aborted", connect.CodeOf(err))
	}
	var auditCount int64
	if err := db.Raw(`SELECT COUNT(*) FROM audit_events WHERE action = 'application.runtime.pod_restart'`).Scan(&auditCount).Error; err != nil {
		t.Fatal(err)
	}
	if auditCount != 1 {
		t.Fatalf("conflict must not write an audit row, got count=%d", auditCount)
	}
	// Worker error code mapping.
	for code, want := range map[string]connect.Code{
		"INVALID_ARGUMENT": connect.CodeInvalidArgument,
		"FORBIDDEN":        connect.CodePermissionDenied,
		"NOT_FOUND":        connect.CodeNotFound,
		"OTHER":            connect.CodeUnavailable,
	} {
		reader.restartResp = &platformv1.WorkerRuntimePodRestartResponse{ErrorCode: code}
		if _, err := h.RestartRuntimePod(developerCtx, connect.NewRequest(&platformv1.RestartRuntimePodRequest{WorkspaceId: "201", ApplicationId: "301", PodName: "web-default-0"})); connect.CodeOf(err) != want {
			t.Fatalf("restart errorCode %s -> got %v, want %v", code, connect.CodeOf(err), want)
		}
	}

	// Undeployed application maps to FailedPrecondition without a worker call.
	db2 := testkit.OpenDatabase(t)
	for _, rowAny := range []any{
		&model.User{ID: "101", Username: "root2", PasswordHash: "hash", InstanceAdmin: true},
		&model.Workspace{ID: "201", Name: "Alpha2", Slug: "alpha2"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "web2", DeployMode: "IMAGE"},
	} {
		if err := db2.Create(rowAny).Error; err != nil {
			t.Fatal(err)
		}
	}
	access2, err := authorization.NewAccess(db2)
	if err != nil {
		t.Fatal(err)
	}
	box2, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{10}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	cfg2 := runtimeconfigdomain.NewService(db2, access2, box2)
	build2 := build.NewService(db2, access2, cfg2)
	deploy2 := deployment.NewService(db2, access2, cfg2, build2, noopDeployVerifier{})
	freshHandler := &DeploymentHandler{Service: deploy2, RuntimeLogs: reader, Log: zap.NewNop()}
	freshCtx := authorization.WithPrincipal(context.Background(), root)
	if _, err := freshHandler.RestartRuntimePod(freshCtx, connect.NewRequest(&platformv1.RestartRuntimePodRequest{WorkspaceId: "201", ApplicationId: "301", PodName: "web-default-0"})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("undeployed restart -> %v, want FailedPrecondition", connect.CodeOf(err))
	}
}

func TestDeploymentHandlerGetRuntimeMetricsPodUID(t *testing.T) {
	h, _, _, _, _, _ := newPodsFixture(t)
	root := authorization.Principal{UserID: "101", AuthVersion: 1}
	ctx := authorization.WithPrincipal(context.Background(), root)
	// An oversized pod_uid is rejected by the domain before any store query.
	if _, err := h.GetRuntimeMetrics(ctx, connect.NewRequest(&platformv1.GetRuntimeMetricsRequest{WorkspaceId: "201", ApplicationId: "301", PodUid: strings.Repeat("u", 129)})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("oversized pod_uid -> %v, want InvalidArgument", connect.CodeOf(err))
	}
	// A normal pod_uid drilldown succeeds against the empty metric store.
	resp, err := h.GetRuntimeMetrics(ctx, connect.NewRequest(&platformv1.GetRuntimeMetricsRequest{WorkspaceId: "201", ApplicationId: "301", PodUid: "pod-uid-0"}))
	if err != nil {
		t.Fatalf("GetRuntimeMetrics with pod_uid failed: %v", err)
	}
	if len(resp.Msg.Samples) != 0 {
		t.Fatalf("unexpected samples: %+v", resp.Msg.Samples)
	}
}

func TestDeploymentHandlerHookStatusAndLogs(t *testing.T) {
	h, reader, _, db, clusterID, envID := newPodsFixture(t)
	root := authorization.Principal{UserID: "101", AuthVersion: 1}
	ctx := authorization.WithPrincipal(context.Background(), root)

	// Seed a release + operation belonging to the deployed default slot.
	var deploymentID string
	if err := db.Raw(`SELECT id FROM application_deployments WHERE workspace_id = 201 AND application_id = 301 AND environment_id = ? AND slug = 'default'`, envID).Scan(&deploymentID).Error; err != nil || deploymentID == "" {
		t.Fatalf("resolve default deployment id = %q, err = %v", deploymentID, err)
	}
	placement := `{"workspaceId":"201","applicationId":"301","clusterId":"` + clusterID + `","workerId":"w1","clusterUid":"cluster-uid-1","policyRevision":1,"runtimeType":"HTTP","defaultDomain":"web-axk101.prod.example.com"}`
	if err := db.Exec(`INSERT INTO application_releases (id, workspace_id, application_id, environment_id, deployment_id, deployment_name, runtime_config_revision, repository, digest, platform, image_ref, replicas, placement_snapshot, domains, source, auto_recovery_enabled, created_by) VALUES (9010, 201, 301, ?, ?, 'default', 1, 'docker.io/library/nginx', 'sha256:0000000000000000000000000000000000000000000000000000000000000001', 'linux/amd64', 'nginx:alpine', 1, ?::jsonb, '[]'::jsonb, 'DEPLOY', false, 101)`, envID, deploymentID, placement).Error; err != nil {
		t.Fatalf("seed release: %v", err)
	}
	if err := db.Exec(`INSERT INTO deployment_operations (id, workspace_id, application_id, environment_id, deployment_id, deployment_name, release_id, generation, action, state, next_dispatch_at, created_by) VALUES (9020, 201, 301, ?, ?, 'default', 9010, 1, 'DEPLOY', 'SUCCEEDED', NOW(), 101)`, envID, deploymentID).Error; err != nil {
		t.Fatalf("seed operation: %v", err)
	}
	opID := "9020"

	// Without hook state, GetDeployment leaves hook fields empty and hook logs report unavailable.
	plain, err := h.GetDeployment(ctx, connect.NewRequest(&platformv1.GetDeploymentRequest{
		WorkspaceId: "201", ApplicationId: "301", OperationId: opID,
	}))
	if err != nil {
		t.Fatalf("GetDeployment: %v", err)
	}
	if plain.Msg.Deployment.Operation.HookState != "" || plain.Msg.Deployment.Operation.HookJobName != "" {
		t.Fatalf("unexpected hook fields on plain op: %+v", plain.Msg.Deployment.Operation)
	}
	noHookLogs, err := h.GetDeploymentHookLogs(ctx, connect.NewRequest(&platformv1.GetDeploymentHookLogsRequest{
		WorkspaceId: "201", ApplicationId: "301", OperationId: opID,
	}))
	if err != nil || noHookLogs.Msg.Available {
		t.Fatalf("expected unavailable hook logs for plain op, got (%+v, %v)", noHookLogs, err)
	}

	// Populate hook state + UID and verify GetDeployment + GetDeploymentHookLogs round-trip.
	if err := db.Table("deployment_operations").Where("id = ?", opID).Updates(map[string]any{
		"hook_state":   deployment.HookStateSucceeded,
		"hook_job_uid": "hook-job-uid-99",
	}).Error; err != nil {
		t.Fatalf("update hook fields: %v", err)
	}
	got, err := h.GetDeployment(ctx, connect.NewRequest(&platformv1.GetDeploymentRequest{
		WorkspaceId: "201", ApplicationId: "301", OperationId: opID,
	}))
	if err != nil {
		t.Fatalf("GetDeployment with hook: %v", err)
	}
	opMsg := got.Msg.Deployment.Operation
	if opMsg.HookState != deployment.HookStateSucceeded || opMsg.HookJobUid != "hook-job-uid-99" || !strings.HasPrefix(opMsg.HookJobName, "yh-") {
		t.Fatalf("unexpected hook fields: %+v", opMsg)
	}

	reader.resp = &platformv1.WorkerRuntimeLogResponse{
		Content:             []byte("migration applied\n"),
		PodName:             opMsg.HookJobName + "-xyz",
		PodUid:              "hook-pod-uid-1",
		Container:           "app",
		VerifiedOperationId: 9020,
		VerifiedHookJobUid:  "hook-job-uid-99",
	}
	logsResp, err := h.GetDeploymentHookLogs(ctx, connect.NewRequest(&platformv1.GetDeploymentHookLogsRequest{
		WorkspaceId: "201", ApplicationId: "301", OperationId: opID, TailLines: 100,
	}))
	if err != nil {
		t.Fatalf("GetDeploymentHookLogs: %v", err)
	}
	if !logsResp.Msg.Available || string(logsResp.Msg.Content) != "migration applied\n" || logsResp.Msg.JobName != opMsg.HookJobName {
		t.Fatalf("unexpected hook logs resp: %+v", logsResp.Msg)
	}
	if reader.lastReq == nil || reader.lastReq.HookJobName != opMsg.HookJobName || reader.lastReq.HookJobUid != "hook-job-uid-99" || reader.lastReq.OperationId != opID {
		t.Fatalf("worker log request missing hook filter: %+v", reader.lastReq)
	}

	// Legacy worker response lacking verified proof or disagreeing on UID/operation MUST fail closed without exposing Content.
	for name, badResp := range map[string]*platformv1.WorkerRuntimeLogResponse{
		"legacy_missing_proof": {Content: []byte("SECRET_APP_LOG"), PodName: "app-0"},
		"wrong_op_id":          {Content: []byte("SECRET_APP_LOG"), VerifiedOperationId: 9999, VerifiedHookJobUid: "hook-job-uid-99"},
		"wrong_job_uid":        {Content: []byte("SECRET_APP_LOG"), VerifiedOperationId: 9020, VerifiedHookJobUid: "other-uid"},
	} {
		reader.resp = badResp
		res, err := h.GetDeploymentHookLogs(ctx, connect.NewRequest(&platformv1.GetDeploymentHookLogsRequest{
			WorkspaceId: "201", ApplicationId: "301", OperationId: opID,
		}))
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("%s: got (%+v, %v), want CodeFailedPrecondition", name, res, err)
		}
		if res != nil && len(res.Msg.Content) != 0 {
			t.Fatalf("%s leaked response content: %q", name, string(res.Msg.Content))
		}
	}

	// NOT_FOUND from worker (cleaned-up hook Job/pod) maps cleanly to available=false.
	reader.resp = &platformv1.WorkerRuntimeLogResponse{ErrorCode: "NOT_FOUND"}
	missingResp, err := h.GetDeploymentHookLogs(ctx, connect.NewRequest(&platformv1.GetDeploymentHookLogsRequest{
		WorkspaceId: "201", ApplicationId: "301", OperationId: opID,
	}))
	if err != nil || missingResp.Msg.Available || missingResp.Msg.UnavailableReason == "" {
		t.Fatalf("expected clean unavailable response on NOT_FOUND, got (%+v, %v)", missingResp, err)
	}

	// Invalid operation IDs (non-numeric, BIGINT overflow, zero, negative) must return InvalidArgument without calling worker.
	for _, badOp := range []string{"abc", "999999999999999999999999", "0", "-1"} {
		reader.lastReq = nil
		if _, err := h.Service.ResolveDeploymentHookLogTarget(ctx, root, "201", "301", badOp); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("ResolveDeploymentHookLogTarget(%q): got %v, want ErrInvalid", badOp, err)
		}
		if _, err := h.GetDeploymentHookLogs(ctx, connect.NewRequest(&platformv1.GetDeploymentHookLogsRequest{
			WorkspaceId: "201", ApplicationId: "301", OperationId: badOp,
		})); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("bad operationId %q: got %v, want CodeInvalidArgument", badOp, err)
		}
		if reader.lastReq != nil {
			t.Fatalf("bad operationId %q must never dispatch to worker, got %+v", badOp, reader.lastReq)
		}
	}
	// Valid-format but missing operation ID returns NotFound without calling worker.
	reader.lastReq = nil
	if _, err := h.GetDeploymentHookLogs(ctx, connect.NewRequest(&platformv1.GetDeploymentHookLogsRequest{
		WorkspaceId: "201", ApplicationId: "301", OperationId: "999999",
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("missing operationId: got %v, want CodeNotFound", err)
	}
	if reader.lastReq != nil {
		t.Fatalf("missing operationId must never dispatch to worker, got %+v", reader.lastReq)
	}

	// Missing environment must fail closed and never fall back to prod namespace or call worker.
	reader.lastReq = nil
	if err := db.Exec(`DELETE FROM environments WHERE id = ?`, envID).Error; err != nil {
		t.Fatalf("delete env: %v", err)
	}
	if _, err := h.GetDeploymentHookLogs(ctx, connect.NewRequest(&platformv1.GetDeploymentHookLogsRequest{
		WorkspaceId: "201", ApplicationId: "301", OperationId: opID,
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("missing env should return NotFound, got %v", err)
	}
	if reader.lastReq != nil {
		t.Fatalf("missing env must never dispatch to worker, got %+v", reader.lastReq)
	}
}
