package server

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
)

// insertDeploymentRuntimeStatePlacement freezes a runtime placement fact for
// one explicit deployment slot; the frozen cluster_id is the slot's owning
// cluster for the terminal target resolver.
func insertDeploymentRuntimeStatePlacement(t *testing.T, f wiringFixture, clusterID, deployment string) {
	t.Helper()
	if err := f.product.DB.Exec("INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_name, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, deployment_id) VALUES (?, ?, (SELECT id FROM environments WHERE slug = 'prod'), ?, ?, ?, 'test-cluster-uid', 1, 'HTTP', 'test.apps.example.com', (SELECT id FROM application_deployments WHERE application_id=? AND slug=?)) ON CONFLICT (deployment_id) DO UPDATE SET cluster_id=EXCLUDED.cluster_id, worker_id=EXCLUDED.worker_id, cluster_uid=EXCLUDED.cluster_uid, policy_revision=EXCLUDED.policy_revision, runtime_type=EXCLUDED.runtime_type, default_domain=EXCLUDED.default_domain", f.ws, f.app, deployment, clusterID, "test-worker", f.app, deployment).Error; err != nil {
		t.Fatal(err)
	}
}

// 端到端多部署接线：CreateApplicationDeployment(clone_from_deployment) 通过装配的
// ConfigCloner 复制配置与敏感变量（KeepExisting 能解密即证明克隆按目标槽位身份
// 重新加密），terminalTargets 按 (application, environment, deployment) 解析到
// 该部署槽位冻结的集群。
func TestProductMultiDeploymentCloneAndTerminalWiring(t *testing.T) {
	f := openWiringFixture(t, true, false)
	if f.product.WorkerGateway == nil {
		t.Fatal("配置 worker CA 后网关必须装配")
	}
	defaultCluster := seedExecutionFixture(t, f, true)
	ctx := context.Background()

	var adminUser model.User
	if err := f.product.DB.First(&adminUser, "instance_admin = ?", true).Error; err != nil {
		t.Fatal(err)
	}
	principal := authorization.Principal{UserID: adminUser.ID, AuthVersion: adminUser.AuthVersion}

	inventory := platformv1connect.NewInventoryServiceClient(f.client, f.base+"/api", f.csrf)
	workerCluster, err := inventory.CreateCluster(ctx, connect.NewRequest(&platformv1.CreateClusterRequest{Name: "槽位集群", WorkerId: "slot-worker", Capacity: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if err = f.product.DB.Exec("UPDATE clusters SET cluster_uid='slot-cluster-uid',os='linux',arch='amd64',last_seen=NOW(),build_ready=TRUE,runtime_ready=TRUE,ingress_ready=TRUE,metrics_ready=TRUE WHERE id=?", workerCluster.Msg.Cluster.Id).Error; err != nil {
		t.Fatal(err)
	}
	// Bind the second cluster to the default prod environment.
	envList, err := inventory.ListEnvironments(ctx, connect.NewRequest(&platformv1.ListEnvironmentsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	var prodEnv *platformv1.Environment
	for _, env := range envList.Msg.Environments {
		if env.GetSlug() == "prod" {
			prodEnv = env
			break
		}
	}
	if prodEnv == nil {
		t.Fatal("seedExecutionFixture must create the default prod environment")
	}
	if _, err = inventory.UpdateEnvironment(ctx, connect.NewRequest(&platformv1.UpdateEnvironmentRequest{
		EnvironmentId: prodEnv.Id, Name: prodEnv.GetName(), Description: prodEnv.GetDescription(),
		ClusterIds:       []string{defaultCluster, workerCluster.Msg.Cluster.Id},
		DefaultClusterId: defaultCluster, RegistryId: prodEnv.GetRegistryId(), BaseDomain: prodEnv.GetBaseDomain(),
		ExpectedRevision: prodEnv.GetRevision(),
	})); err != nil {
		t.Fatalf("绑定槽位集群: %v", err)
	}

	// Enabling the app environment auto-seeds the built-in default slot.
	applications := platformv1connect.NewApplicationServiceClient(f.client, f.base+"/api", f.csrf)
	if _, err = applications.EnableApplicationEnvironment(ctx, connect.NewRequest(&platformv1.EnableApplicationEnvironmentRequest{
		WorkspaceId: f.ws, ApplicationId: f.app, EnvironmentId: prodEnv.Id,
	})); err != nil {
		t.Fatalf("启用应用环境: %v", err)
	}

	// Confirmed config revision with a plain and a sensitive variable on the
	// default slot (seedExecutionFixture already confirmed revision 1).
	configs := platformv1connect.NewRuntimeConfigServiceClient(f.client, f.base+"/api", f.csrf)
	suggested, err := configs.GetRuntimeConfig(ctx, connect.NewRequest(&platformv1.GetRuntimeConfigRequest{WorkspaceId: f.ws, ApplicationId: f.app}))
	if err != nil {
		t.Fatal(err)
	}
	cfg := suggested.Msg.Config
	if _, err = configs.SaveRuntimeConfig(ctx, connect.NewRequest(&platformv1.SaveRuntimeConfigRequest{
		WorkspaceId: f.ws, ApplicationId: f.app, Type: cfg.Type, Port: cfg.Port, Probe: cfg.Probe, Resources: cfg.Resources,
		Confirmed: true, ExpectedRevision: cfg.Revision, IdempotencyKey: "config-slot-default-2",
		Variables: []*platformv1.RuntimeVariableInput{
			{Name: "APP_ENV", Value: "slot-cloned"},
			{Name: "SLOT_SECRET", Value: "slot-secret-value", Sensitive: true},
		},
	})); err != nil {
		t.Fatalf("默认槽位保存含密配置: %v", err)
	}

	// CreateApplicationDeployment(clone_from_deployment) clones the source
	// slot's latest confirmed config as an unconfirmed draft on the new slot.
	created, err := applications.CreateApplicationDeployment(ctx, connect.NewRequest(&platformv1.CreateApplicationDeploymentRequest{
		WorkspaceId: f.ws, ApplicationId: f.app, EnvironmentId: prodEnv.Id,
		ClusterId: workerCluster.Msg.Cluster.Id, Slug: "worker", Name: "槽位部署", CloneFromDeployment: "default",
	}))
	if err != nil {
		t.Fatalf("克隆创建槽位部署: %v", err)
	}
	workerSlot := created.Msg.GetDeployment()
	if workerSlot.GetSlug() != "worker" || workerSlot.GetClusterId() != workerCluster.Msg.Cluster.Id || workerSlot.GetStatus() != "ACTIVE" {
		t.Fatalf("槽位部署返回异常: %+v", workerSlot)
	}
	clonedResp, err := configs.GetRuntimeConfig(ctx, connect.NewRequest(&platformv1.GetRuntimeConfigRequest{
		WorkspaceId: f.ws, ApplicationId: f.app, EnvironmentId: prodEnv.Id, DeploymentName: "worker",
	}))
	if err != nil {
		t.Fatalf("读取克隆草稿: %v", err)
	}
	draft := clonedResp.Msg.GetConfig()
	if draft.GetDeploymentName() != "worker" || draft.GetRevision() != 1 || draft.GetConfirmed() {
		t.Fatalf("克隆草稿应为 worker 槽位未确认修订1: %+v", draft)
	}
	plainValue, secretValue := "", false
	for _, variable := range draft.GetVariables() {
		switch variable.GetName() {
		case "APP_ENV":
			plainValue = variable.GetValue()
		case "SLOT_SECRET":
			secretValue = variable.GetSensitive() && variable.GetConfigured()
		}
	}
	if plainValue != "slot-cloned" || !secretValue {
		t.Fatalf("克隆草稿变量异常: %+v", draft.GetVariables())
	}

	// Confirm the draft while keeping the cloned secret; the KeepExisting
	// decryption only succeeds if the clone re-encrypted the value under the
	// worker slot identity.
	if _, err = configs.SaveRuntimeConfig(ctx, connect.NewRequest(&platformv1.SaveRuntimeConfigRequest{
		WorkspaceId: f.ws, ApplicationId: f.app, EnvironmentId: prodEnv.Id, DeploymentName: "worker",
		Type: cfg.Type, Port: cfg.Port, Probe: cfg.Probe, Resources: cfg.Resources,
		Confirmed: true, ExpectedRevision: 1, IdempotencyKey: "config-slot-worker-2",
		Variables: []*platformv1.RuntimeVariableInput{
			{Name: "APP_ENV", Value: "slot-cloned"},
			{Name: "SLOT_SECRET", Sensitive: true, KeepExisting: true},
		},
	})); err != nil {
		t.Fatalf("确认槽位草稿: %v", err)
	}
	var prodEnvID string
	if err = f.product.DB.Raw("SELECT id FROM environments WHERE slug = 'prod'").Scan(&prodEnvID).Error; err != nil || prodEnvID == "" {
		t.Fatalf("解析 prod 环境标识: %v %q", err, prodEnvID)
	}
	material, err := f.product.RuntimeConfigs.MaterializeForDeploymentSlot(f.product.DB, f.ws, f.app, prodEnvID, "worker", 2)
	if err != nil {
		t.Fatalf("物化 worker 槽位修订2: %v", err)
	}
	if material.Variables["SLOT_SECRET"] != "slot-secret-value" {
		t.Fatalf("克隆密钥无法按 worker 槽位身份解密: %+v", material.Variables)
	}

	// The terminal resolver routes each deployment slot to ITS frozen cluster.
	insertRuntimeStatePlacement(t, f, defaultCluster)
	insertDeploymentRuntimeStatePlacement(t, f, workerCluster.Msg.Cluster.Id, "worker")
	resolver := terminalTargets{db: f.product.DB, access: f.product.Access}
	workerTarget, err := resolver.ResolveTerminalTarget(ctx, principal, f.ws, f.app, "", "worker")
	if err != nil {
		t.Fatalf("解析 worker 槽位终端目标: %v", err)
	}
	if workerTarget.ClusterID != workerCluster.Msg.Cluster.Id || workerTarget.DeploymentName != "worker" || workerTarget.EnvironmentSlug != "prod" {
		t.Fatalf("worker 槽位终端目标错误: %+v", workerTarget)
	}
	defaultTarget, err := resolver.ResolveTerminalTarget(ctx, principal, f.ws, f.app, "", "")
	if err != nil {
		t.Fatalf("解析 default 槽位终端目标: %v", err)
	}
	if defaultTarget.ClusterID != defaultCluster || defaultTarget.DeploymentName != "default" {
		t.Fatalf("default 槽位终端目标错误: %+v", defaultTarget)
	}
	if _, err = resolver.ResolveTerminalTarget(ctx, principal, f.ws, f.app, "", "../bad"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非法部署标识应返回 ErrInvalid: %v", err)
	}
	if _, err = resolver.ResolveTerminalTarget(ctx, principal, f.ws, f.app, "", "ghost"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("未部署槽位应返回 ErrNotFound: %v", err)
	}
	if _, err = resolver.ResolveTerminalTarget(ctx, principal, f.ws, f.app, "missing-env", "default"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("missing environment should return ErrNotFound: %v", err)
	}
	if err = f.product.DB.Exec("UPDATE application_deployments SET status='DELETING' WHERE application_id=? AND slug='worker'", f.app).Error; err != nil {
		t.Fatal(err)
	}
	if _, err = resolver.ResolveTerminalTarget(ctx, principal, f.ws, f.app, "", "worker"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("deleting deployment should reject terminal access: %v", err)
	}
	if err = f.product.DB.Exec("UPDATE application_environments SET status='DISABLED' WHERE application_id=?", f.app).Error; err != nil {
		t.Fatal(err)
	}
	if _, err = resolver.ResolveTerminalTarget(ctx, principal, f.ws, f.app, "", "default"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("disabled environment should reject terminal access: %v", err)
	}
}
