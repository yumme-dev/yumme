package transport

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/oauth"
	"github.com/yumme-dev/yumme/internal/domains/session"
	"github.com/yumme-dev/yumme/internal/domains/workspace"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type stubUsernameResolver struct {
	names map[string]string
	err   error
}

func (s stubUsernameResolver) ResolveUsernames(context.Context, []string) (map[string]string, error) {
	return s.names, s.err
}

type stubSummaryProvider struct {
	err error
}

func (s stubSummaryProvider) EnrichApplications(_ context.Context, _ string, apps []application.View) (map[string]*platformv1.ApplicationRuntimeSummary, error) {
	if s.err != nil {
		return nil, s.err
	}
	out := make(map[string]*platformv1.ApplicationRuntimeSummary, len(apps))
	for _, a := range apps {
		out[a.ID] = &platformv1.ApplicationRuntimeSummary{ObservedState: "NOT_DEPLOYED"}
	}
	return out, nil
}

func writeTestCA(t *testing.T) (certPath, keyPath string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-worker-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(5 * 365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath = filepath.Join(dir, "ca.crt")
	keyPath = filepath.Join(dir, "ca.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func TestInventoryHandlerFullSurface(t *testing.T) {
	db := testkit.OpenDatabase(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{51}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	admin := &model.User{Username: "inv-admin", PasswordHash: "hash", InstanceAdmin: true}
	if err := db.Create(admin).Error; err != nil {
		t.Fatal(err)
	}
	svc := inventory.NewService(db, access, box)
	h := &InventoryHandler{Service: svc, Log: zap.NewNop()}
	if path, handler := NewInventoryHandler(svc, zap.NewNop(), ClusterObserver{}); path == "" || handler == nil {
		t.Fatal("NewInventoryHandler returned empty path or nil handler")
	}
	if code := connect.CodeOf(inventoryError(zap.NewNop(), inventory.ErrNotReady)); code != connect.CodeFailedPrecondition {
		t.Fatalf("inventoryError(ErrNotReady) = %v, want FailedPrecondition", code)
	}

	ctx := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: admin.ID, AuthVersion: 1, InstanceAdmin: true})

	// Cluster CRUD and unauthenticated checks.
	if _, err := h.ListClusters(context.Background(), connect.NewRequest(&platformv1.ListClustersRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anon ListClusters got %v", err)
	}
	createdCluster, err := h.CreateCluster(ctx, connect.NewRequest(&platformv1.CreateClusterRequest{Name: "c-one", WorkerId: "w-one", Capacity: 2}))
	if err != nil {
		t.Fatal(err)
	}
	clusterID := createdCluster.Msg.Cluster.Id
	if _, err := h.GetCluster(ctx, connect.NewRequest(&platformv1.GetClusterRequest{ClusterId: clusterID})); err != nil {
		t.Fatal(err)
	}
	if list, err := h.ListClusters(ctx, connect.NewRequest(&platformv1.ListClustersRequest{Limit: 10})); err != nil || len(list.Msg.Clusters) != 1 {
		t.Fatalf("ListClusters = (%+v, %v)", list, err)
	}
	if _, err := h.UpdateCluster(ctx, connect.NewRequest(&platformv1.UpdateClusterRequest{ClusterId: clusterID, Name: "c-one-v2", Status: "ACTIVE", Capacity: 3, ExpectedRevision: 1})); err != nil {
		t.Fatal(err)
	}

	// Registry CRUD and VerifyRegistry error path (no real TLS registry).
	createdReg, err := h.CreateRegistry(ctx, connect.NewRequest(&platformv1.CreateRegistryRequest{Name: "r-one", Url: "https://registry.invalid", RepositoryPrefix: "apps"}))
	if err != nil {
		t.Fatal(err)
	}
	regID := createdReg.Msg.Registry.Id
	if _, err := h.GetRegistry(ctx, connect.NewRequest(&platformv1.GetRegistryRequest{RegistryId: regID})); err != nil {
		t.Fatal(err)
	}
	if list, err := h.ListRegistries(ctx, connect.NewRequest(&platformv1.ListRegistriesRequest{Limit: 10})); err != nil || len(list.Msg.Registries) != 1 {
		t.Fatalf("ListRegistries = (%+v, %v)", list, err)
	}
	if _, err := h.UpdateRegistry(ctx, connect.NewRequest(&platformv1.UpdateRegistryRequest{RegistryId: regID, Name: "r-one-v2", Url: "https://registry.invalid", RepositoryPrefix: "apps", Status: "ACTIVE", ExpectedRevision: 1})); err != nil {
		t.Fatal(err)
	}
	if _, err := h.VerifyRegistry(ctx, connect.NewRequest(&platformv1.VerifyRegistryRequest{RegistryId: regID, ExpectedRevision: 99})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("stale VerifyRegistry got %v, want Aborted", err)
	}

	// Domain TLS secret set/get: unclaimed domain returns NotFound.
	if _, err := h.SetDomainTLSSecret(ctx, connect.NewRequest(&platformv1.SetDomainTLSSecretRequest{Domain: "unclaimed.example.com", SecretName: "tls-sec"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("unclaimed SetDomainTLSSecret got %v, want NotFound", err)
	}

	// ResolveExecution without ready cluster/env returns error.
	if _, err := h.ResolveExecution(ctx, connect.NewRequest(&platformv1.ResolveExecutionRequest{WorkspaceId: "1", ApplicationId: "1", Runtime: true})); err == nil {
		t.Fatal("expected missing workspace/app ResolveExecution to fail")
	}

	// Cluster machines & system components before a default environment exists.
	if res, err := h.ListClusterMachines(ctx, connect.NewRequest(&platformv1.ListClusterMachinesRequest{})); err != nil || res.Msg.Reason == "" {
		t.Fatalf("ListClusterMachines no-cluster = (%+v, %v)", res, err)
	}
	if _, err := h.ListSystemComponents(ctx, connect.NewRequest(&platformv1.ListSystemComponentsRequest{})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("ListSystemComponents disabled got %v, want FailedPrecondition", err)
	}
	h.Observer.SystemStatusEnabled = true
	if res, err := h.ListSystemComponents(ctx, connect.NewRequest(&platformv1.ListSystemComponentsRequest{})); err != nil || res.Msg.Reason == "" {
		t.Fatalf("ListSystemComponents no-cluster = (%+v, %v)", res, err)
	}
	if res, err := h.ReadSystemComponentLogs(ctx, connect.NewRequest(&platformv1.ReadSystemComponentLogsRequest{Namespace: "yumme-system", PodName: "yumme-server-0"})); err != nil || res.Msg.Reason == "" {
		t.Fatalf("ReadSystemComponentLogs no-cluster = (%+v, %v)", res, err)
	}

	// Bind a default environment so domain TLS and observer branches run.
	env, err := svc.CreateEnvironment(ctx, authorization.Principal{UserID: admin.ID, AuthVersion: 1, InstanceAdmin: true}, inventory.CreateEnvironmentInput{
		Slug: "prod", Name: "Prod", DefaultClusterID: clusterID, ClusterIDs: []string{clusterID}, RegistryID: regID, IsDefault: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tlsWS := &model.Workspace{Name: "TLS WS", Slug: "tls-ws"}
	if err := db.Create(tlsWS).Error; err != nil {
		t.Fatal(err)
	}
	tlsApp := &model.Application{WorkspaceID: tlsWS.ID, Name: "tls-app"}
	if err := db.Create(tlsApp).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO application_domain_claims (domain, workspace_id, application_id, environment_id, deployment_id, deployment_name, is_default) VALUES (?, ?, ?, ?, 1, 'default', false)`, "app.example.com", tlsWS.ID, tlsApp.ID, env.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := h.SetDomainTLSSecret(ctx, connect.NewRequest(&platformv1.SetDomainTLSSecretRequest{Domain: "app.example.com", SecretName: "tls-sec"})); err != nil {
		t.Fatal(err)
	}
	gotTLS, err := h.GetDomainTLSSecret(ctx, connect.NewRequest(&platformv1.GetDomainTLSSecretRequest{Domain: "app.example.com"}))
	if err != nil || gotTLS.Msg.Binding.SecretName != "tls-sec" {
		t.Fatalf("GetDomainTLSSecret = (%+v, %v)", gotTLS, err)
	}
	// Nil observer callbacks.
	if res, err := h.ListClusterMachines(ctx, connect.NewRequest(&platformv1.ListClusterMachinesRequest{})); err != nil || !strings.Contains(res.Msg.Reason, "worker 网关") {
		t.Fatalf("nil ReadClusterMachines = (%+v, %v)", res, err)
	}
	if res, err := h.ListSystemComponents(ctx, connect.NewRequest(&platformv1.ListSystemComponentsRequest{})); err != nil || !strings.Contains(res.Msg.Reason, "worker 网关") {
		t.Fatalf("nil ReadSystemComponents = (%+v, %v)", res, err)
	}
	if res, err := h.ReadSystemComponentLogs(ctx, connect.NewRequest(&platformv1.ReadSystemComponentLogsRequest{Namespace: "yumme-system", PodName: "yumme-server-0"})); err != nil || !strings.Contains(res.Msg.Reason, "worker 网关") {
		t.Fatalf("nil ReadSystemComponentLogs = (%+v, %v)", res, err)
	}
	// Invalid namespace/container rejected before relay.
	if _, err := h.ReadSystemComponentLogs(ctx, connect.NewRequest(&platformv1.ReadSystemComponentLogsRequest{Namespace: "kube-evil", PodName: "p"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("disallowed namespace got %v, want InvalidArgument", err)
	}
	if _, err := h.ReadSystemComponentLogs(ctx, connect.NewRequest(&platformv1.ReadSystemComponentLogsRequest{Namespace: "yumme-system", PodName: "yumme-server-0", Container: "BAD CONTAINER!"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid container got %v, want InvalidArgument", err)
	}

	// Report branches: nil, FORBIDDEN, UNAVAILABLE, OK.
	for _, tc := range []struct {
		name   string
		report *platformv1.ClusterMachinesReport
	}{
		{"nil", nil},
		{"forbidden", &platformv1.ClusterMachinesReport{ErrorCode: "FORBIDDEN"}},
		{"unavailable", &platformv1.ClusterMachinesReport{ErrorCode: "UNAVAILABLE"}},
		{"ok", &platformv1.ClusterMachinesReport{Machines: []*platformv1.ClusterMachine{{Name: "node-1"}}}},
	} {
		h.Observer.ReadClusterMachines = func(string) (*platformv1.ClusterMachinesReport, time.Time) {
			return tc.report, time.Now()
		}
		if _, err := h.ListClusterMachines(ctx, connect.NewRequest(&platformv1.ListClusterMachinesRequest{})); err != nil {
			t.Fatalf("ListClusterMachines/%s: %v", tc.name, err)
		}
	}
	for _, tc := range []struct {
		name   string
		report *platformv1.SystemComponentsReport
	}{
		{"nil", nil},
		{"forbidden", &platformv1.SystemComponentsReport{ErrorCode: "FORBIDDEN"}},
		{"unavailable", &platformv1.SystemComponentsReport{ErrorCode: "UNAVAILABLE"}},
		{"ok", &platformv1.SystemComponentsReport{Components: []*platformv1.SystemComponent{{PodName: "yumme-server-0"}}}},
	} {
		h.Observer.ReadSystemComponents = func(string) (*platformv1.SystemComponentsReport, time.Time) {
			return tc.report, time.Now()
		}
		if _, err := h.ListSystemComponents(ctx, connect.NewRequest(&platformv1.ListSystemComponentsRequest{})); err != nil {
			t.Fatalf("ListSystemComponents/%s: %v", tc.name, err)
		}
	}
	for _, tc := range []struct {
		name string
		resp *platformv1.WorkerSystemLogResponse
		err  error
		prev bool
	}{
		{"error", nil, errors.New("offline"), false},
		{"forbidden", &platformv1.WorkerSystemLogResponse{ErrorCode: "FORBIDDEN"}, nil, false},
		{"not_found", &platformv1.WorkerSystemLogResponse{ErrorCode: "NOT_FOUND"}, nil, false},
		{"not_found_prev", &platformv1.WorkerSystemLogResponse{ErrorCode: "NOT_FOUND"}, nil, true},
		{"unavailable", &platformv1.WorkerSystemLogResponse{ErrorCode: "UNAVAILABLE"}, nil, false},
		{"ok", &platformv1.WorkerSystemLogResponse{Content: []byte("log line")}, nil, false},
	} {
		h.Observer.ReadSystemComponentLogs = func(context.Context, string, *platformv1.WorkerSystemLogRequest) (*platformv1.WorkerSystemLogResponse, error) {
			return tc.resp, tc.err
		}
		res, err := h.ReadSystemComponentLogs(ctx, connect.NewRequest(&platformv1.ReadSystemComponentLogsRequest{Namespace: "yumme-system", PodName: "yumme-server-0", Previous: tc.prev}))
		if err != nil {
			t.Fatalf("ReadSystemComponentLogs/%s: %v", tc.name, err)
		}
		if tc.name == "ok" && res.Msg.Content != "log line" {
			t.Fatalf("unexpected log content: %q", res.Msg.Content)
		}
	}
}

func TestEnrollmentAndAuditHandlers(t *testing.T) {
	db := testkit.OpenDatabase(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	admin := &model.User{Username: "ea-admin", PasswordHash: "hash", InstanceAdmin: true}
	if err := db.Create(admin).Error; err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{52}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	invSvc := inventory.NewService(db, access, box)
	cluster, err := invSvc.CreateCluster(context.Background(), authorization.Principal{UserID: admin.ID, AuthVersion: 1, InstanceAdmin: true}, inventory.ClusterInput{Name: "enr-cluster", WorkerID: "enr-worker", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: admin.ID, AuthVersion: 1, InstanceAdmin: true})

	// Nil service returns Unavailable across all 4 RPCs.
	nilH := &EnrollmentHandler{Log: zap.NewNop()}
	if path, handler := NewEnrollmentHandler(nil, zap.NewNop()); path == "" || handler == nil {
		t.Fatal("NewEnrollmentHandler returned empty path or nil handler")
	}
	if _, err := nilH.CreateClusterRegistration(context.Background(), connect.NewRequest(&platformv1.CreateClusterRegistrationRequest{ClusterId: cluster.ID})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anon enrollment got %v", err)
	}
	if _, err := nilH.CreateClusterRegistration(ctx, connect.NewRequest(&platformv1.CreateClusterRegistrationRequest{ClusterId: cluster.ID})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("nil CreateClusterRegistration got %v", err)
	}
	if _, err := nilH.RevokeWorkerCertificate(ctx, connect.NewRequest(&platformv1.RevokeWorkerCertificateRequest{Serial: "01"})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("nil RevokeWorkerCertificate got %v", err)
	}
	if _, err := nilH.DisableCluster(ctx, connect.NewRequest(&platformv1.DisableClusterRequest{ClusterId: cluster.ID})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("nil DisableCluster got %v", err)
	}
	if _, err := nilH.EnableCluster(ctx, connect.NewRequest(&platformv1.EnableClusterRequest{ClusterId: cluster.ID})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("nil EnableCluster got %v", err)
	}

	// Real enrollment service lifecycle.
	certPath, keyPath := writeTestCA(t)
	enrSvc, err := enrollment.NewService(db, access, enrollment.Config{CACertificatePath: certPath, CAPrivateKeyPath: keyPath, AllowInsecureLoopback: true})
	if err != nil {
		t.Fatal(err)
	}
	enrH := &EnrollmentHandler{Service: enrSvc, Log: zap.NewNop()}
	reg, err := enrH.CreateClusterRegistration(ctx, connect.NewRequest(&platformv1.CreateClusterRegistrationRequest{ClusterId: cluster.ID}))
	if err != nil || reg.Msg.Token == "" {
		t.Fatalf("CreateClusterRegistration = (%+v, %v)", reg, err)
	}
	if _, err := enrH.DisableCluster(ctx, connect.NewRequest(&platformv1.DisableClusterRequest{ClusterId: cluster.ID})); err != nil {
		t.Fatalf("DisableCluster: %v", err)
	}
	if _, err := enrH.EnableCluster(ctx, connect.NewRequest(&platformv1.EnableClusterRequest{ClusterId: cluster.ID})); err != nil {
		t.Fatalf("EnableCluster: %v", err)
	}
	if _, err := enrH.RevokeWorkerCertificate(ctx, connect.NewRequest(&platformv1.RevokeWorkerCertificateRequest{Serial: "deadbeef"})); err == nil {
		t.Fatal("expected unknown cert revoke to fail")
	}
	// Expired and not-yet-valid unrevoked certificates conflict accurately without claiming valid.
	for _, tc := range []struct {
		name     string
		id       string
		serial   string
		rangeSQL string
	}{
		{"expired", "991", "aa01", "NOW()-INTERVAL '2 day', NOW()-INTERVAL '1 minute'"},
		{"not_yet_valid", "992", "aa02", "NOW()+INTERVAL '1 hour', NOW()+INTERVAL '2 day'"},
	} {
		if err := db.Exec("DELETE FROM worker_certificates WHERE cluster_id = ?", cluster.ID).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("INSERT INTO worker_certificates(id,serial,cluster_id,worker_id,certificate_sha256,not_before,not_after) VALUES (?,?,?,?,?, "+tc.rangeSQL+")",
			tc.id, tc.serial, cluster.ID, cluster.WorkerID, strings.Repeat("c", 64)).Error; err != nil {
			t.Fatal(err)
		}
		_, err := enrH.CreateClusterRegistration(ctx, connect.NewRequest(&platformv1.CreateClusterRegistrationRequest{ClusterId: cluster.ID}))
		if connect.CodeOf(err) != connect.CodeAborted || !strings.Contains(err.Error(), "未吊销") || strings.Contains(err.Error(), "有效节点证书") {
			t.Fatalf("%s unrevoked cert registration: got (%v, code=%v)", tc.name, err, connect.CodeOf(err))
		}
	}
	// Canonical and leading-zero equivalent cluster IDs must both fail without issuing/revoking tokens or writing success audits.
	if err := db.Exec("DELETE FROM worker_certificates WHERE cluster_id = ?", cluster.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO worker_certificates(id,serial,cluster_id,worker_id,certificate_sha256,not_before,not_after) VALUES ('993','aa03',?,?,?,NOW()-INTERVAL '1 minute',NOW()+INTERVAL '1 day')",
		cluster.ID, cluster.WorkerID, strings.Repeat("d", 64)).Error; err != nil {
		t.Fatal(err)
	}
	pendingTok := &model.OneTimeToken{
		Purpose:   model.TokenPurposeWorkerRegister,
		TargetID:  cluster.ID,
		TokenHash: strings.Repeat("e", 64),
		ExpiresAt: time.Now().UTC().Add(time.Hour),
		CreatedBy: "101",
	}
	if err := db.Create(pendingTok).Error; err != nil {
		t.Fatal(err)
	}
	var tokenBefore, auditBefore int64
	if err := db.Model(&model.OneTimeToken{}).Where("purpose = ? AND target_id = ?", model.TokenPurposeWorkerRegister, cluster.ID).Count(&tokenBefore).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.AuditEvent{}).Where("action = ? AND object_id = ?", "instance.cluster.registration.create", cluster.ID).Count(&auditBefore).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		id       string
		wantCode connect.Code
	}{
		{"canonical_unrevoked", cluster.ID, connect.CodeAborted},
		{"leading_zero_equivalent", "0" + cluster.ID, connect.CodeInvalidArgument},
	} {
		resp, err := enrH.CreateClusterRegistration(ctx, connect.NewRequest(&platformv1.CreateClusterRegistrationRequest{ClusterId: tc.id}))
		if connect.CodeOf(err) != tc.wantCode || resp != nil {
			t.Fatalf("%s (%s): got resp=%+v err=%v (code=%v), want %v", tc.name, tc.id, resp, err, connect.CodeOf(err), tc.wantCode)
		}
	}
	var tokenCount, revokedPending int64
	if err := db.Model(&model.OneTimeToken{}).Where("purpose = ? AND target_id = ?", model.TokenPurposeWorkerRegister, cluster.ID).Count(&tokenCount).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.OneTimeToken{}).Where("id = ? AND revoked_at IS NOT NULL", pendingTok.ID).Count(&revokedPending).Error; err != nil {
		t.Fatal(err)
	}
	var auditAfter int64
	if err := db.Model(&model.AuditEvent{}).Where("action = ? AND object_id = ?", "instance.cluster.registration.create", cluster.ID).Count(&auditAfter).Error; err != nil {
		t.Fatal(err)
	}
	if tokenCount != tokenBefore || revokedPending != 0 || auditAfter != auditBefore {
		t.Fatalf("rejected registration mutated state: tokenBefore=%d tokenCount=%d revokedPending=%d auditBefore=%d auditAfter=%d", tokenBefore, tokenCount, revokedPending, auditBefore, auditAfter)
	}
	if err := db.Exec("DELETE FROM one_time_tokens WHERE id = ?", pendingTok.ID).Error; err != nil {
		t.Fatal(err)
	}
	// Revoking allows re-issuing a registration token.
	if _, err := enrH.RevokeWorkerCertificate(ctx, connect.NewRequest(&platformv1.RevokeWorkerCertificateRequest{Serial: "aa03"})); err != nil {
		t.Fatalf("RevokeWorkerCertificate aa03: %v", err)
	}
	if _, err := enrH.CreateClusterRegistration(ctx, connect.NewRequest(&platformv1.CreateClusterRegistrationRequest{ClusterId: cluster.ID})); err != nil {
		t.Fatalf("expected re-issue after revoke to succeed, got %v", err)
	}
	// Non-ACTIVE cluster maps ErrRegistration to FailedPrecondition (never Internal).
	if _, err := enrH.DisableCluster(ctx, connect.NewRequest(&platformv1.DisableClusterRequest{ClusterId: cluster.ID})); err != nil {
		t.Fatalf("DisableCluster: %v", err)
	}
	if _, err := enrH.CreateClusterRegistration(ctx, connect.NewRequest(&platformv1.CreateClusterRegistrationRequest{ClusterId: cluster.ID})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("disabled cluster CreateClusterRegistration: got %v (code=%v), want FailedPrecondition", err, connect.CodeOf(err))
	}
	if _, err := enrH.EnableCluster(ctx, connect.NewRequest(&platformv1.EnableClusterRequest{ClusterId: cluster.ID})); err != nil {
		t.Fatalf("EnableCluster: %v", err)
	}

	// AuditHandler with username resolution and metadata JSON.
	ws := &model.Workspace{Name: "Audit WS", Slug: "audit-ws"}
	if err := db.Create(ws).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		return audit.RecordWithMetadata(tx, admin.ID, "workspace.create", "workspace", ws.ID, &ws.ID, nil, map[string]any{"slug": ws.Slug})
	}); err != nil {
		t.Fatal(err)
	}
	auditSvc := audit.NewService(access)
	if path, handler := NewAuditHandler(auditSvc, stubUsernameResolver{}, zap.NewNop()); path == "" || handler == nil {
		t.Fatal("NewAuditHandler returned empty path or nil handler")
	}
	auditH := &AuditHandler{service: auditSvc, usernames: stubUsernameResolver{names: map[string]string{admin.ID: "ea-admin"}}, log: zap.NewNop()}
	if _, err := auditH.ListAuditEvents(context.Background(), connect.NewRequest(&platformv1.ListAuditEventsRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anon ListAuditEvents got %v", err)
	}
	events, err := auditH.ListAuditEvents(ctx, connect.NewRequest(&platformv1.ListAuditEventsRequest{Limit: 20}))
	if err != nil || len(events.Msg.Events) == 0 || events.Msg.Events[0].ActorUsername != "ea-admin" {
		t.Fatalf("ListAuditEvents = (%+v, %v)", events, err)
	}
	auditErrH := &AuditHandler{service: auditSvc, usernames: stubUsernameResolver{err: errors.New("resolver failed")}, log: zap.NewNop()}
	if _, err := auditErrH.ListAuditEvents(ctx, connect.NewRequest(&platformv1.ListAuditEventsRequest{Limit: 20})); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("resolver error got %v, want Internal", err)
	}
}

func TestIdentityAndApplicationMemberHandlers(t *testing.T) {
	redis := os.Getenv("TEST_REDIS_ADDR")
	if redis == "" {
		t.Skip("TEST_REDIS_ADDR not set")
	}
	db := testkit.OpenDatabase(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	idSvc, err := identity.NewService(db, access)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := idSvc.InitializeAdmin(context.Background(), "idh-admin", "initial-strong-password")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := session.New(session.Config{
		RedisAddress:   redis,
		PublicBaseURL:  "http://127.0.0.1:18089",
		CookieKey:      bytes.Repeat([]byte{1}, 32),
		CSRFKey:        bytes.Repeat([]byte{2}, 32),
		AllowLocalHTTP: true,
	}, idSvc, access)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	idH := &IdentityHandler{Service: idSvc, Sessions: mgr, Log: zap.NewNop()}
	adminCtx := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: admin.ID, AuthVersion: admin.AuthVersion, InstanceAdmin: true})

	// User management RPCs.
	created, err := idH.CreateUser(adminCtx, connect.NewRequest(&platformv1.CreateUserRequest{Username: "idh-user", InstanceAdmin: false}))
	if err != nil || created.Msg.ActivationToken == "" {
		t.Fatalf("CreateUser = (%+v, %v)", created, err)
	}
	users, err := idH.ListUsers(adminCtx, connect.NewRequest(&platformv1.ListUsersRequest{}))
	if err != nil || len(users.Msg.Users) < 2 {
		t.Fatalf("ListUsers = (%+v, %v)", users, err)
	}
	userID := created.Msg.User.Id
	if _, err := idH.SetUserInstanceAdmin(adminCtx, connect.NewRequest(&platformv1.SetUserInstanceAdminRequest{UserId: userID, InstanceAdmin: true})); err != nil {
		t.Fatalf("SetUserInstanceAdmin: %v", err)
	}
	if _, err := idH.SetUserStatus(adminCtx, connect.NewRequest(&platformv1.SetUserStatusRequest{UserId: userID, Status: model.UserDisabled})); err != nil {
		t.Fatalf("SetUserStatus disable: %v", err)
	}
	if _, err := idH.SetUserStatus(adminCtx, connect.NewRequest(&platformv1.SetUserStatusRequest{UserId: userID, Status: model.UserActive})); err != nil {
		t.Fatalf("SetUserStatus enable: %v", err)
	}
	reset, err := idH.CreatePasswordReset(adminCtx, connect.NewRequest(&platformv1.CreatePasswordResetRequest{UserId: userID}))
	if err != nil || reset.Msg.Token == "" {
		t.Fatalf("CreatePasswordReset = (%+v, %v)", reset, err)
	}

	// Token lifecycle RPCs.
	if _, err := idH.CreateAccessToken(adminCtx, connect.NewRequest(&platformv1.CreateAccessTokenRequest{Name: "bad", ExpiresAt: "not-rfc3339", Scopes: authscope.DefaultReadOnlyScopes()})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad expiresAt got %v, want InvalidArgument", err)
	}
	tok, err := idH.CreateAccessToken(adminCtx, connect.NewRequest(&platformv1.CreateAccessTokenRequest{
		Name: "pat-1", ExpiresAt: time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339), Scopes: authscope.DefaultReadOnlyScopes(),
	}))
	if err != nil || tok.Msg.Plaintext == "" {
		t.Fatalf("CreateAccessToken = (%+v, %v)", tok, err)
	}
	listed, err := idH.ListAccessTokens(adminCtx, connect.NewRequest(&platformv1.ListAccessTokensRequest{}))
	if err != nil || len(listed.Msg.Tokens) != 1 {
		t.Fatalf("ListAccessTokens = (%+v, %v)", listed, err)
	}
	if _, err := idH.RevokeAccessToken(adminCtx, connect.NewRequest(&platformv1.RevokeAccessTokenRequest{TokenId: tok.Msg.Token.Id})); err != nil {
		t.Fatalf("RevokeAccessToken: %v", err)
	}

	// Workspace + Application member and summary enrichment paths.
	wsSvc := workspace.NewService(db, access)
	appSvc := application.NewService(db, access, noopRuntimeGuard{}, noopBuildHistory{})
	if path, handler := NewWorkspaceHandler(wsSvc, zap.NewNop()); path == "" || handler == nil {
		t.Fatal("NewWorkspaceHandler failed")
	}
	if path, handler := NewApplicationHandler(appSvc, stubSummaryProvider{}, zap.NewNop()); path == "" || handler == nil {
		t.Fatal("NewApplicationHandler failed")
	}
	wsView, err := wsSvc.Create(adminCtx, authorization.Principal{UserID: admin.ID, AuthVersion: admin.AuthVersion, InstanceAdmin: true}, workspace.CreateInput{Name: "Res WS", Slug: "res-ws"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wsSvc.AddMember(adminCtx, authorization.Principal{UserID: admin.ID, AuthVersion: admin.AuthVersion, InstanceAdmin: true}, wsView.ID, "idh-user", model.WorkspaceMemberRole); err != nil {
		t.Fatal(err)
	}
	appH := &ApplicationHandler{Service: appSvc, Summaries: stubSummaryProvider{}, Log: zap.NewNop()}
	createdApp, err := appH.CreateApplication(adminCtx, connect.NewRequest(&platformv1.CreateApplicationRequest{WorkspaceId: wsView.ID, Name: "res-app", IdempotencyKey: "res-app-1"}))
	if err != nil {
		t.Fatal(err)
	}
	appID := createdApp.Msg.Application.Id
	if _, err := appH.ListApplications(adminCtx, connect.NewRequest(&platformv1.ListApplicationsRequest{WorkspaceId: wsView.ID, Limit: 10})); err != nil {
		t.Fatal(err)
	}
	if _, err := appH.GetApplication(adminCtx, connect.NewRequest(&platformv1.GetApplicationRequest{WorkspaceId: wsView.ID, ApplicationId: appID})); err != nil {
		t.Fatal(err)
	}
	if _, err := appH.SetApplicationMember(adminCtx, connect.NewRequest(&platformv1.SetApplicationMemberRequest{WorkspaceId: wsView.ID, ApplicationId: appID, UserId: userID, Role: "viewer"})); err != nil {
		t.Fatalf("SetApplicationMember: %v", err)
	}
	if members, err := appH.ListApplicationMembers(adminCtx, connect.NewRequest(&platformv1.ListApplicationMembersRequest{WorkspaceId: wsView.ID, ApplicationId: appID})); err != nil || len(members.Msg.Members) == 0 {
		t.Fatalf("ListApplicationMembers = (%+v, %v)", members, err)
	}
	if _, err := appH.RemoveApplicationMember(adminCtx, connect.NewRequest(&platformv1.RemoveApplicationMemberRequest{WorkspaceId: wsView.ID, ApplicationId: appID, UserId: userID})); err != nil {
		t.Fatalf("RemoveApplicationMember: %v", err)
	}
	if _, err := appH.ListApplications(adminCtx, connect.NewRequest(&platformv1.ListApplicationsRequest{WorkspaceId: wsView.ID, ArchivedOnly: true})); err != nil {
		t.Fatal(err)
	}
	appH.Summaries = stubSummaryProvider{err: errors.New("summary boom")}
	if _, err := appH.ListApplications(adminCtx, connect.NewRequest(&platformv1.ListApplicationsRequest{WorkspaceId: wsView.ID})); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("summary error got %v, want Internal", err)
	}

	// OIDCLogin Status / Start / Callback negative paths.
	oauthSvc, err := oauth.NewService(db, access, idSvc, oauth.Config{PublicBaseURL: "http://127.0.0.1:18089", HMACSecret: bytes.Repeat([]byte{9}, 32), AllowInsecureLoopback: true})
	if err != nil {
		t.Fatal(err)
	}
	oidcH := NewOIDCLogin(oauthSvc, mgr, false)
	rec := httptest.NewRecorder()
	oidcH.Status(rec, httptest.NewRequest(http.MethodGet, "/auth/oidc/status", nil))
	var statusBody map[string]bool
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &statusBody) != nil || !statusBody["enabled"] {
		t.Fatalf("OIDC Status = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/auth/oidc/start", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer pat")
	oidcH.Start(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("Start with Authorization got %d, want 403", rec.Code)
	}
	rec = httptest.NewRecorder()
	oidcH.Start(rec, httptest.NewRequest(http.MethodPost, "/auth/oidc/start", strings.NewReader(`{bad`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("Start bad JSON got %d, want 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	cbReq := httptest.NewRequest(http.MethodGet, OIDCCallbackPath, nil)
	oidcH.Callback(rec, cbReq)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("Callback without cookie got %d, want 303", rec.Code)
	}
	rec = httptest.NewRecorder()
	cbAuth := httptest.NewRequest(http.MethodGet, OIDCCallbackPath, nil)
	cbAuth.Header.Set("Authorization", "Bearer pat")
	oidcH.Callback(rec, cbAuth)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("Callback with Authorization got %d, want 403", rec.Code)
	}
}
