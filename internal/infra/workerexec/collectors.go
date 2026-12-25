// 持久运行采集器注册表：运行日志/指标采集的生命周期挂部署本体而非操作跟踪窗口
// （发现⑨根因，2026-11-14 实机确认——部署快速收敛后跟踪窗口只剩数秒，旁路来不及
// 产出任何块）。Apply 成功即按应用启动，部署消失（Observe NotFound）或显式
// STOP 时停止；同一应用同一 release+generation 重复下发（RECONCILE 重放）幂等复用，
// release 或 generation 变化（RESTART 提升代际、发布新版本、回滚）时替换既有采集器：
// 运行 Deployment 按应用唯一，旧采集器的命令身份（上报 release/generation）随之过期，
// 复用会让新 Pod 的数据带旧代际被控制面拒绝（重启应用后运行日志/指标停更的根因），
// 也不再来回轮询已易主的 Deployment。采集循环按观察间隔自跑 Observe，把
// 最新证据推给 runtimeSidecar；worker 重启后由部署命令的 journal 重放自然恢复。
package workerexec

import (
	"context"
	"errors"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

type collectorHandle struct {
	ctx           context.Context
	cancel        context.CancelFunc
	environmentID string
	command       *platformv1.WorkerDeploymentCommand
	change        kube.RuntimeChange
	runtimeType   string
	emitter       Emitter
}

func (e *Executor) initCollectors() {
	e.collectorsMu.Lock()
	defer e.collectorsMu.Unlock()
	if e.collectors == nil {
		e.collectors = map[string]*collectorHandle{}
	}
}

// collectorKeyForEnv uniquely identifies a persistent collector per
// (workspace, application, environment) so one application deployed to multiple
// environments on the same cluster keeps independent log/metric collectors.
// Legacy commands without environment metadata keep the historical key format.
func collectorKeyForEnv(workspaceID, applicationID, environmentID, environmentSlug string) string {
	if environmentID != "" {
		return workspaceID + "|" + applicationID + "|id:" + environmentID
	}
	if environmentSlug != "" && environmentSlug != kube.EnvProd {
		return workspaceID + "|" + applicationID + "|slug:" + environmentSlug
	}
	return workspaceID + "|" + applicationID
}

// collectorKeyForSlot extends the environment-scoped collector key with the
// deployment slot so "default" and "worker" deployments of one application in
// the same (app, environment) run completely independent persistent collectors
// and heartbeats. An empty deployment name normalizes to the built-in default.
func collectorKeyForSlot(workspaceID, applicationID, environmentID, environmentSlug, deploymentName string) string {
	return collectorKeyForEnv(workspaceID, applicationID, environmentID, environmentSlug) + "|dep:" + naming.NormalizeDeploymentSlug(deploymentName)
}

// collectorKey identifies the default-environment collector for an application.
func collectorKey(workspaceID, applicationID string) string {
	return collectorKeyForEnv(workspaceID, applicationID, "", "")
}

// startRuntimeCollector 按应用幂等启动持久采集器：同一应用同一 release+generation
// 再次下发直接复用既有采集器，不叠加并发循环；release 或 generation 变化时
// 先取消旧采集器再以新命令身份启动。
//
// 除旁路采集外，采集循环还承担观察心跳：部署收敛（observeLoop 退出）后控制面
// 不再收到任何观察，last_observed_at 停止刷新，90 秒 MarkStale 会把健康应用
// 翻成「状态未知」。因此每个成功观察间隔按 Options.HeartbeatInterval 重发一条
// WorkerDeploymentObservation（LOST 时也如实补报），保持控制面视角持续新鲜。
func (e *Executor) startRuntimeCollector(command *platformv1.WorkerDeploymentCommand, change kube.RuntimeChange, runtimeType string, emitter Emitter) error {
	if command == nil || emitter == nil {
		return errors.New("workerexec: 持久采集器缺少命令或发射器")
	}
	key := collectorKeyForSlot(change.Release.WorkspaceID, change.Release.ApplicationID, command.EnvironmentId, change.Release.EnvironmentSlug, command.DeploymentName)
	e.collectorsMu.Lock()
	if e.collectors == nil {
		e.collectors = map[string]*collectorHandle{}
	}
	var stale *collectorHandle
	if handle, exists := e.collectors[key]; exists {
		if handle.change.Release.ID == change.Release.ID && handle.change.ExpectedGeneration == change.ExpectedGeneration {
			e.collectorsMu.Unlock()
			return nil
		}
		stale = handle
	}
	// Derive from the worker lifecycle context when the process bound one, so
	// StopAllCollectors/shutdown tears down every persistent collector; tests
	// and embedded use fall back to a detached background context.
	ctx, cancel := context.WithCancel(e.lifecycleContext())
	handle := &collectorHandle{ctx: ctx, cancel: cancel, environmentID: command.EnvironmentId, command: command, change: change, runtimeType: runtimeType, emitter: emitter}
	e.collectors[key] = handle
	e.collectorsMu.Unlock()
	if stale != nil {
		// release/generation 已变化：旧采集器携带的命令身份过期，立即取消让位。
		stale.cancel()
	}

	side := newRuntimeSidecar(e, command, change, emitter)
	side.start(ctx)
	e.wgCollectors.Add(1)
	go func() {
		defer e.wgCollectors.Done()
		defer side.wait()
		defer cancel()
		// 心跳计时从采集循环启动时开始：observeLoop 正在收敛观察，t=0 立即重发
		// 只会产生重复观察；快速测试默认 30s 间隔也不会看到多余心跳。
		lastHeartbeat := time.Now()
		ticker := time.NewTicker(e.options.ObserveInterval)
		defer ticker.Stop()
		for {
			// 独立观察循环：把最新证据推给旁路；部署消失即补报 LOST 后自停。
			evidence, err := e.runtime.Observe(ctx, change, runtimeType)
			if err == nil {
				side.update(evidence)
				if time.Since(lastHeartbeat) >= e.options.HeartbeatInterval {
					// 心跳分类与 observeLoop 一致（stop 恒为 false）；健康 Pod 上报
					// OBSERVED，退化时上报 WAITING_READY。发射失败时不推进计时，
					// 下轮观察成功后立即重试，采集循环绝不因心跳失败退出。
					kind, _ := classifyRuntime(evidence, false)
					if emitter.Observation(e.deploymentObservation(command, evidence, kind, "")) == nil {
						lastHeartbeat = time.Now()
					}
				}
			}
			if err != nil && apierrors.IsNotFound(err) {
				// Deployment 已消失：先如实上报 LOST 再停采集器，控制面才能把
				// 运行态从陈旧快照纠正为未知，而不是永远停留在最后一条观察。
				_ = emitter.Observation(e.deploymentObservation(command, kube.RuntimeEvidence{CollectedAt: time.Now().UTC()}, observationKindLost, ""))
				e.removeCollector(key, handle)
				return
			}
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return nil
}

// stopRuntimeCollector stops and removes the default-environment collector for
// an application; missing entries are a no-op.
func (e *Executor) stopRuntimeCollector(workspaceID, applicationID string) {
	e.stopRuntimeCollectorForEnv(workspaceID, applicationID, "", "")
}

// stopRuntimeCollectorForEnv stops and removes the collector scoped to one
// (workspace, application, environment) and the default deployment slot;
// missing entries are a no-op.
func (e *Executor) stopRuntimeCollectorForEnv(workspaceID, applicationID, environmentID, environmentSlug string) {
	e.stopRuntimeCollectorForSlot(workspaceID, applicationID, environmentID, environmentSlug, naming.DefaultDeploymentSlug)
}

// stopRuntimeCollectorForSlot stops and removes the collector scoped to one
// (workspace, application, environment, deployment slot); missing entries are
// a no-op. Stopping one slot never touches another slot's collector.
func (e *Executor) stopRuntimeCollectorForSlot(workspaceID, applicationID, environmentID, environmentSlug, deploymentName string) {
	e.stopCollectorByKey(collectorKeyForSlot(workspaceID, applicationID, environmentID, environmentSlug, deploymentName))
}

// StopAllCollectors 停止当前全部运行采集器并等待其后台协程退出，供节点停机或测试清理使用。
func (e *Executor) StopAllCollectors() {
	e.collectorsMu.Lock()
	handles := make([]*collectorHandle, 0, len(e.collectors))
	for k, h := range e.collectors {
		handles = append(handles, h)
		delete(e.collectors, k)
	}
	e.collectorsMu.Unlock()
	for _, h := range handles {
		h.cancel()
	}
	e.wgCollectors.Wait()
}

func (e *Executor) collectorHandle(workspaceID, applicationID string) *collectorHandle {
	return e.collectorHandleForEnv(workspaceID, applicationID, "", "")
}

func (e *Executor) collectorHandleForEnv(workspaceID, applicationID, environmentID, environmentSlug string) *collectorHandle {
	return e.collectorHandleForSlot(workspaceID, applicationID, environmentID, environmentSlug, naming.DefaultDeploymentSlug)
}

func (e *Executor) collectorHandleForSlot(workspaceID, applicationID, environmentID, environmentSlug, deploymentName string) *collectorHandle {
	e.collectorsMu.Lock()
	defer e.collectorsMu.Unlock()
	return e.collectors[collectorKeyForSlot(workspaceID, applicationID, environmentID, environmentSlug, deploymentName)]
}

func (e *Executor) stopCollectorByKey(key string) {
	e.collectorsMu.Lock()
	handle, ok := e.collectors[key]
	if ok {
		delete(e.collectors, key)
	}
	e.collectorsMu.Unlock()
	if ok {
		handle.cancel()
	}
}

// removeCollector 只在注册表仍指向该 handle 时移除并取消：采集循环被新
// release/generation 替换后迟到的 NotFound 自停，不得误删误杀新采集器。
func (e *Executor) removeCollector(key string, handle *collectorHandle) {
	e.collectorsMu.Lock()
	current, ok := e.collectors[key]
	if ok && current != handle {
		ok = false
	} else if ok {
		delete(e.collectors, key)
	}
	e.collectorsMu.Unlock()
	if ok {
		handle.cancel()
	}
}
