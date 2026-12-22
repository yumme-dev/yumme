package deployment

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
)

// failingVerifier counts calls and always fails: direct image paths must never
// reach the control-plane registry verifier (no Docker Hub network dependency).
type countingVerifier struct {
	calls int
}

func (v *countingVerifier) Verify(context.Context, ArtifactSnapshot) error {
	v.calls++
	return errors.New("registry unavailable")
}

func directInput(key, imageRef, registryID string) CreateInput {
	return CreateInput{ImageRef: imageRef, RegistryID: registryID, RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: 1}, IdempotencyKey: key}
}

// directImage 受理一条直接镜像发布：期望条件自动取该应用当前运行状态（首版或后续均可）。
func directImage(t *testing.T, e environment, app, key, imageRef, registryID string) Result {
	t.Helper()
	input := directInput(key, imageRef, registryID)
	current, err := e.service.GetStatus(context.Background(), e.root, "201", app)
	if err != nil {
		t.Fatal(err)
	}
	input.Expected = expected(current, 1)
	r, err := e.service.CreateDeployment(context.Background(), e.root, "201", app, input)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestValidateImageRefCases(t *testing.T) {
	long := "registry.example.com/" + strings.Repeat("a", 500) + ":v1"
	cases := []struct {
		raw        string
		normalized string
		repo       string
		digest     string
		invalid    bool
	}{
		{raw: "nginx:alpine", normalized: "nginx:alpine", repo: "index.docker.io/library/nginx"},
		{raw: "  nginx:alpine\t", normalized: "nginx:alpine", repo: "index.docker.io/library/nginx"},
		{raw: "ghcr.io/org/app:v1.2.3", normalized: "ghcr.io/org/app:v1.2.3", repo: "ghcr.io/org/app"},
		{raw: "registry.example.com/tenant/app", normalized: "registry.example.com/tenant/app", repo: "registry.example.com/tenant/app"},
		{raw: "repo@sha256:" + strings.Repeat("a", 64), normalized: "repo@sha256:" + strings.Repeat("a", 64), repo: "index.docker.io/library/repo", digest: "sha256:" + strings.Repeat("a", 64)},
		{raw: "", invalid: true},
		{raw: "   ", invalid: true},
		{raw: long + long, invalid: true},
		{raw: "nginx :alpine", invalid: true},
		{raw: "nginx\n:alpine", invalid: true},
		{raw: "UPPER/repo:tag", invalid: true},
		{raw: "repo@sha256:abc", invalid: true},
		{raw: "repo@sha512:" + strings.Repeat("a", 128), invalid: true},
		{raw: "repo@sha256:" + strings.Repeat("A", 64), invalid: true},
	}
	for _, c := range cases {
		normalized, repo, digest, err := validateImageRef(c.raw)
		if c.invalid {
			if err == nil {
				t.Fatalf("引用 %q 应被拒绝", c.raw)
			}
			if !errors.Is(err, authorization.ErrInvalid) {
				t.Fatalf("引用 %q 应归类为 ErrInvalid: %v", c.raw, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("引用 %q 不应被拒绝: %v", c.raw, err)
		}
		if normalized != c.normalized || repo != c.repo || digest != c.digest {
			t.Fatalf("引用 %q 解析不一致: normalized=%q repo=%q digest=%q", c.raw, normalized, repo, digest)
		}
	}
}

func TestDirectImagePreviewAndCreateNeverVerifyOverNetwork(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	verifier := &countingVerifier{}
	e.service.verifier = verifier

	preview, err := e.service.Preview(ctx, e.root, "201", "301", directInput("preview", "nginx:alpine", ""), "")
	if err != nil {
		t.Fatal(err)
	}
	if preview.Artifact.ImageRef != "nginx:alpine" || preview.Artifact.Repository != "index.docker.io/library/nginx" || preview.Artifact.Digest != "" || preview.Artifact.Platform != "linux/amd64" || preview.Artifact.ID != "" {
		t.Fatalf("预检产物快照不正确: %#v", preview.Artifact)
	}
	if verifier.calls != 0 {
		t.Fatalf("直接镜像预检不得访问仓库核实: %d", verifier.calls)
	}

	r := directImage(t, e, "301", "one", "nginx:alpine", "")
	if verifier.calls != 0 {
		t.Fatalf("直接镜像受理不得访问仓库核实: %d", verifier.calls)
	}
	if r.Release.Artifact.ImageRef != "nginx:alpine" || r.Release.Artifact.ID != "" || r.Release.Artifact.Repository != "index.docker.io/library/nginx" {
		t.Fatalf("发布视图缺少直接镜像事实: %#v", r.Release.Artifact)
	}
	var row releaseRecord
	if err := e.db.First(&row, "application_id = '301'").Error; err != nil {
		t.Fatal(err)
	}
	if row.ImageRef != "nginx:alpine" || row.BuildID != nil || row.RegistryID != nil {
		t.Fatalf("直接镜像发布必须保留构建产物列为 NULL: image_ref=%q build_id=%v registry_id=%v", row.ImageRef, row.BuildID, row.RegistryID)
	}
	if row.Repository != "index.docker.io/library/nginx" || row.Digest != "" || row.Platform != "linux/amd64" {
		t.Fatalf("直接镜像发布冻结引用解析事实: %#v", row)
	}

	// 领取不核实仓库：直接镜像发布直接下发完整引用。
	dispatch, err := e.service.ClaimPending(ctx, e.worker)
	if err != nil || dispatch.OperationID != r.Operation.ID {
		t.Fatalf("直接镜像发布未领取: %#v %v", dispatch, err)
	}
	if dispatch.Artifact.ImageRef != "nginx:alpine" || dispatch.Artifact.Repository != "index.docker.io/library/nginx" || dispatch.Artifact.Digest != "" {
		t.Fatalf("派发产物快照不正确: %#v", dispatch.Artifact)
	}
	if verifier.calls != 0 {
		t.Fatalf("直接镜像领取不得访问仓库核实: %d", verifier.calls)
	}

	// 标签引用无法预先钉住摘要：观察接受空摘要（imageID 未解析）或任一非空摘要。
	if ack, err := e.service.ApplyObservation(ctx, e.worker, readyEvent(r, 1)); err != nil || ack.State != VerifyingIngress {
		t.Fatalf("空摘要观察未受理: %#v %v", ack, err)
	}
	for _, domain := range r.Release.Domains {
		if err := e.service.ApplyProbe(ctx, ProbeEvidence{WorkspaceID: "201", ApplicationID: "301", OperationID: r.Operation.ID, Generation: r.Operation.Generation, Domain: domain, Path: "/health", PodUID: "pod-" + r.Release.ID, TLSVerified: true, Healthy: true, ObservedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	if v := status(t, e); v.ObservedState != "RUNNING" {
		t.Fatalf("直接镜像发布未收敛为运行: %#v", v)
	}

	// 停止后再次启动/重启不访问仓库：引用与凭据已在受理时冻结。
	if _, err := e.service.Restart(ctx, e.root, "201", "301", ChangeInput{Expected: expected(status(t, e), 1), IdempotencyKey: "restart"}); err != nil {
		t.Fatalf("直接镜像重启失败: %v", err)
	}
	if verifier.calls != 0 {
		t.Fatalf("直接镜像重启不得访问仓库核实: %d", verifier.calls)
	}
}

func TestDirectImageObservationAcceptsAnyResolvedDigest(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := directImage(t, e, "301", "one", "nginx:alpine", "")
	event := readyEvent(r, 1)
	event.Digest = "sha256:" + strings.Repeat("c", 64)
	if ack, err := e.service.ApplyObservation(ctx, e.worker, event); err != nil || ack.State != VerifyingIngress {
		t.Fatalf("非空摘要观察未受理: %#v %v", ack, err)
	}
	for _, domain := range r.Release.Domains {
		if err := e.service.ApplyProbe(ctx, ProbeEvidence{WorkspaceID: "201", ApplicationID: "301", OperationID: r.Operation.ID, Generation: r.Operation.Generation, Domain: domain, Path: "/health", PodUID: event.PodUID, TLSVerified: true, Healthy: true, ObservedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	if v := status(t, e); v.ObservedState != "RUNNING" {
		t.Fatalf("摘要钉住之外的直接镜像未收敛: %#v", v)
	}
}

func TestDirectImageDigestPinnedRequiresExactDigest(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	digest := "sha256:" + strings.Repeat("d", 64)
	r := directImage(t, e, "301", "one", "ghcr.io/org/app@"+digest, "")
	if r.Release.Artifact.Digest != digest || r.Release.Artifact.Repository != "ghcr.io/org/app" {
		t.Fatalf("摘要钉住引用未冻结: %#v", r.Release.Artifact)
	}
	// 摘要不一致的观察被受理但不收敛（与构建产物发布同一语义）：
	// KubernetesReady 保持否，操作停留在 WAITING_READY。
	wrong := readyEvent(r, 1)
	wrong.Digest = "sha256:" + strings.Repeat("e", 64)
	if ack, err := e.service.ApplyObservation(ctx, e.worker, wrong); err != nil || ack.State != WaitingReady {
		t.Fatalf("摘要不一致观察应受理但停留等待: %#v %v", ack, err)
	}
	right := readyEvent(r, 2)
	if ack, err := e.service.ApplyObservation(ctx, e.worker, right); err != nil || ack.State != VerifyingIngress {
		t.Fatalf("摘要一致观察未受理: %#v %v", ack, err)
	}
}

func TestDirectImageMutualExclusionWithArtifact(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	for _, input := range []CreateInput{
		{ArtifactID: "301", ImageRef: "nginx:alpine", RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: 1}, IdempotencyKey: "both"},
		{RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: 1}, IdempotencyKey: "neither"},
	} {
		if _, err := e.service.CreateDeployment(ctx, e.root, "201", "301", input); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("互斥校验未拒绝: %#v %v", input, err)
		}
	}
	if _, err := e.service.Preview(ctx, e.root, "201", "301", CreateInput{ArtifactID: "301", ImageRef: "nginx:alpine", RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: 1}}, ""); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatal("预检互斥校验未拒绝双值")
	}
	if _, err := e.service.Preview(ctx, e.root, "201", "301", CreateInput{RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: 1}}, ""); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatal("预检互斥校验未拒绝空值")
	}
	if _, err := e.service.CreateDeployment(ctx, e.root, "201", "301", directInput("bad", "  ", "")); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatal("空白镜像引用未拒绝")
	}
	if _, err := e.service.CreateDeployment(ctx, e.root, "201", "301", directInput("bad", "not a valid ref!!", "")); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatal("非法镜像引用未拒绝")
	}
	var rows int64
	if err := e.db.Model(&releaseRecord{}).Where("application_id = '301'").Count(&rows).Error; err != nil || rows != 0 {
		t.Fatalf("被拒绝的受理不得留下发布: %d %v", rows, err)
	}
}

func TestDirectImageIdempotencyFingerprintCoversImageAndRegistry(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := directImage(t, e, "301", "key", "nginx:alpine", "")
	dup, err := e.service.CreateDeployment(ctx, e.root, "201", "301", directInput("key", "nginx:alpine", ""))
	if err != nil || dup.Operation.ID != r.Operation.ID {
		t.Fatalf("同键同引用应幂等: %#v %v", dup, err)
	}
	if _, err := e.service.CreateDeployment(ctx, e.root, "201", "301", directInput("key", "nginx:latest", "")); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("同键不同引用应冲突: %v", err)
	}
	if _, err := e.service.CreateDeployment(ctx, e.root, "201", "301", directInput("key", "nginx:alpine", e.registry.ID)); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("同键不同仓库应冲突: %v", err)
	}
}

func TestDirectImageRegistryCredentials(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := directImage(t, e, "301", "one", "registry.example.com/tenant/app:v1", e.registry.ID)
	if r.Release.Artifact.RegistryID != e.registry.ID {
		t.Fatalf("仓库凭据未冻结: %#v", r.Release.Artifact)
	}
	var row releaseRecord
	if err := e.db.First(&row, "application_id = '301'").Error; err != nil {
		t.Fatal(err)
	}
	if row.RegistryID == nil || *row.RegistryID != e.registry.ID {
		t.Fatalf("仓库凭据未落库: registry_id=%v", row.RegistryID)
	}

	// 镜像目标与仓库凭据主机不匹配：受理即拒绝，材料化阶段不会失败。
	if _, err := e.service.CreateDeployment(ctx, e.root, "201", "302", directInput("wrong", "ghcr.io/org/app:v1", e.registry.ID)); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("凭据主机不匹配未拒绝: %v", err)
	}
	// 仓库不存在。
	if _, err := e.service.CreateDeployment(ctx, e.root, "201", "302", directInput("missing", "registry.example.com/tenant/app:v1", "99999")); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("仓库不存在未拒绝: %v", err)
	}
	// 仓库已停用。
	mustExec(t, e.db, "UPDATE registries SET status='DISABLED' WHERE id=?", e.registry.ID)
	if _, err := e.service.CreateDeployment(ctx, e.root, "201", "302", directInput("disabled", "registry.example.com/tenant/app:v1", e.registry.ID)); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("停用仓库未拒绝: %v", err)
	}
}

func TestDirectImageRollbackPreservesReference(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	build := create(t, e, "build")
	finishHTTP(t, e, build)
	direct := directImage(t, e, "301", "direct", "nginx:alpine", "")
	directEvent := readyEvent(direct, 1)
	if _, err := e.service.ApplyObservation(ctx, e.worker, directEvent); err != nil {
		t.Fatal(err)
	}
	for _, domain := range direct.Release.Domains {
		if err := e.service.ApplyProbe(ctx, ProbeEvidence{WorkspaceID: "201", ApplicationID: "301", OperationID: direct.Operation.ID, Generation: direct.Operation.Generation, Domain: domain, Path: "/health", PodUID: directEvent.PodUID, TLSVerified: true, Healthy: true, ObservedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	current := status(t, e)

	// 回滚到构建产物发布：image_ref 保持为空，构建产物列恢复非 NULL。
	back, err := e.service.Rollback(ctx, e.root, "201", "301", RollbackInput{TargetReleaseID: build.Release.ID, ExpectedPolicyRevision: 1, Expected: expected(current, 1), IdempotencyKey: "back"})
	if err != nil {
		t.Fatal(err)
	}
	finishHTTP(t, e, back)
	if back.Release.Artifact.ImageRef != "" || back.Release.Artifact.ID == "" {
		t.Fatalf("回滚到构建产物发布被篡改: %#v", back.Release.Artifact)
	}
	var buildRow releaseRecord
	if err := e.db.First(&buildRow, "id = ?", back.Release.ID).Error; err != nil {
		t.Fatal(err)
	}
	if buildRow.ImageRef != "" || buildRow.BuildID == nil {
		t.Fatalf("构建产物回滚行不正确: %#v", buildRow)
	}

	// 回滚到直接镜像发布：完整保留 image_ref 与 NULL 构建产物列。
	current = status(t, e)
	again, err := e.service.Rollback(ctx, e.root, "201", "301", RollbackInput{TargetReleaseID: direct.Release.ID, ExpectedPolicyRevision: 1, Expected: expected(current, 1), IdempotencyKey: "again"})
	if err != nil {
		t.Fatal(err)
	}
	finishHTTP(t, e, again)
	if again.Release.Artifact.ImageRef != "nginx:alpine" || again.Release.Artifact.ID != "" {
		t.Fatalf("回滚到直接镜像发布丢失引用: %#v", again.Release.Artifact)
	}
	var directRow releaseRecord
	if err := e.db.First(&directRow, "id = ?", again.Release.ID).Error; err != nil {
		t.Fatal(err)
	}
	if directRow.ImageRef != "nginx:alpine" || directRow.BuildID != nil {
		t.Fatalf("直接镜像回滚行不正确: image_ref=%q build_id=%v", directRow.ImageRef, directRow.BuildID)
	}

	// 直接镜像发布的预检（回滚目标）返回解析后的引用。
	preview, err := e.service.Preview(ctx, e.root, "201", "301", CreateInput{ExpectedPolicyRevision: 1, Expected: expected(status(t, e), 1)}, direct.Release.ID)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Artifact.ImageRef != "nginx:alpine" || preview.RuntimeConfigRevision != direct.Release.RuntimeConfigRevision {
		t.Fatalf("回滚预检快照不正确: %#v", preview.Artifact)
	}
}

// TestArm64RuntimeNodeArtifactAndDirectImage proves multi-arch runtime
// placement: an arm64 runtime node deploys a linux/arm64 artifact and a
// direct image cleanly (each converging to RUNNING), while a mismatched
// linux/amd64 artifact is rejected as permanently invalid.
func TestArm64RuntimeNodeArtifactAndDirectImage(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	// Re-report the runtime node as arm64; fixture artifacts stay frozen amd64.
	mustExec(t, e.db, "UPDATE execution_nodes SET arch='arm64' WHERE id=?", e.node.ID)
	// App 302's verified fixture artifact is re-frozen for linux/arm64.
	mustExec(t, e.db, "UPDATE builds SET platform='linux/arm64' WHERE id='302'")

	// A linux/amd64 artifact can never run on an arm64 runtime node.
	if _, err := e.service.CreateDeployment(ctx, e.root, "201", "301", createInput("arch-mismatch")); !errors.Is(err, ErrArtifactInvalid) {
		t.Fatalf("amd64产物在arm64节点应被拒绝: %v", err)
	}

	// The linux/arm64 artifact deploys cleanly on the arm64 node.
	artifactIn := CreateInput{ArtifactID: "302", RuntimeConfigRevision: 1, ExpectedPolicyRevision: 1, Expected: Expected{ConfigRevision: 1}, IdempotencyKey: "arm64-artifact"}
	artifact, err := e.service.CreateDeployment(ctx, e.root, "201", "302", artifactIn)
	if err != nil {
		t.Fatal(err)
	}
	if artifact.Release.Artifact.Platform != "linux/arm64" {
		t.Fatalf("arm64产物平台错误: %#v", artifact.Release.Artifact)
	}
	if _, err = e.service.ClaimPending(ctx, e.worker); err != nil {
		t.Fatal(err)
	}
	observe := func(r Result, seq int64) Observation {
		return Observation{WorkspaceID: "201", ApplicationID: "302", OperationID: r.Operation.ID, ReleaseID: r.Release.ID, Generation: r.Operation.Generation, Seq: seq, ClusterNodeUID: "node-uid", DeploymentUID: "deployment-uid", PodUID: "pod-" + r.Release.ID, Digest: "sha256:" + strings.Repeat("b", 64), CorrectGeneration: true, Replicas: 1, ReadyReplicas: 1, OldPodsGone: true, ServiceEndpoints: true, Kind: "OBSERVED", CollectedAt: time.Now().UTC()}
	}
	if _, err = e.service.ApplyObservation(ctx, e.worker, observe(artifact, 1)); err != nil {
		t.Fatal(err)
	}
	for _, domain := range artifact.Release.Domains {
		if err := e.service.ApplyProbe(ctx, ProbeEvidence{WorkspaceID: "201", ApplicationID: "302", OperationID: artifact.Operation.ID, Generation: artifact.Operation.Generation, Domain: domain, Path: "/health", PodUID: "pod-" + artifact.Release.ID, TLSVerified: true, Healthy: true, ObservedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	if v, err := e.service.GetStatus(ctx, e.root, "201", "302"); err != nil || v.ObservedState != "RUNNING" {
		t.Fatalf("arm64产物未收敛为运行: %#v %v", v, err)
	}

	// A direct image freezes the arm64 node's own platform instead of the
	// historical amd64 default, and converges to RUNNING end to end.
	direct := directImage(t, e, "301", "arm64-direct", "nginx:alpine", "")
	if direct.Release.Artifact.Platform != "linux/arm64" {
		t.Fatalf("直接镜像未冻结节点平台: %#v", direct.Release.Artifact)
	}
	var row releaseRecord
	if err := e.db.First(&row, "id = ?", direct.Release.ID).Error; err != nil || row.Platform != "linux/arm64" {
		t.Fatalf("直接镜像平台未落库: %q, %v", row.Platform, err)
	}
	if _, err = e.service.ClaimPending(ctx, e.worker); err != nil {
		t.Fatal(err)
	}
	directEvent := Observation{WorkspaceID: "201", ApplicationID: "301", OperationID: direct.Operation.ID, ReleaseID: direct.Release.ID, Generation: direct.Operation.Generation, Seq: 1, ClusterNodeUID: "node-uid", DeploymentUID: "deployment-uid", PodUID: "pod-" + direct.Release.ID, CorrectGeneration: true, Replicas: 1, ReadyReplicas: 1, OldPodsGone: true, ServiceEndpoints: true, Kind: "OBSERVED", CollectedAt: time.Now().UTC()}
	if _, err = e.service.ApplyObservation(ctx, e.worker, directEvent); err != nil {
		t.Fatal(err)
	}
	for _, domain := range direct.Release.Domains {
		if err := e.service.ApplyProbe(ctx, ProbeEvidence{WorkspaceID: "201", ApplicationID: "301", OperationID: direct.Operation.ID, Generation: direct.Operation.Generation, Domain: domain, Path: "/health", PodUID: directEvent.PodUID, TLSVerified: true, Healthy: true, ObservedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	if v, err := e.service.GetStatus(ctx, e.root, "201", "301"); err != nil || v.ObservedState != "RUNNING" {
		t.Fatalf("arm64直接镜像未收敛为运行: %#v %v", v, err)
	}
}

func TestFrozenDeploymentForDirectImageRelease(t *testing.T) {
	e := setup(t)
	digest := "sha256:" + strings.Repeat("d", 64)
	r := directImage(t, e, "301", "one", "registry.example.com/tenant/app@"+digest, e.registry.ID)
	// 派发携带的是冻结的完整运行位置（ClaimPending 语义），不是对外视图。
	var row releaseRecord
	if err := e.db.First(&row, "id = ?", r.Release.ID).Error; err != nil {
		t.Fatal(err)
	}
	dispatch := Dispatch{WorkspaceID: "201", ApplicationID: "301", OperationID: r.Operation.ID, ReleaseID: r.Release.ID, Generation: r.Operation.Generation, Placement: row.PlacementSnapshot}
	worker := WorkerIdentity{NodeID: row.PlacementSnapshot.NodeID, WorkerID: row.PlacementSnapshot.WorkerID, CertificateSerial: "a1", CertificateSHA256: strings.Repeat("1", 64)}
	frozen, err := FrozenDeploymentForDispatch(e.db, dispatch, worker, strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	if frozen.RegistryID != e.registry.ID || frozen.Repository != "registry.example.com/tenant/app" || frozen.Digest != digest || frozen.Platform != "linux/amd64" {
		t.Fatalf("私有仓库直接镜像冻结事实不正确: %#v", frozen)
	}

	public := directImage(t, e, "302", "two", "nginx:alpine", "")
	var publicRow releaseRecord
	if err := e.db.First(&publicRow, "id = ?", public.Release.ID).Error; err != nil {
		t.Fatal(err)
	}
	publicDispatch := Dispatch{WorkspaceID: "201", ApplicationID: "302", OperationID: public.Operation.ID, ReleaseID: public.Release.ID, Generation: public.Operation.Generation, Placement: publicRow.PlacementSnapshot}
	publicFrozen, err := FrozenDeploymentForDispatch(e.db, publicDispatch, worker, strings.Repeat("1", 64))
	if err != nil {
		t.Fatalf("公共镜像 NULL 列扫描失败: %v", err)
	}
	if publicFrozen.RegistryID != "" || publicFrozen.Repository != "index.docker.io/library/nginx" || publicFrozen.Digest != "" {
		t.Fatalf("公共镜像冻结事实不正确: %#v", publicFrozen)
	}
}
