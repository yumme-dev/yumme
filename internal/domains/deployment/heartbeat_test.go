package deployment

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestHTTPMonitoringHeartbeatKeepsRunningWithoutProbe verifies that HTTP
// deployments converge uniformly on ready Kubernetes observations: heartbeats
// keep RUNNING and refresh LastObservedAt, pod replacements stay RUNNING once
// ready, unhealthy reports drop to UNHEALTHY, and recovery returns to RUNNING.
func TestHTTPMonitoringHeartbeatKeepsRunningWithoutProbe(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := create(t, e, "one")
	finishHTTP(t, e, r)
	before := status(t, e)
	if before.ObservedState != "RUNNING" {
		t.Fatalf("前置状态错误: %#v", before)
	}

	// Same-pod heartbeat keeps RUNNING and refreshes observation timestamp.
	heartbeat := readyEvent(r, 2)
	heartbeat.CollectedAt = time.Now().UTC()
	if _, err := e.service.ApplyObservation(ctx, e.worker, heartbeat); err != nil {
		t.Fatal(err)
	}
	if v := status(t, e); v.ObservedState != "RUNNING" || v.ServingReleaseID != r.Release.ID {
		t.Fatalf("同 Pod 心跳丢失运行状态: %#v", v)
	}
	if v := status(t, e); v.LastObservedAt == nil || !v.LastObservedAt.After(*before.LastObservedAt) {
		t.Fatalf("同 Pod 心跳未刷新观察时间: %#v", v)
	}

	// Replacement pod with full ready Kubernetes evidence keeps RUNNING immediately.
	replacement := readyEvent(r, 3)
	replacement.PodUID = "replacement-pod"
	replacement.CollectedAt = time.Now().UTC()
	if _, err := e.service.ApplyObservation(ctx, e.worker, replacement); err != nil {
		t.Fatal(err)
	}
	if v := status(t, e); v.ObservedState != "RUNNING" || v.ServingReleaseID != r.Release.ID {
		t.Fatalf("就绪新 Pod 未保持 RUNNING: %#v", v)
	}

	// Unhealthy report flips to UNHEALTHY; subsequent ready observation recovers to RUNNING.
	unhealthy := readyEvent(r, 4)
	unhealthy.PodUID = "replacement-pod"
	unhealthy.ReadyReplicas = 0
	unhealthy.CollectedAt = time.Now().UTC()
	if _, err := e.service.ApplyObservation(ctx, e.worker, unhealthy); err != nil {
		t.Fatal(err)
	}
	if v := status(t, e); v.ObservedState != "UNHEALTHY" {
		t.Fatalf("副本不健康未标记: %#v", v)
	}
	recovered := readyEvent(r, 5)
	recovered.PodUID = "replacement-pod"
	recovered.CollectedAt = time.Now().UTC()
	if _, err := e.service.ApplyObservation(ctx, e.worker, recovered); err != nil {
		t.Fatal(err)
	}
	if v := status(t, e); v.ObservedState != "RUNNING" {
		t.Fatalf("恢复就绪后未回到 RUNNING: %#v", v)
	}
}

// TestSequenceConflictErrorCarriesExpectedNextSeq 验证序号冲突错误：包装
// ErrSequence（errors.Is 兼容既有调用方）并携带控制面期望的下一个序号。
func TestSequenceConflictErrorCarriesExpectedNextSeq(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	r := create(t, e, "one")
	if _, err := e.service.ApplyObservation(ctx, e.worker, readyEvent(r, 1)); err != nil {
		t.Fatal(err)
	}

	// 观察断号（跳过 seq 2）：报告 2。
	_, err := e.service.ApplyObservation(ctx, e.worker, readyEvent(r, 3))
	var conflict *SequenceConflictError
	if !errors.As(err, &conflict) || conflict.ExpectedNextSeq != 2 || !errors.Is(err, ErrSequence) {
		t.Fatalf("观察断号错误 = %v, want SequenceConflictError{2} wrapping ErrSequence", err)
	}

	// 同 seq 内容冲突：报告 3。
	if _, err := e.service.ApplyObservation(ctx, e.worker, readyEvent(r, 2)); err != nil {
		t.Fatal(err)
	}
	tampered := readyEvent(r, 2)
	tampered.Kind = "LOST"
	_, err = e.service.ApplyObservation(ctx, e.worker, tampered)
	if !errors.As(err, &conflict) || conflict.ExpectedNextSeq != 3 || !errors.Is(err, ErrSequence) {
		t.Fatalf("观察内容冲突错误 = %v, want SequenceConflictError{3} wrapping ErrSequence", err)
	}
}
