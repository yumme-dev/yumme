package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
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
)

type stubRuntimeLogReader struct {
	resp    *platformv1.WorkerRuntimeLogResponse
	err     error
	lastCID string
	lastReq *platformv1.WorkerRuntimeLogRequest
}

func (s *stubRuntimeLogReader) ReadRuntimeLogs(_ context.Context, clusterID string, req *platformv1.WorkerRuntimeLogRequest) (*platformv1.WorkerRuntimeLogResponse, error) {
	s.lastCID = clusterID
	s.lastReq = req
	return s.resp, s.err
}

func TestDeploymentHandlerGetRuntimeLogs(t *testing.T) {
	db := testkit.OpenDatabase(t)
	for _, row := range []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.Workspace{ID: "201", Name: "Alpha", Slug: "alpha"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "web", AddressSuffix: "axk101", DeployMode: "IMAGE"},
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
	buildSvc := build.NewService(db, access, invSvc, cfgSvc)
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
	if err := db.Exec(`INSERT INTO application_runtime_states(workspace_id, application_id, environment_id, deployment_name, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, observed_state)
		VALUES(201, 301, ?, 'default', ?, 'w1', 'cluster-uid-1', 1, 'HTTP', 'web-axk101.prod.example.com', 'RUNNING')`, envResp.Msg.GetEnvironment().Id, cluster.ID).Error; err != nil {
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

	// ListRuntimePods returns pods under runtime:read without forwarding log content.
	reader.resp = &platformv1.WorkerRuntimeLogResponse{
		Content: []byte("secret log line\n"),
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
	if reader.lastReq.TailLines != 1 || len(podsResp.Msg.Pods) != 1 || podsResp.Msg.Pods[0].Name != "web-default-0" {
		t.Fatalf("unexpected ListRuntimePods result: req=%+v pods=%+v", reader.lastReq, podsResp.Msg.Pods)
	}

	// ListRuntimePods still returns discovered pods when worker reports NOT_FOUND while fetching logs.
	reader.resp = &platformv1.WorkerRuntimeLogResponse{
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
