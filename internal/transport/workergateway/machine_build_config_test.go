package workergateway

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/build"
)

// TestHeartbeatReportedBuildCapacitySyncsAutoCapacity verifies that the
// self-reported live build capacity carried on the authenticated heartbeat is
// clamped to [1, 1000] and synced into execution_nodes.auto_capacity alongside
// last_seen, while a zero value leaves the column untouched.
func TestHeartbeatReportedBuildCapacitySyncsAutoCapacity(t *testing.T) {
	env := setupTLS(t, nil)
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	autoCapacity := func() (int, error) {
		var state struct{ AutoCapacity int }
		if err := env.db.Table("execution_nodes").Where("id='301'").Take(&state).Error; err != nil {
			return 0, err
		}
		return state.AutoCapacity, nil
	}
	sendHeartbeat := func(capacity int32) {
		t.Helper()
		if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Heartbeat{Heartbeat: &platformv1.WorkerHeartbeat{ReportedBuildCapacity: capacity}}}); err != nil {
			t.Fatal(err)
		}
	}
	sendHeartbeat(4)
	waitUntil(t, func() bool {
		value, err := autoCapacity()
		return err == nil && value == 4
	})
	sendHeartbeat(5000)
	waitUntil(t, func() bool {
		value, err := autoCapacity()
		return err == nil && value == 1000
	})
	// Zero and negative reports are ignored: the last synced value stays.
	sendHeartbeat(0)
	time.Sleep(150 * time.Millisecond)
	if value, err := autoCapacity(); err != nil || value != 1000 {
		t.Fatalf("reported_build_capacity=0 不得改写 auto_capacity=%d %v", value, err)
	}
}

// TestConfigureClusterMachineBuildRoundTrip drives the full mTLS relay: the
// gateway enqueues a request id-tagged WorkerMachineBuildConfigRequest on the
// live stream, the worker answers, and the cached cluster machine snapshot is
// patched with the post-config state.
func TestConfigureClusterMachineBuildRoundTrip(t *testing.T) {
	env := setupTLS(t, nil)
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	welcome, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	nonce := welcome.GetWelcome().QualificationNonce
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Qualification{Qualification: &platformv1.WorkerQualification{Nonce: nonce, ClusterNodeUid: "node-uid-301", Os: "linux", Arch: "amd64", Build: true}}}); err != nil {
		t.Fatal(err)
	}
	if ack, err := stream.Receive(); err != nil || ack.GetAck().GetState() != "VERIFIED" {
		t.Fatalf("资格确认=%#v %v", ack, err)
	}
	report := &platformv1.ClusterMachinesReport{Machines: []*platformv1.ClusterMachine{{
		Uid: "uid-node-1", Name: "node-1", Ready: true, CpuMillis: 4000, MemoryMib: 8000,
	}}}
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Heartbeat{Heartbeat: &platformv1.WorkerHeartbeat{ClusterNodeUid: "node-uid-301", Os: "linux", Arch: "amd64", ClusterMachines: report}}}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		value, _ := env.gateway.ClusterMachines("301")
		return value != nil
	})

	result := make(chan *platformv1.WorkerMachineBuildConfigResponse, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := env.gateway.ConfigureClusterMachineBuild(context.Background(), "301", &platformv1.WorkerMachineBuildConfigRequest{MachineName: "node-1", BuildRole: "DEDICATED", ConcurrencyMode: "MANUAL", ManualConcurrency: 4})
		if err != nil {
			errCh <- err
			return
		}
		result <- resp
	}()
	message, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	request := message.GetMachineBuildConfigRequest()
	if request == nil || request.GetMachineName() != "node-1" || request.GetBuildRole() != "DEDICATED" || request.GetConcurrencyMode() != "MANUAL" || request.GetManualConcurrency() != 4 || request.GetRequestId() == "" {
		t.Fatalf("网关下发的配置请求不符合预期：%+v", message)
	}
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_MachineBuildConfigResponse{MachineBuildConfigResponse: &platformv1.WorkerMachineBuildConfigResponse{
		RequestId: request.GetRequestId(),
		Machine:   &platformv1.ClusterMachine{Uid: "uid-node-1", Name: "node-1", Ready: true, BuildRole: "DEDICATED", BuildConcurrencyOverride: 4, EffectiveBuildConcurrency: 4},
	}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case resp := <-result:
		if resp.GetErrorCode() != "" || resp.GetMachine().GetBuildRole() != "DEDICATED" || resp.GetMachine().GetEffectiveBuildConcurrency() != 4 {
			t.Fatalf("配置回传结果=%+v", resp)
		}
	case err := <-errCh:
		t.Fatalf("配置回传失败=%v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("配置回传超时")
	}
	waitUntil(t, func() bool {
		value, _ := env.gateway.ClusterMachines("301")
		return value != nil && len(value.GetMachines()) == 1 && value.GetMachines()[0].GetBuildRole() == "DEDICATED" && value.GetMachines()[0].GetEffectiveBuildConcurrency() == 4
	})

	// A worker-reported failure is relayed verbatim so the transport layer can
	// map it onto Connect error codes.
	go func() {
		resp, err := env.gateway.ConfigureClusterMachineBuild(context.Background(), "301", &platformv1.WorkerMachineBuildConfigRequest{MachineName: "node-1", BuildRole: "SHARED", ConcurrencyMode: "AUTO"})
		if err != nil {
			errCh <- err
			return
		}
		result <- resp
	}()
	message, err = stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	request = message.GetMachineBuildConfigRequest()
	if request == nil {
		t.Fatalf("第二次下发缺少配置请求：%+v", message)
	}
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_MachineBuildConfigResponse{MachineBuildConfigResponse: &platformv1.WorkerMachineBuildConfigResponse{
		RequestId: request.GetRequestId(), ErrorCode: "NOT_FOUND", Message: "machine gone",
	}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case resp := <-result:
		if resp.GetErrorCode() != "NOT_FOUND" {
			t.Fatalf("worker错误码未透传=%+v", resp)
		}
	case err := <-errCh:
		t.Fatalf("失败回传不应产生传输错误=%v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("失败回传超时")
	}
	// The failed config must not patch the cached snapshot.
	if value, _ := env.gateway.ClusterMachines("301"); value.GetMachines()[0].GetBuildRole() != "DEDICATED" {
		t.Fatalf("失败的配置不得改写缓存快照=%+v", value.GetMachines()[0])
	}
}

func TestConfigureClusterMachineBuildRejectsOfflineAndInvalidInput(t *testing.T) {
	env := setupTLS(t, nil)
	if _, err := env.gateway.ConfigureClusterMachineBuild(context.Background(), "no-such-node", &platformv1.WorkerMachineBuildConfigRequest{MachineName: "node-1"}); err == nil {
		t.Fatal("离线节点的配置必须失败")
	}
	if resp, err := env.gateway.ConfigureClusterMachineBuild(context.Background(), "301", &platformv1.WorkerMachineBuildConfigRequest{MachineName: " "}); err != nil || resp.GetErrorCode() != "INVALID_ARGUMENT" {
		t.Fatalf("空白机器名未拒绝=%+v %v", resp, err)
	}
}

// multiClaimBuild hands out a fixed number of dispatches before reporting
// ErrNoCapacity, and counts how many Claim calls succeeded per backend.
type multiClaimBuild struct {
	mu        sync.Mutex
	remaining int
	claimed   atomic.Int64
	calls     atomic.Int64
}

func (f *multiClaimBuild) Claim(_ context.Context, _ build.WorkerIdentity) (build.Dispatch, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.remaining <= 0 {
		return build.Dispatch{}, build.ErrNoCapacity
	}
	f.remaining--
	seq := f.claimed.Add(1)
	return build.Dispatch{NodeID: "301", WorkerID: "worker-1", AttemptID: fmt.Sprintf("attempt-%d", seq), JobName: fmt.Sprintf("job-%d", seq), Command: "PREPARE"}, nil
}
func (f *multiClaimBuild) PendingDispatch(context.Context, build.WorkerIdentity, int) ([]build.Dispatch, error) {
	return nil, nil
}
func (f *multiClaimBuild) ApplyEvent(context.Context, build.WorkerIdentity, build.Event) (build.Ack, error) {
	return build.Ack{}, errors.New("not used")
}
func (f *multiClaimBuild) ApplyLog(context.Context, build.WorkerIdentity, build.LogInput) (build.Ack, error) {
	return build.Ack{}, errors.New("not used")
}

// TestScheduleMultiClaimDispatchesConcurrentBuildsInOneTick proves a
// multi-slot worker receives several concurrent builds on the same schedule
// tick instead of waiting one ticker cycle per build.
func TestScheduleMultiClaimDispatchesConcurrentBuildsInOneTick(t *testing.T) {
	backend := &multiClaimBuild{remaining: 3}
	env := setupTLS(t, func(config *Config) { config.Builds = backend })
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	builds := make(map[string]bool)
	deadline := time.After(5 * time.Second)
	for len(builds) < 3 {
		select {
		case <-deadline:
			t.Fatalf("同一tick未分发3个并发构建，仅收到=%v", builds)
		default:
		}
		message, err := stream.Receive()
		if err != nil {
			t.Fatal(err)
		}
		if command := message.GetBuildCommand(); command != nil {
			builds[command.AttemptId] = true
		}
	}
	if got := backend.claimed.Load(); got != 3 {
		t.Fatalf("成功领取数=%d 期望3", got)
	}
	if backend.calls.Load() > 8 {
		t.Fatalf("单tick领取调用数超界=%d", backend.calls.Load())
	}
}

// TestScheduleMultiClaimStopsOnNoCapacity verifies the loop breaks cleanly on
// the first ErrNoCapacity instead of hammering the backend.
func TestScheduleMultiClaimStopsOnNoCapacity(t *testing.T) {
	backend := &multiClaimBuild{remaining: 0}
	env := setupTLS(t, func(config *Config) { config.Builds = backend })
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if calls := backend.calls.Load(); calls > 16 {
		t.Fatalf("ErrNoCapacity后循环未停止，调用数=%d", calls)
	}
}
