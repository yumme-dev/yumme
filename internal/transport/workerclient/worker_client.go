// Package workerclient 负责 worker 连接控制面并恢复本地执行与上报。
package workerclient

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/infra/kubetunnel"
	"github.com/yumme-dev/yumme/internal/infra/workerexec"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"google.golang.org/protobuf/proto"
)

// Executor 执行带 generation 和幂等身份的命令，生命周期独立于流连接。
type Executor interface {
	Build(context.Context, *platformv1.WorkerBuildCommand, bool, workerexec.Emitter) error
	Deploy(context.Context, *platformv1.WorkerDeploymentCommand, bool, workerexec.Emitter) error
}

var _ Executor = (*workerexec.Executor)(nil)

// retransmitCooldown keeps per-entry retransmissions from hammering the
// control plane every tick: unacked journal entries are re-sent at most
// this often instead of blindly every retransmit interval.
const retransmitCooldown = 5 * time.Second

// outboundBuffer absorbs send bursts (log chunks, observations, heartbeats)
// without blocking the receive/select loop on a momentarily slow link.
const outboundBuffer = 64

type tunnelSessionState struct {
	mu         sync.Mutex
	failOnce   sync.Once
	failedFlag atomic.Bool
	failed     bool
}

type WorkerConfig struct {
	URL, NodeID, WorkerID, Version, ServerID string
	TLS                                      *tls.Config
	Journal                                  *Journal
	Executor                                 Executor
	Tunnel                                   TunnelCommandHandler
	TriggerCronJob                           func(context.Context, *platformv1.WorkerCronTriggerCommand) (*platformv1.WorkerCronTriggerResult, error)
	NodeMetrics                              func(context.Context) *platformv1.WorkerNodeMetricBatch
	Cleanup                                  func(context.Context, *platformv1.WorkerCleanupCommand, func(context.Context) error) (done, hasVolumes bool, errorCode string)
	SystemLogs                               func(context.Context, *platformv1.WorkerSystemLogRequest) *platformv1.WorkerSystemLogResponse
	ReadRuntimeLogs                          func(context.Context, *platformv1.WorkerRuntimeLogRequest) *platformv1.WorkerRuntimeLogResponse
	// Pod-level runtime observation relayed over the same stream; nil
	// callbacks degrade to UNAVAILABLE instead of failing the stream.
	ListRuntimePods       func(context.Context, *platformv1.WorkerRuntimePodsRequest) *platformv1.WorkerRuntimePodsResponse
	ListRuntimePodEvents  func(context.Context, *platformv1.WorkerRuntimePodEventsRequest) *platformv1.WorkerRuntimePodEventsResponse
	RestartRuntimePod     func(context.Context, *platformv1.WorkerRuntimePodRestartRequest) *platformv1.WorkerRuntimePodRestartResponse
	ConfigureMachineBuild func(context.Context, *platformv1.WorkerMachineBuildConfigRequest) *platformv1.WorkerMachineBuildConfigResponse
	// PruneBuildCache 将控制面的 BuildKit 缓存清理请求落到本地 buildctl；
	// nil 时 worker 对该类请求回 UNAVAILABLE。
	PruneBuildCache func(context.Context, *platformv1.WorkerBuildCachePruneRequest) *platformv1.WorkerBuildCachePruneResponse
	// UpgradePlatform 执行受控平台自升级（迁移 Job + Deployment 换镜像）；
	// nil 时 worker 对该类请求回 UNAVAILABLE。
	UpgradePlatform func(context.Context, *platformv1.WorkerPlatformUpgradeRequest) *platformv1.WorkerPlatformUpgradeResponse
	// Backup 在本集群执行数据库备份/恢复Job；nil 时 worker 对该类命令回 UNAVAILABLE。
	Backup                                                func(context.Context, *platformv1.WorkerBackupCommand) *platformv1.WorkerBackupResult
	Heartbeat                                             func() *platformv1.WorkerHeartbeat
	Qualification                                         func(string) *platformv1.WorkerQualification
	HeartbeatInterval, ReconnectDelay, RetransmitInterval time.Duration
	MaxExecutions                                         int
	OnError                                               func(error)
	// Instrumentation 可观测性客户端选项（otelconnect 拦截器），装配层注入，
	// 两个网关 client 构造点都会附加。
	Instrumentation []connect.ClientOption
}
type deployHookStage struct {
	skip          bool
	authorizedUID string
}

func (s deployHookStage) rank() int {
	if s.skip {
		return 2
	}
	if s.authorizedUID != "" {
		return 1
	}
	return 0
}

type WorkerClient struct {
	config        WorkerConfig
	http          *http.Client
	transport     *http.Transport
	mu            sync.Mutex
	active        map[string]bool
	hookStages    map[string]deployHookStage
	pendingDeploy map[string]*platformv1.WorkerDeploymentCommand
	systemLogSem  chan struct{}
	runtimeLogSem chan struct{}
	// runtimePodSem bounds concurrent pod listing / event / restart relay
	// operations; created lazily like systemLogSem.
	runtimePodSem chan struct{}
	// machineBuildSem bounds concurrent node build-role patches relayed over
	// the stream; created lazily like systemLogSem.
	machineBuildSem chan struct{}
	// buildCachePruneSem bounds BuildKit cache prunes to one at a time: a
	// prune is disk-heavy and a second concurrent one only fights the first.
	buildCachePruneSem chan struct{}
	// platformUpgradeSem bounds platform self-upgrades to one at a time: two
	// overlapping upgrade flows would race the migration Job and the
	// Deployment re-imaging.
	platformUpgradeSem chan struct{}
	// backupSem bounds concurrent database backup/restore Jobs (created
	// lazily like the other semaphores); each one streams a full dump over
	// the cluster uplink, so four is already generous.
	backupSem chan struct{}
	running   bool
	ctx       context.Context
}

func NewWorkerClient(config WorkerConfig) (*WorkerClient, error) {
	parsed, err := url.Parse(config.URL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || config.NodeID == "" || config.WorkerID == "" || config.Journal == nil || config.Executor == nil || config.TLS == nil || config.TLS.InsecureSkipVerify || len(config.TLS.Certificates) == 0 && config.TLS.GetClientCertificate == nil {
		return nil, workerprotocol.ErrProtocol
	}
	if config.HeartbeatInterval == 0 {
		config.HeartbeatInterval = 15 * time.Second
	}
	if config.ReconnectDelay == 0 {
		config.ReconnectDelay = time.Second
	}
	if config.RetransmitInterval == 0 {
		config.RetransmitInterval = time.Second
	}
	if config.MaxExecutions == 0 {
		config.MaxExecutions = 32
	}
	if config.HeartbeatInterval < 10*time.Millisecond || config.ReconnectDelay < 10*time.Millisecond || config.RetransmitInterval < 10*time.Millisecond || config.MaxExecutions < 1 || config.MaxExecutions > 256 {
		return nil, workerprotocol.ErrProtocol
	}
	tlsConfig := config.TLS.Clone()
	tlsConfig.MinVersion = tls.VersionTLS12
	transport := &http.Transport{TLSClientConfig: tlsConfig, ForceAttemptHTTP2: true, Proxy: nil, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: time.Minute}
	httpClient := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return workerprotocol.ErrIdentity }}
	return &WorkerClient{config: config, http: httpClient, transport: transport, active: map[string]bool{}}, nil
}
func (c *WorkerClient) report(err error) {
	if err != nil && c.config.OnError != nil {
		c.config.OnError(err)
	}
}

// Run的ctx由worker进程拥有；连接断开只取消流，不取消正在跟踪的Kubernetes执行。
func (c *WorkerClient) Run(ctx context.Context) error {
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return workerprotocol.ErrProtocol
	}
	c.running = true
	c.ctx = ctx
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.running = false; c.mu.Unlock(); c.transport.CloseIdleConnections() }()
	for {
		if ctx.Err() != nil {
			return nil
		}
		err := c.runOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		c.report(err)
		// Coalesced journal mutations (log chunks, acks) must reach disk
		// before the next connection starts retransmitting from a stale
		// snapshot; a failed flush is reported but never tears down Run.
		if flushErr := c.config.Journal.Flush(); flushErr != nil {
			c.report(flushErr)
		}
		timer := time.NewTimer(c.config.ReconnectDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}
func (c *WorkerClient) runOnce(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	client := platformv1connect.NewWorkerGatewayClient(c.http, c.config.URL, append(c.config.Instrumentation, connect.WithGRPC(), connect.WithReadMaxBytes(workerprotocol.MaxStreamMessageBytes), connect.WithSendMaxBytes(workerprotocol.MaxStreamMessageBytes))...)
	stream := client.Connect(ctx)
	defer stream.CloseRequest()
	defer stream.CloseResponse()
	// 唯一发送循环拥有stream.Send；接收/执行管理器均不直接写流。
	outbound := make(chan *platformv1.WorkerEnvelope, outboundBuffer)
	sendErrors := make(chan error, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case message := <-outbound:
				if err := stream.Send(message); err != nil {
					select {
					case sendErrors <- err:
					default:
					}
					cancel()
					return
				}
			}
		}
	}()
	outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Hello{Hello: &platformv1.WorkerHello{NodeId: c.config.NodeID, WorkerId: c.config.WorkerID, Version: c.config.Version, ApplicationCleanup: c.config.Cleanup != nil}}}
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	welcome := first.GetWelcome()
	if welcome == nil || welcome.NodeId != c.config.NodeID || welcome.WorkerId != c.config.WorkerID || welcome.ConnectionEpoch < 1 || welcome.QualificationNonce == "" || (c.config.ServerID != "" && welcome.ServerId != c.config.ServerID) {
		return workerprotocol.ErrIdentity
	}
	if c.config.Qualification != nil {
		qualification := c.config.Qualification(welcome.QualificationNonce)
		if qualification != nil {
			qualification = proto.Clone(qualification).(*platformv1.WorkerQualification)
			qualification.Nonce = welcome.QualificationNonce
			outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Qualification{Qualification: qualification}}
		}
	}
	receiveErrors := make(chan error, 1)
	var tunnelMu sync.Mutex
	tunnelSessions := make(map[string]*tunnelSessionState)
	tunnelDispatcher := NewTunnelDispatcher(c.config.Tunnel, func(out *platformv1.WorkerTunnelOutput) error {
		if out.Kind == kubetunnel.KindClosed || out.Kind == kubetunnel.KindError {
			tunnelMu.Lock()
			if state := tunnelSessions[out.SessionId]; state != nil {
				state.failedFlag.Store(true)
				if tunnelSessions[out.SessionId] == state {
					delete(tunnelSessions, out.SessionId)
				}
			}
			tunnelMu.Unlock()
		}
		return c.sendTunnelOutput(ctx, out, outbound)
	})
	defer tunnelDispatcher.CloseAll()
	type tunnelCommandEntry struct {
		command *platformv1.WorkerTunnelCommand
		state   *tunnelSessionState
	}
	tunnelCommands := make(chan tunnelCommandEntry, outboundBuffer)
	removeTunnel := func(id string, state *tunnelSessionState) {
		tunnelMu.Lock()
		defer tunnelMu.Unlock()
		if tunnelSessions[id] == state {
			delete(tunnelSessions, id)
		}
	}
	cronTriggerSem := make(chan struct{}, 8)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case entry := <-tunnelCommands:
				command, state := entry.command, entry.state
				state.mu.Lock()
				if !state.failed && !state.failedFlag.Load() {
					if err := c.handleTunnelCommand(ctx, command, tunnelDispatcher, outbound); err != nil {
						c.report(err)
					}
				}
				if command.Kind == "CLOSE" {
					state.failed = true
					removeTunnel(command.SessionId, state)
				}
				state.mu.Unlock()
			}
		}
	}()
	// Exec commands run on a dedicated goroutine so Kubernetes API calls
	// (OPEN) and terminal relays never stall stream.Receive(); per-stream
	// command order is preserved and the pipeline is bounded, so a saturated
	// one drops commands instead of blocking the receive loop.
	execCommands := make(chan *platformv1.WorkerExecCommand, outboundBuffer)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case command := <-execCommands:
				if err := c.handleExecCommand(ctx, command, outbound); err != nil {
					select {
					case receiveErrors <- err:
					default:
						c.report(err)
					}
				}
			}
		}
	}()
	go func() {
		for {
			message, err := stream.Receive()
			if err != nil {
				receiveErrors <- err
				return
			}
			switch value := message.Payload.(type) {
			case *platformv1.ControlEnvelope_Ack:
				if value.Ack == nil {
					receiveErrors <- workerprotocol.ErrProtocol
					return
				}
				if value.Ack.Channel != "qualification" {
					if err := c.config.Journal.ack(value.Ack); err != nil {
						receiveErrors <- err
						return
					}
				}
			case *platformv1.ControlEnvelope_Rejection:
				if value.Rejection == nil {
					receiveErrors <- workerprotocol.ErrProtocol
					return
				}
				if value.Rejection.Channel != "qualification" {
					c.handleRejection(value.Rejection)
					continue
				}
				// 资格失败不等于断线；保留未就绪状态并允许运维发现问题。
				c.report(workerprotocol.ErrQualification)
			case *platformv1.ControlEnvelope_BuildCommand:
				if err := c.startBuild(parent, value.BuildCommand); err != nil {
					if errors.Is(err, workerprotocol.ErrSpoolFull) {
						// Per-command capacity exhaustion is not a stream
						// failure: report it and keep the mTLS stream healthy.
						c.report(err)
						continue
					}
					receiveErrors <- err
					return
				}
			case *platformv1.ControlEnvelope_DeploymentCommand:
				if err := c.startDeployment(parent, value.DeploymentCommand); err != nil {
					if errors.Is(err, workerprotocol.ErrSpoolFull) {
						c.report(err)
						continue
					}
					receiveErrors <- err
					return
				}
			case *platformv1.ControlEnvelope_TunnelCommand:
				if value.TunnelCommand == nil {
					receiveErrors <- workerprotocol.ErrProtocol
					return
				}
				command := value.TunnelCommand
				tunnelMu.Lock()
				state := tunnelSessions[command.SessionId]
				if state == nil && command.Kind == "OPEN" && len(tunnelSessions) < 256 {
					state = &tunnelSessionState{}
					tunnelSessions[command.SessionId] = state
				}
				tunnelMu.Unlock()
				if state == nil {
					if command.Kind == "OPEN" {
						go c.failSaturatedTunnel(ctx, command.SessionId, tunnelDispatcher, outbound)
					}
					continue
				}
				if state.failedFlag.Load() {
					continue
				}
				timer := time.NewTimer(tunnelCommandEnqueueTimeout)
				select {
				case tunnelCommands <- tunnelCommandEntry{command, state}:
					timer.Stop()
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
					state.failOnce.Do(func() {
						state.failedFlag.Store(true)
						go func() {
							state.mu.Lock()
							state.failed = true
							c.failSaturatedTunnel(ctx, command.SessionId, tunnelDispatcher, outbound)
							removeTunnel(command.SessionId, state)
							state.mu.Unlock()
						}()
					})
				}

			case *platformv1.ControlEnvelope_CronTrigger:
				if value.CronTrigger == nil {
					receiveErrors <- workerprotocol.ErrProtocol
					return
				}
				c.handleCronTrigger(ctx, value.CronTrigger, cronTriggerSem, outbound)
			case *platformv1.ControlEnvelope_ExecCommand:
				if value.ExecCommand == nil {
					receiveErrors <- workerprotocol.ErrProtocol
					return
				}
				select {
				case execCommands <- value.ExecCommand:
				default:
					c.report(fmt.Errorf("exec command dropped, pipeline saturated: session=%s kind=%s", value.ExecCommand.SessionId, value.ExecCommand.Kind))
				}
			case *platformv1.ControlEnvelope_ApplicationCleanup:
				if err := c.startCleanup(ctx, client, welcome.ConnectionEpoch, value.ApplicationCleanup, outbound); err != nil {
					receiveErrors <- err
					return
				}
			case *platformv1.ControlEnvelope_SystemLogRequest:
				c.handleSystemLogRequest(ctx, value.SystemLogRequest, outbound)
			case *platformv1.ControlEnvelope_RuntimeLogRequest:
				c.handleRuntimeLogRequest(ctx, value.RuntimeLogRequest, outbound)
			case *platformv1.ControlEnvelope_RuntimePodsRequest:
				c.handleRuntimePodsRequest(ctx, value.RuntimePodsRequest, outbound)
			case *platformv1.ControlEnvelope_RuntimePodEventsRequest:
				c.handleRuntimePodEventsRequest(ctx, value.RuntimePodEventsRequest, outbound)
			case *platformv1.ControlEnvelope_RuntimePodRestartRequest:
				c.handleRuntimePodRestartRequest(ctx, value.RuntimePodRestartRequest, outbound)
			case *platformv1.ControlEnvelope_MachineBuildConfigRequest:
				c.handleMachineBuildConfigRequest(ctx, value.MachineBuildConfigRequest, outbound)
			case *platformv1.ControlEnvelope_BuildCachePruneRequest:
				c.handleBuildCachePruneRequest(ctx, value.BuildCachePruneRequest, outbound)
			case *platformv1.ControlEnvelope_PlatformUpgradeRequest:
				c.handlePlatformUpgradeRequest(ctx, value.PlatformUpgradeRequest, outbound)
			case *platformv1.ControlEnvelope_BackupCommand:
				c.handleBackupCommand(ctx, value.BackupCommand, outbound)
			default:
				receiveErrors <- workerprotocol.ErrProtocol
				return
			}
		}
	}()
	heartbeat := time.NewTicker(c.config.HeartbeatInterval)
	defer heartbeat.Stop()
	retransmit := time.NewTicker(c.config.RetransmitInterval)
	defer retransmit.Stop()
	lastSent := make(map[string]time.Time)
	pending := func() error {
		messages, err := c.config.Journal.pending()
		if err != nil {
			return err
		}
		type retransmitCandidate struct {
			message *platformv1.WorkerEnvelope
			key     string
		}
		candidates := make([]retransmitCandidate, 0, len(messages))
		live := make(map[string]bool, len(messages))
		for _, message := range messages {
			channel, id, seq, err := eventIdentity(message)
			if err != nil {
				return err
			}
			key := channel + "|" + id + "|" + strconv.FormatInt(seq, 10)
			candidates = append(candidates, retransmitCandidate{message: message, key: key})
			live[key] = true
		}
		// Drop cooldown state for entries no longer pending (acked or
		// resynced) so the map stays proportional to the journal.
		for key := range lastSent {
			if !live[key] {
				delete(lastSent, key)
			}
		}
		for _, candidate := range candidates {
			if sent, ok := lastSent[candidate.key]; ok && time.Since(sent) < retransmitCooldown {
				continue
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case outbound <- candidate.message:
				lastSent[candidate.key] = time.Now()
			default:
				// outbound full: stop pushing for this tick instead of
				// blocking the main select loop indefinitely.
				return nil
			}
		}
		return nil
	}
	if err := pending(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-sendErrors:
			return err
		case err := <-receiveErrors:
			return err
		case <-heartbeat.C:
			value := &platformv1.WorkerHeartbeat{}
			if c.config.Heartbeat != nil {
				value = c.config.Heartbeat()
			}
			if value == nil {
				return workerprotocol.ErrProtocol
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Heartbeat{Heartbeat: value}}:
			}
			if c.config.NodeMetrics != nil {
				metricCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				batch := c.config.NodeMetrics(metricCtx)
				cancel()
				if batch != nil {
					for _, chunk := range splitNodeMetricBatch(batch) {
						select {
						case outbound <- &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_NodeMetricBatch{NodeMetricBatch: chunk}}:
						default:
							c.report(fmt.Errorf("node metrics dropped: pipeline saturated"))
						}
					}
				}
			}
		case <-retransmit.C:
			if err := pending(); err != nil {
				return err
			}
		}
	}
}

// handleRejection discards the journal entry named by a business rejection
// (for example a redelivery the control plane refuses): a rejected entry is
// never accepted later, so unbounded retransmission would only cause
// reconnect storms and interrupt heartbeats. For SEQUENCE_CONFLICT on the
// deployment observation channel it instead resyncs the whole stream to the
// control plane's expected next sequence: stateless k3s workers lose their
// journal across restarts, so every queued entry may be permanently mismatched
// and only wholesale resync prevents cascading conflicts. Reporting keeps the
// stream alive.
func (c *WorkerClient) handleRejection(rejection *platformv1.WorkerRejection) {
	if rejection.Code == "RETRY_LATER" {
		// The control plane asked to retry this exact sequence later (for
		// example after a transient post-commit log store failure): keep the
		// entry pending in the journal so retransmission replays the same seq
		// and seals Done only after a terminal ack.
		c.report(fmt.Errorf("worker暂缓重试: channel=%s code=%s execution=%s seq=%d", rejection.Channel, rejection.Code, rejection.ExecutionId, rejection.Seq))
		return
	}
	if rejection.Code == "SEQUENCE_CONFLICT" && rejection.ExpectedNextSeq > 0 && rejection.Channel == "deployment" {
		if err := c.config.Journal.resyncSequence(rejection.Channel, rejection.ExecutionId, rejection.ExpectedNextSeq); err != nil {
			c.report(fmt.Errorf("worker序号重同步失败: %w", err))
		}
	} else if err := c.config.Journal.discard(rejection.Channel, rejection.ExecutionId, rejection.Seq); err != nil {
		c.report(fmt.Errorf("worker拒绝条目丢弃失败: %w", err))
	}
	c.report(fmt.Errorf("worker被拒绝: channel=%s code=%s execution=%s seq=%d expected_next_seq=%d", rejection.Channel, rejection.Code, rejection.ExecutionId, rejection.Seq, rejection.ExpectedNextSeq))
}

// CheckGeneration 使用与工作流相同的已验证 mTLS 连接；每次 Kubernetes 写入前调用，
// 不把某次成功校验缓存为永久权限。连接异常或身份撤销均失败关闭。
func (c *WorkerClient) CheckGeneration(ctx context.Context, request *platformv1.WorkerGenerationRequest) error {
	if request == nil {
		return workerprotocol.ErrProtocol
	}
	client := platformv1connect.NewWorkerGatewayClient(c.http, c.config.URL, append(c.config.Instrumentation, connect.WithGRPC(), connect.WithReadMaxBytes(workerprotocol.MaxStreamMessageBytes), connect.WithSendMaxBytes(workerprotocol.MaxStreamMessageBytes))...)
	response, err := client.CheckGeneration(ctx, connect.NewRequest(request))
	if err != nil {
		return err
	}
	if response.Msg == nil || !response.Msg.Current {
		return workerprotocol.ErrIdentity
	}
	return nil
}

func (c *WorkerClient) startBuild(ctx context.Context, command *platformv1.WorkerBuildCommand) error {
	if command == nil || command.AttemptId == "" || command.StableJobName == "" || command.NodeId != c.config.NodeID || command.WorkerId != c.config.WorkerID {
		return workerprotocol.ErrIdentity
	}
	command = proto.Clone(command).(*platformv1.WorkerBuildCommand)
	if command.Action != "RUN" && command.Action != "CANCEL" && command.Action != "RECONCILE" {
		return workerprotocol.ErrProtocol
	}
	fingerprint, err := buildFingerprint(command)
	if err != nil {
		return err
	}
	execute := func(reconcile bool, emitter workerexec.Emitter) error {
		return c.config.Executor.Build(ctx, command, reconcile, emitter)
	}
	// Host builds and source acquires can hang forever: enforce the control
	// plane's absolute deadline on the execution context (parent cancellation
	// still propagates). CANCEL keeps the parent context so a stale deadline
	// can never prevent cancellation itself from running.
	if command.DeadlineUnix > 0 && command.Action != "CANCEL" {
		deadline := time.Unix(command.DeadlineUnix, 0)
		execute = func(reconcile bool, emitter workerexec.Emitter) error {
			deadlineCtx, cancel := context.WithDeadline(ctx, deadline)
			defer cancel()
			return c.config.Executor.Build(deadlineCtx, command, reconcile, emitter)
		}
	}
	return c.start(ctx, "build:"+command.AttemptId, command.Action, fingerprint, execute)
}
func (c *WorkerClient) startDeployment(ctx context.Context, command *platformv1.WorkerDeploymentCommand) error {
	if command == nil || command.OperationId == "" || command.Generation < 1 || command.NodeId != c.config.NodeID || command.WorkerId != c.config.WorkerID {
		return workerprotocol.ErrIdentity
	}
	switch command.Action {
	case "DEPLOY", "ROLLBACK", "RECOVERY", "RESTART", "STOP", "START", "RECONCILE":
	default:
		return workerprotocol.ErrProtocol
	}
	command = proto.Clone(command).(*platformv1.WorkerDeploymentCommand)
	fingerprint, err := deploymentFingerprint(command)
	if err != nil {
		return err
	}
	if err := c.config.Journal.generationForSlot(command.DeploymentId, command.WorkspaceId+":"+command.ApplicationId, command.Generation); err != nil {
		return err
	}
	// Stateless workers (k3s) restart with an empty observation journal: the
	// control plane carries NextEventSeq on every (re)delivery so the first
	// new observation resumes the control plane's dedup sequence without
	// local persistent state. Seed before c.start so the executor's first
	// observation is appended at NextEventSeq. Seeding only moves forward;
	// next_event_seq advances on every redelivery and is therefore excluded
	// from deploymentFingerprint (see deploymentFingerprint).
	if command.NextEventSeq > 1 {
		if err := c.config.Journal.seedSequence("deployment", command.OperationId, command.NextEventSeq); err != nil {
			return err
		}
	}
	// 观察恢复用独立 journal 执行键：journal spool 跨重启持久化原 DEPLOY 指纹，
	// RECONCILE 的 Action 不同必然指纹失配（workerprotocol.ErrProtocol）；独立键让恢复与原操作
	// 的重投证据互不干扰，恢复完成与否都不封存原操作。
	key := "deployment:" + command.OperationId
	if command.Action == "RECONCILE" {
		key += ":RECONCILE"
	}
	return c.startDeployExecution(ctx, key, fingerprint, command)
}
func (c *WorkerClient) startDeployExecution(ctx context.Context, key, fingerprint string, command *platformv1.WorkerDeploymentCommand) error {
	activeKey := "deployment:" + command.OperationId
	stage := deployHookStage{command.SkipPreDeployHook, command.AuthorizedHookJobUid}
	c.mu.Lock()
	if c.hookStages == nil {
		c.hookStages = make(map[string]deployHookStage)
		c.pendingDeploy = make(map[string]*platformv1.WorkerDeploymentCommand)
	}
	if c.active[activeKey] {
		highest := c.hookStages[activeKey].rank()
		if pending := c.pendingDeploy[activeKey]; pending != nil {
			pendingRank := (deployHookStage{pending.SkipPreDeployHook, pending.AuthorizedHookJobUid}).rank()
			if pendingRank > highest {
				highest = pendingRank
			}
		}
		if stage.rank() > highest {
			c.pendingDeploy[activeKey] = command
		}
		c.mu.Unlock()
		return nil
	}
	if len(c.active) >= c.config.MaxExecutions {
		c.mu.Unlock()
		return workerprotocol.ErrSpoolFull
	}
	if err := c.config.Journal.bindDeployment(key, generationKey(command.DeploymentId, command.WorkspaceId+":"+command.ApplicationId), command.Generation); err != nil {
		c.mu.Unlock()
		return err
	}
	reconcile, done, err := c.config.Journal.begin(key, fingerprint)
	if err != nil {
		c.mu.Unlock()
		return err
	}
	if err := c.config.Journal.bindDeployment(key, generationKey(command.DeploymentId, command.WorkspaceId+":"+command.ApplicationId), command.Generation); err != nil {
		c.mu.Unlock()
		return err
	}
	if done && command.Action != "RECONCILE" {
		c.mu.Unlock()
		return nil
	}
	c.active[activeKey] = true
	c.hookStages[activeKey] = stage
	c.mu.Unlock()
	go func() {
		for {
			emitter := &journalEmitter{journal: c.config.Journal}
			if err := c.config.Executor.Deploy(ctx, command, reconcile || done, emitter); err != nil {
				c.report(err)
			} else if err := emitter.failure(); err != nil {
				c.report(err)
			}
			c.mu.Lock()
			next := c.pendingDeploy[activeKey]
			delete(c.pendingDeploy, activeKey)
			if next == nil {
				delete(c.active, activeKey)
				delete(c.hookStages, activeKey)
				c.mu.Unlock()
				return
			}
			c.hookStages[activeKey] = deployHookStage{next.SkipPreDeployHook, next.AuthorizedHookJobUid}
			command = next
			reconcile = true
			done = false
			c.mu.Unlock()
		}
	}()
	return nil
}
func (c *WorkerClient) start(ctx context.Context, key, action, fingerprint string, execute func(bool, workerexec.Emitter) error) error {
	activeKey := key
	if action == "CANCEL" || action == "RECONCILE" {
		activeKey = key + ":" + action
	}
	c.mu.Lock()
	if c.active[activeKey] {
		c.mu.Unlock()
		return nil
	}
	if len(c.active) >= c.config.MaxExecutions {
		c.mu.Unlock()
		return workerprotocol.ErrSpoolFull
	}
	reconcile, done, err := c.config.Journal.begin(key, fingerprint)
	if err != nil {
		c.mu.Unlock()
		return err
	}
	if done && action != "CANCEL" && action != "RECONCILE" {
		c.mu.Unlock()
		return nil
	}
	c.active[activeKey] = true
	c.mu.Unlock()
	go func() {
		defer func() { c.mu.Lock(); delete(c.active, activeKey); c.mu.Unlock() }()
		emitter := &journalEmitter{journal: c.config.Journal}
		err := execute(reconcile || done, emitter)
		if err != nil {
			c.report(err)
			return
		}
		if err := emitter.failure(); err != nil {
			c.report(err)
			return
		}
		// 长期运行观察与阶段性查询返回 nil 不代表终态；只有已持久化的终态证据
		// 能封存构建。取消/查询可能与原任务并发，不得封存仍在执行的原操作。
		if action == "RUN" && emitter.terminalBuild() {
			c.report(c.config.Journal.done(key))
		}
	}()
	return nil
}

type journalEmitter struct {
	journal  *Journal
	mu       sync.Mutex
	err      error
	terminal bool
}

func (e *journalEmitter) persist(value *platformv1.WorkerEnvelope) error {
	err := e.journal.append(value)
	if err != nil {
		e.mu.Lock()
		e.err = errors.Join(e.err, err)
		e.mu.Unlock()
	}
	return err
}
func (e *journalEmitter) failure() error      { e.mu.Lock(); defer e.mu.Unlock(); return e.err }
func (e *journalEmitter) terminalBuild() bool { e.mu.Lock(); defer e.mu.Unlock(); return e.terminal }
func (e *journalEmitter) BuildEvent(value *platformv1.WorkerBuildEvent) error {
	if value == nil {
		return workerprotocol.ErrProtocol
	}
	err := e.persist(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildEvent{BuildEvent: value}})
	if err == nil && (value.Kind == "SUCCEEDED" || value.Kind == "FAILED" || value.Kind == "STOPPED") {
		e.mu.Lock()
		e.terminal = true
		e.mu.Unlock()
	}
	return err
}
func (e *journalEmitter) BuildLog(value *platformv1.WorkerBuildLog) error {
	if value == nil {
		return workerprotocol.ErrProtocol
	}
	return e.persist(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildLog{BuildLog: value}})
}
func (e *journalEmitter) Observation(value *platformv1.WorkerDeploymentObservation) error {
	if value == nil {
		return workerprotocol.ErrProtocol
	}
	return e.persist(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_DeploymentObservation{DeploymentObservation: value}})
}
func (e *journalEmitter) RuntimeMetric(value *platformv1.WorkerRuntimeMetric) error {
	if value == nil {
		return workerprotocol.ErrProtocol
	}
	return e.persist(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimeMetric{RuntimeMetric: value}})
}

func splitNodeMetricBatch(batch *platformv1.WorkerNodeMetricBatch) []*platformv1.WorkerNodeMetricBatch {
	if batch == nil {
		return nil
	}
	var result []*platformv1.WorkerNodeMetricBatch
	for start := 0; start < len(batch.Samples); start += workerprotocol.ClusterMachineLimit {
		end := min(start+workerprotocol.ClusterMachineLimit, len(batch.Samples))
		result = append(result, &platformv1.WorkerNodeMetricBatch{ClusterNodeUid: batch.ClusterNodeUid, Samples: batch.Samples[start:end]})
	}
	return result
}
