package transport

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// buildConfigEnvironment assembles an InventoryHandler with a scriptable
// gateway observer for the ConfigureClusterMachineBuild RPC: two users (101
// global admin, 102 regular), an execution node, and an execution policy
// pointing the runtime node at it.
type buildConfigEnvironment struct {
	handler  *InventoryHandler
	observer func(resp *platformv1.WorkerMachineBuildConfigResponse, err error) (*platformv1.WorkerMachineBuildConfigResponse, error)
	db       *gorm.DB
}

func setupBuildConfig(t *testing.T) (*buildConfigEnvironment, context.Context, context.Context) {
	t.Helper()
	db := testkit.OpenDatabase(t)
	for _, value := range []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: "102", Username: "member", PasswordHash: "hash"},
	} {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec(`INSERT INTO execution_nodes(id,name,worker_id) VALUES(301,'运行节点','worker-1')`).Error; err != nil {
		t.Fatal(err)
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	service := inventory.NewService(db, access, nil)
	env := &buildConfigEnvironment{db: db}
	env.observer = func(resp *platformv1.WorkerMachineBuildConfigResponse, err error) (*platformv1.WorkerMachineBuildConfigResponse, error) {
		return resp, err
	}
	h := &InventoryHandler{Service: service, Log: zap.NewNop(), Observer: ClusterObserver{
		ConfigureClusterMachineBuild: func(_ context.Context, _ string, _ *platformv1.WorkerMachineBuildConfigRequest) (*platformv1.WorkerMachineBuildConfigResponse, error) {
			return env.observer(nil, nil)
		},
	}}
	env.handler = h
	admin := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: "101", AuthVersion: 1})
	member := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: "102", AuthVersion: 1})
	return env, admin, member
}

// TestConfigureClusterMachineBuildAdminOnlyAndValidation pins the transport
// guardrails before the worker relay: global admins only, strict input
// validation, and the not-configured policy surfaced as CodeNotFound.
func TestConfigureClusterMachineBuildAdminOnlyAndValidation(t *testing.T) {
	env, admin, member := setupBuildConfig(t)
	valid := func() *platformv1.ConfigureClusterMachineBuildRequest {
		return &platformv1.ConfigureClusterMachineBuildRequest{MachineName: "node-1", BuildRole: "SHARED", ConcurrencyMode: "AUTO"}
	}

	// No execution policy configured yet: the admin check fails closed.
	if _, err := env.handler.ConfigureClusterMachineBuild(admin, connect.NewRequest(valid())); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("未配置执行策略=%v", err)
	}
	if err := env.db.Create(&model.InstanceSetting{GroupKey: model.SettingGroupExecutionPolicy, Value: map[string]any{"runtimeNodeId": "301"}}).Error; err != nil {
		t.Fatal(err)
	}

	// Non-admins are denied before any validation or relay.
	if _, err := env.handler.ConfigureClusterMachineBuild(member, connect.NewRequest(valid())); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("非全局管理员=%v", err)
	}

	for name, request := range map[string]*platformv1.ConfigureClusterMachineBuildRequest{
		"空机器名":      {MachineName: "", BuildRole: "SHARED", ConcurrencyMode: "AUTO"},
		"超长机器名":     {MachineName: string(make([]byte, 254)), BuildRole: "SHARED", ConcurrencyMode: "AUTO"},
		"非法角色":      {MachineName: "node-1", BuildRole: "OTHER", ConcurrencyMode: "AUTO"},
		"非法模式":      {MachineName: "node-1", BuildRole: "SHARED", ConcurrencyMode: "HYBRID"},
		"并发越上界":     {MachineName: "node-1", BuildRole: "SHARED", ConcurrencyMode: "MANUAL", ManualConcurrency: 33},
		"并发越下界":     {MachineName: "node-1", BuildRole: "SHARED", ConcurrencyMode: "MANUAL", ManualConcurrency: -1},
		"MANUAL缺并发": {MachineName: "node-1", BuildRole: "DEDICATED", ConcurrencyMode: "MANUAL", ManualConcurrency: 0},
	} {
		if _, err := env.handler.ConfigureClusterMachineBuild(admin, connect.NewRequest(request)); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("%s 未拒绝为 InvalidArgument=%v", name, err)
		}
	}

	// Gateway observer not wired (no worker gateway on this control plane).
	bare := &InventoryHandler{Service: env.handler.Service, Log: zap.NewNop()}
	if _, err := bare.ConfigureClusterMachineBuild(admin, connect.NewRequest(valid())); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("未启用worker网关=%v", err)
	}
}

// TestConfigureClusterMachineBuildRelayErrorMapping covers the worker relay
// contract: transport failures map to Unavailable, worker error codes map to
// their Connect counterparts, and success audits the change.
func TestConfigureClusterMachineBuildRelayErrorMapping(t *testing.T) {
	env, admin, _ := setupBuildConfig(t)
	if err := env.db.Create(&model.InstanceSetting{GroupKey: model.SettingGroupExecutionPolicy, Value: map[string]any{"runtimeNodeId": "301"}}).Error; err != nil {
		t.Fatal(err)
	}
	request := connect.NewRequest(&platformv1.ConfigureClusterMachineBuildRequest{MachineName: "node-1", BuildRole: "DEDICATED", ConcurrencyMode: "MANUAL", ManualConcurrency: 4})
	snapshot := &platformv1.WorkerMachineBuildConfigResponse{Machine: &platformv1.ClusterMachine{Name: "node-1", Ready: true, BuildRole: "DEDICATED", BuildConcurrencyOverride: 4, EffectiveBuildConcurrency: 4}}

	// Transport-level failure (worker offline): Unavailable.
	env.observer = func(*platformv1.WorkerMachineBuildConfigResponse, error) (*platformv1.WorkerMachineBuildConfigResponse, error) {
		return nil, errors.New("worker 尚未在线连接")
	}
	if _, err := env.handler.ConfigureClusterMachineBuild(admin, request); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("worker离线=%v", err)
	}

	// Worker-reported error codes map onto Connect codes.
	codes := map[string]connect.Code{
		"FORBIDDEN":        connect.CodePermissionDenied,
		"NOT_FOUND":        connect.CodeNotFound,
		"INVALID_ARGUMENT": connect.CodeInvalidArgument,
		"UNAVAILABLE":      connect.CodeUnavailable,
	}
	for workerCode, want := range codes {
		code := workerCode
		env.observer = func(*platformv1.WorkerMachineBuildConfigResponse, error) (*platformv1.WorkerMachineBuildConfigResponse, error) {
			return &platformv1.WorkerMachineBuildConfigResponse{ErrorCode: code, Message: "rejected"}, nil
		}
		if _, err := env.handler.ConfigureClusterMachineBuild(admin, request); connect.CodeOf(err) != want {
			t.Fatalf("worker错误码%s映射=%v 期望=%v", code, err, want)
		}
	}

	// A worker success without a machine snapshot fails closed.
	env.observer = func(*platformv1.WorkerMachineBuildConfigResponse, error) (*platformv1.WorkerMachineBuildConfigResponse, error) {
		return &platformv1.WorkerMachineBuildConfigResponse{}, nil
	}
	if _, err := env.handler.ConfigureClusterMachineBuild(admin, request); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("缺少机器快照=%v", err)
	}

	// Success: the snapshot is returned and one audit event is recorded.
	env.observer = func(*platformv1.WorkerMachineBuildConfigResponse, error) (*platformv1.WorkerMachineBuildConfigResponse, error) {
		return snapshot, nil
	}
	response, err := env.handler.ConfigureClusterMachineBuild(admin, request)
	if err != nil {
		t.Fatal(err)
	}
	if machine := response.Msg.GetMachine(); machine == nil || machine.GetName() != "node-1" || machine.GetEffectiveBuildConcurrency() != 4 {
		t.Fatalf("成功响应=%+v", response.Msg)
	}
	var events []model.AuditEvent
	if err := env.db.Where("action = ?", "instance.machine.build_config").Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].ObjectID != "node-1" || events[0].ActorID != "101" {
		t.Fatalf("审计记录=%+v", events)
	}
}

// TestNodeMessageCarriesConcurrencyFacts pins the ExecutionNode projection of
// the new AUTO/MANUAL capacity fields end to end through the domain view.
func TestNodeMessageCarriesConcurrencyFacts(t *testing.T) {
	view := inventory.NodeView{ID: "301", Name: "运行节点", WorkerID: "worker-1", Status: "ACTIVE", Capacity: 2, ConcurrencyMode: "MANUAL", AutoCapacity: 4, EffectiveCapacity: 2}
	message := nodeMessage(view)
	if message.GetConcurrencyMode() != "MANUAL" || message.GetAutoCapacity() != 4 || message.GetEffectiveCapacity() != 2 {
		t.Fatalf("ExecutionNode并发字段未映射=%+v", message)
	}
}
