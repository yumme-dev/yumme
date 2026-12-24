// Platform ops tests: local mTLS round-trips for BuildKit build cache
// pruning and platform self-upgrade, response frame validation, per-session
// waiter bounds, and the cross-replica Redis relay proving replica B relays
// both RPCs to replica A owning the worker stream.
package workergateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

// TestPruneBuildCacheRoundTrip drives the full mTLS relay: the gateway
// enqueues a request id-tagged WorkerBuildCachePruneRequest on the live
// stream, the worker answers with per-target results, and a worker-reported
// failure is relayed verbatim.
func TestPruneBuildCacheRoundTrip(t *testing.T) {
	env := setupTLS(t, nil)
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}

	result := make(chan *platformv1.WorkerBuildCachePruneResponse, 4)
	errCh := make(chan error, 4)
	go func() {
		resp, err := env.gateway.PruneBuildCache(context.Background(), "301", &platformv1.WorkerBuildCachePruneRequest{MachineName: "node-1"})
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
	request := message.GetBuildCachePruneRequest()
	if request == nil || request.GetMachineName() != "node-1" || request.GetAll() || request.GetRequestId() == "" {
		t.Fatalf("网关下发的清理请求不符合预期：%+v", message)
	}
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildCachePruneResponse{BuildCachePruneResponse: &platformv1.WorkerBuildCachePruneResponse{
		RequestId:           request.GetRequestId(),
		TotalReclaimedBytes: 4096,
		Results:             []*platformv1.BuildCachePruneTarget{{MachineName: "node-1", Endpoint: "unix:///run/buildkit/buildkitd.sock", Ok: true, ReclaimedBytes: 4096}},
	}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case resp := <-result:
		if resp.GetErrorCode() != "" || resp.GetTotalReclaimedBytes() != 4096 || len(resp.GetResults()) != 1 || !resp.GetResults()[0].GetOk() || resp.GetResults()[0].GetMachineName() != "node-1" {
			t.Fatalf("清理回传结果=%+v", resp)
		}
	case err := <-errCh:
		t.Fatalf("清理回传失败=%v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("清理回传超时")
	}

	// A worker-reported failure is relayed verbatim so the transport layer can
	// map it onto Connect error codes.
	go func() {
		resp, err := env.gateway.PruneBuildCache(context.Background(), "301", &platformv1.WorkerBuildCachePruneRequest{MachineName: "node-1"})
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
	request = message.GetBuildCachePruneRequest()
	if request == nil {
		t.Fatalf("第二次下发缺少清理请求：%+v", message)
	}
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildCachePruneResponse{BuildCachePruneResponse: &platformv1.WorkerBuildCachePruneResponse{
		RequestId: request.GetRequestId(), ErrorCode: "PRUNE_FAILED", Message: "buildkitd unreachable",
	}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case resp := <-result:
		if resp.GetErrorCode() != "PRUNE_FAILED" || resp.GetMessage() != "buildkitd unreachable" {
			t.Fatalf("worker错误码未透传=%+v", resp)
		}
	case err := <-errCh:
		t.Fatalf("失败回传不应产生传输错误=%v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("失败回传超时")
	}
}

// TestTriggerPlatformUpgradeRoundTrip drives the platform self-upgrade relay:
// one serialized upgrade per node, the target version echoed back with the
// resolved images, and a worker-reported failure relayed verbatim.
func TestTriggerPlatformUpgradeRoundTrip(t *testing.T) {
	env := setupTLS(t, nil)
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}

	result := make(chan *platformv1.WorkerPlatformUpgradeResponse, 4)
	errCh := make(chan error, 4)
	go func() {
		resp, err := env.gateway.TriggerPlatformUpgrade(context.Background(), "301", &platformv1.WorkerPlatformUpgradeRequest{TargetVersion: "v9.9.9", ImagePrefix: "registry.example/yumme"})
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
	request := message.GetPlatformUpgradeRequest()
	if request == nil || request.GetTargetVersion() != "v9.9.9" || request.GetImagePrefix() != "registry.example/yumme" || request.GetRequestId() == "" {
		t.Fatalf("网关下发的升级请求不符合预期：%+v", message)
	}
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_PlatformUpgradeResponse{PlatformUpgradeResponse: &platformv1.WorkerPlatformUpgradeResponse{
		RequestId:     request.GetRequestId(),
		TargetVersion: "v9.9.9",
		ServerImage:   "registry.example/yumme/server:v9.9.9",
		WorkerImage:   "registry.example/yumme/worker:v9.9.9",
	}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case resp := <-result:
		if resp.GetErrorCode() != "" || resp.GetTargetVersion() != "v9.9.9" || resp.GetWorkerImage() != "registry.example/yumme/worker:v9.9.9" {
			t.Fatalf("升级回传结果=%+v", resp)
		}
	case err := <-errCh:
		t.Fatalf("升级回传失败=%v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("升级回传超时")
	}

	// A worker-reported failure is relayed verbatim.
	go func() {
		resp, err := env.gateway.TriggerPlatformUpgrade(context.Background(), "301", &platformv1.WorkerPlatformUpgradeRequest{TargetVersion: "broken"})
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
	request = message.GetPlatformUpgradeRequest()
	if request == nil {
		t.Fatalf("第二次下发缺少升级请求：%+v", message)
	}
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_PlatformUpgradeResponse{PlatformUpgradeResponse: &platformv1.WorkerPlatformUpgradeResponse{
		RequestId: request.GetRequestId(), ErrorCode: "UPGRADE_FAILED", Message: "migrate job failed",
	}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case resp := <-result:
		if resp.GetErrorCode() != "UPGRADE_FAILED" {
			t.Fatalf("worker错误码未透传=%+v", resp)
		}
	case err := <-errCh:
		t.Fatalf("失败回传不应产生传输错误=%v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("失败回传超时")
	}
}

// TestPlatformOpsRejectsInvalidInputAndOffline pins the argument validation
// and the offline-node failure contract of both platform ops entry points.
func TestPlatformOpsRejectsInvalidInputAndOffline(t *testing.T) {
	env := setupTLS(t, nil)
	if _, err := env.gateway.PruneBuildCache(context.Background(), "301", nil); err != nil {
		t.Fatalf("nil请求必须返回INVALID_ARGUMENT响应而非错误=%v", err)
	}
	if resp, err := env.gateway.PruneBuildCache(context.Background(), "301", &platformv1.WorkerBuildCachePruneRequest{MachineName: strings.Repeat("n", 254)}); err != nil || resp.GetErrorCode() != "INVALID_ARGUMENT" {
		t.Fatalf("超长机器名未拒绝=%+v %v", resp, err)
	}
	if resp, err := env.gateway.TriggerPlatformUpgrade(context.Background(), "301", nil); err != nil || resp.GetErrorCode() != "INVALID_ARGUMENT" {
		t.Fatalf("nil升级请求未拒绝=%+v %v", resp, err)
	}
	if resp, err := env.gateway.TriggerPlatformUpgrade(context.Background(), "301", &platformv1.WorkerPlatformUpgradeRequest{TargetVersion: "   "}); err != nil || resp.GetErrorCode() != "INVALID_ARGUMENT" {
		t.Fatalf("空白目标版本未拒绝=%+v %v", resp, err)
	}
	if _, err := env.gateway.PruneBuildCache(context.Background(), "no-such-node", &platformv1.WorkerBuildCachePruneRequest{MachineName: "node-1"}); err == nil || err.Error() != "worker 尚未在线连接" {
		t.Fatalf("离线节点清理应失败=%v", err)
	}
	if _, err := env.gateway.TriggerPlatformUpgrade(context.Background(), "no-such-node", &platformv1.WorkerPlatformUpgradeRequest{TargetVersion: "v1.0.0"}); err == nil || err.Error() != "worker 尚未在线连接" {
		t.Fatalf("离线节点升级应失败=%v", err)
	}
}

// TestPlatformOpsWaiterBounds proves the per-session waiter caps: two
// concurrent prunes fill the prune budget, one pending upgrade blocks all
// further upgrades, and answering a call frees its slot again.
func TestPlatformOpsWaiterBounds(t *testing.T) {
	env := setupTLS(t, nil)
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}

	result := make(chan *platformv1.WorkerBuildCachePruneResponse, 4)
	errCh := make(chan error, 4)
	launchPrune := func() {
		go func() {
			resp, err := env.gateway.PruneBuildCache(context.Background(), "301", &platformv1.WorkerBuildCachePruneRequest{MachineName: "node-1"})
			if err != nil {
				errCh <- err
				return
			}
			result <- resp
		}()
	}
	launchPrune()
	launchPrune()
	first := messageRequestID(t, stream, func(m *platformv1.ControlEnvelope) *string {
		if r := m.GetBuildCachePruneRequest(); r != nil {
			id := r.GetRequestId()
			return &id
		}
		return nil
	})
	second := messageRequestID(t, stream, func(m *platformv1.ControlEnvelope) *string {
		if r := m.GetBuildCachePruneRequest(); r != nil {
			id := r.GetRequestId()
			return &id
		}
		return nil
	})
	if resp, err := env.gateway.PruneBuildCache(context.Background(), "301", &platformv1.WorkerBuildCachePruneRequest{MachineName: "node-1"}); err != nil || resp.GetErrorCode() != "UNAVAILABLE" {
		t.Fatalf("第三个并发清理未被拒绝=%+v %v", resp, err)
	}
	// Answering the first call frees its slot; the next call must proceed.
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildCachePruneResponse{BuildCachePruneResponse: &platformv1.WorkerBuildCachePruneResponse{RequestId: first, ErrorCode: "PRUNE_FAILED"}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case resp := <-result:
		if resp.GetErrorCode() != "PRUNE_FAILED" {
			t.Fatalf("第一个清理未收到回执=%+v", resp)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("第一个清理回执超时")
	}
	go func() {
		resp, err := env.gateway.PruneBuildCache(context.Background(), "301", &platformv1.WorkerBuildCachePruneRequest{MachineName: "node-1"})
		if err != nil {
			errCh <- err
			return
		}
		result <- resp
	}()
	reused := messageRequestID(t, stream, func(m *platformv1.ControlEnvelope) *string {
		if r := m.GetBuildCachePruneRequest(); r != nil {
			id := r.GetRequestId()
			return &id
		}
		return nil
	})
	if reused == first || reused == second {
		t.Fatalf("新请求ID复用了旧ID=%s", reused)
	}

	// One pending upgrade is the cap: the next caller sees UNAVAILABLE.
	upgradeDone := make(chan *platformv1.WorkerPlatformUpgradeResponse, 2)
	upgradeErr := make(chan error, 2)
	go func() {
		resp, err := env.gateway.TriggerPlatformUpgrade(context.Background(), "301", &platformv1.WorkerPlatformUpgradeRequest{TargetVersion: "v1.0.0"})
		if err != nil {
			upgradeErr <- err
			return
		}
		upgradeDone <- resp
	}()
	messageRequestID(t, stream, func(m *platformv1.ControlEnvelope) *string {
		if r := m.GetPlatformUpgradeRequest(); r != nil {
			id := r.GetRequestId()
			return &id
		}
		return nil
	})
	if resp, err := env.gateway.TriggerPlatformUpgrade(context.Background(), "301", &platformv1.WorkerPlatformUpgradeRequest{TargetVersion: "v2.0.0"}); err != nil || resp.GetErrorCode() != "UNAVAILABLE" {
		t.Fatalf("第二个并发升级未被拒绝=%+v %v", resp, err)
	}
}

// messageRequestID receives envelopes from the worker stream until extract
// returns a non-nil request ID, failing the test on transport errors.
func messageRequestID(t *testing.T, stream *connect.BidiStreamForClient[platformv1.WorkerEnvelope, platformv1.ControlEnvelope], extract func(*platformv1.ControlEnvelope) *string) string {
	t.Helper()
	type received struct {
		message *platformv1.ControlEnvelope
		err     error
	}
	ch := make(chan received, 1)
	deadline := time.After(5 * time.Second)
	receive := func() {
		go func() {
			message, err := stream.Receive()
			ch <- received{message: message, err: err}
		}()
	}
	receive()
	for {
		select {
		case <-deadline:
			t.Fatal("等待请求超时")
		case value := <-ch:
			if value.err != nil {
				t.Fatalf("接收请求失败=%v", value.err)
			}
			if id := extract(value.message); id != nil {
				return *id
			}
			// Not the expected request kind; keep waiting for the next frame.
			receive()
		}
	}
}

// TestReceivePlatformOpsResponseValidation pins the frame validation of both
// platform ops responses: oversized or unidentified frames are protocol
// violations instead of being fed into the waiter map.
func TestReceivePlatformOpsResponseValidation(t *testing.T) {
	gateway := &Gateway{}
	s := &session{}
	cases := []struct {
		name string
		resp *platformv1.WorkerBuildCachePruneResponse
	}{
		{"nil", nil},
		{"empty-request-id", &platformv1.WorkerBuildCachePruneResponse{}},
		{"long-request-id", &platformv1.WorkerBuildCachePruneResponse{RequestId: strings.Repeat("r", 129)}},
		{"long-error-code", &platformv1.WorkerBuildCachePruneResponse{RequestId: "r", ErrorCode: strings.Repeat("e", 65)}},
		{"long-message", &platformv1.WorkerBuildCachePruneResponse{RequestId: "r", Message: strings.Repeat("m", 1025)}},
		{"too-many-results", &platformv1.WorkerBuildCachePruneResponse{RequestId: "r", Results: make([]*platformv1.BuildCachePruneTarget, 257)}},
	}
	for _, value := range cases {
		if err := gateway.receiveBuildCachePruneResponse(s, value.resp); err != workerprotocol.ErrProtocol {
			t.Fatalf("清理响应 %s 未按协议违规拒绝=%v", value.name, err)
		}
	}
	if err := gateway.receiveBuildCachePruneResponse(s, &platformv1.WorkerBuildCachePruneResponse{RequestId: "r"}); err != nil {
		t.Fatalf("合法清理响应被拒绝=%v", err)
	}
	upgradeCases := []struct {
		name string
		resp *platformv1.WorkerPlatformUpgradeResponse
	}{
		{"nil", nil},
		{"empty-request-id", &platformv1.WorkerPlatformUpgradeResponse{}},
		{"long-request-id", &platformv1.WorkerPlatformUpgradeResponse{RequestId: strings.Repeat("r", 129)}},
		{"long-error-code", &platformv1.WorkerPlatformUpgradeResponse{RequestId: "r", ErrorCode: strings.Repeat("e", 65)}},
		{"long-message", &platformv1.WorkerPlatformUpgradeResponse{RequestId: "r", Message: strings.Repeat("m", 1025)}},
	}
	for _, value := range upgradeCases {
		if err := gateway.receivePlatformUpgradeResponse(s, value.resp); err != workerprotocol.ErrProtocol {
			t.Fatalf("升级响应 %s 未按协议违规拒绝=%v", value.name, err)
		}
	}
	if err := gateway.receivePlatformUpgradeResponse(s, &platformv1.WorkerPlatformUpgradeResponse{RequestId: "r"}); err != nil {
		t.Fatalf("合法升级响应被拒绝=%v", err)
	}
}

// servePlatformOpsRelayWorker answers cache prune and platform upgrade
// requests on the worker stream of the cross-replica relay test.
func servePlatformOpsRelayWorker(stream *connect.BidiStreamForClient[platformv1.WorkerEnvelope, platformv1.ControlEnvelope]) {
	for {
		message, err := stream.Receive()
		if err != nil {
			return
		}
		switch payload := message.Payload.(type) {
		case *platformv1.ControlEnvelope_BuildCachePruneRequest:
			request := payload.BuildCachePruneRequest
			_ = stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildCachePruneResponse{BuildCachePruneResponse: &platformv1.WorkerBuildCachePruneResponse{
				RequestId:           request.GetRequestId(),
				TotalReclaimedBytes: 2048,
				Results:             []*platformv1.BuildCachePruneTarget{{MachineName: request.GetMachineName(), Endpoint: "unix:///run/buildkit/buildkitd.sock", Ok: true, ReclaimedBytes: 2048}},
			}}})
		case *platformv1.ControlEnvelope_PlatformUpgradeRequest:
			request := payload.PlatformUpgradeRequest
			_ = stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_PlatformUpgradeResponse{PlatformUpgradeResponse: &platformv1.WorkerPlatformUpgradeResponse{
				RequestId:     request.GetRequestId(),
				TargetVersion: request.GetTargetVersion(),
				ServerImage:   "registry.example/yumme/server:" + request.GetTargetVersion(),
				WorkerImage:   "registry.example/yumme/worker:" + request.GetTargetVersion(),
			}}})
		}
	}
}

// TestRelayCrossReplicaPlatformOps proves replica B relays both platform ops
// RPCs to replica A owning the worker mTLS stream and reads the worker's
// replies back through Redis.
func TestRelayCrossReplicaPlatformOps(t *testing.T) {
	pair := setupRelayPair(t)
	stream, cancelStream := openStream(t, pair.a.tlsEnvironment, pair.clusterID, "worker-1")
	defer cancelStream()
	welcome, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	nonce := welcome.GetWelcome().QualificationNonce
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Qualification{Qualification: &platformv1.WorkerQualification{Nonce: nonce, ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64", Build: true}}}); err != nil {
		t.Fatal(err)
	}
	if ack, err := stream.Receive(); err != nil || ack.GetAck().GetState() != "VERIFIED" {
		t.Fatalf("资格确认=%#v %v", ack, err)
	}
	go servePlatformOpsRelayWorker(stream)

	pruneCtx, cancelPrune := context.WithTimeout(context.Background(), 15*time.Second)
	pruneResponse, err := pair.b.gateway.PruneBuildCache(pruneCtx, pair.clusterID, &platformv1.WorkerBuildCachePruneRequest{MachineName: "node-1"})
	cancelPrune()
	if err != nil {
		t.Fatal(err)
	}
	if pruneResponse.GetErrorCode() != "" || pruneResponse.GetTotalReclaimedBytes() != 2048 || len(pruneResponse.GetResults()) != 1 || !pruneResponse.GetResults()[0].GetOk() || pruneResponse.GetResults()[0].GetMachineName() != "node-1" {
		t.Fatalf("跨副本缓存清理响应异常=%#v", pruneResponse)
	}

	upgradeCtx, cancelUpgrade := context.WithTimeout(context.Background(), 15*time.Second)
	upgradeResponse, err := pair.b.gateway.TriggerPlatformUpgrade(upgradeCtx, pair.clusterID, &platformv1.WorkerPlatformUpgradeRequest{TargetVersion: "v9.9.9"})
	cancelUpgrade()
	if err != nil {
		t.Fatal(err)
	}
	if upgradeResponse.GetErrorCode() != "" || upgradeResponse.GetTargetVersion() != "v9.9.9" || upgradeResponse.GetWorkerImage() != "registry.example/yumme/worker:v9.9.9" {
		t.Fatalf("跨副本平台升级响应异常=%#v", upgradeResponse)
	}
}
