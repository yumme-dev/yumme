package workerclient

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"google.golang.org/protobuf/proto"
)

const maxAttemptLogBytes = 20 << 20

// maxTrackedExecutions bounds tracked executions; only active (non-done) or
// unacked executions count against it because completed executions with no
// pending entries are compacted away on the paths below.
const maxTrackedExecutions = 1024

// completedDedupWindow keeps this many most-recently-completed executions so
// immediate redelivery of the same command is still detected as duplicate;
// older completed executions are evicted with their bookkeeping.
const completedDedupWindow = 256

// journalFlushInterval drives the coalesced background flush of high-frequency
// mutations (log chunks, acks); critical transitions still flush inline.
const journalFlushInterval = 50 * time.Millisecond

type journalEntry struct {
	Channel, ExecutionID string
	Seq                  int64
	Payload              []byte
}
type journalExecution struct {
	Fingerprint string
	Slot        string
	Generation  int64
	Done        bool
	// Order is a monotonic completion counter identifying the most recently
	// completed executions during compaction. Legacy snapshots carry Order 0
	// and simply compact first, which is safe: Version stays 1.
	Order uint64
}
type journalState struct {
	Version     int
	Entries     []journalEntry
	Sequences   map[string]int64
	LogBytes    map[string]int64
	Truncated   map[string]bool
	Executions  map[string]journalExecution
	Generations map[string]int64
}

// Journal 用0600快照、同目录原子替换及文件/目录fsync保存待确认事件；不持久化调度秘密。
// 占满时失败关闭，不删除未ACK的成功/失败状态；运维需恢复连接或明确处理磁盘容量。
// 关键状态转换（begin/done/generation/序号播种/终态事件）同步落盘；高频日志块
// 与 ACK 在内存中合并，由后台 flusher 周期性写盘，不再阻塞流接收循环。
type Journal struct {
	mu        sync.Mutex
	directory string
	root      *os.Root
	maxBytes  int64
	state     journalState
	// dirty marks state mutated in memory but not yet persisted by the
	// coalesced flusher (high-frequency log appends and acks).
	dirty bool
	// completedCounter is the monotonic source of journalExecution.Order.
	completedCounter uint64
	// flushKick wakes the flusher as soon as dirty work exists; flushStop /
	// flushDone own the flusher lifecycle.
	flushKick chan struct{}
	flushStop chan struct{}
	flushDone chan struct{}
	closeOnce sync.Once
	closeErr  error
}

func OpenJournal(directory string, maxBytes int64) (*Journal, error) {
	if directory == "" {
		return nil, workerprotocol.ErrProtocol
	}
	if maxBytes == 0 {
		maxBytes = 64 << 20
	}
	if maxBytes < 1<<20 || maxBytes > 256<<20 {
		return nil, workerprotocol.ErrProtocol
	}
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absolute, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(absolute)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, workerprotocol.ErrProtocol
	}
	if info.Mode().Perm()&0077 != 0 {
		return nil, workerprotocol.ErrProtocol
	}
	root, err := os.OpenRoot(absolute)
	if err != nil {
		return nil, err
	}
	journal := &Journal{directory: absolute, root: root, maxBytes: maxBytes, state: journalState{Version: 1, Sequences: map[string]int64{}, LogBytes: map[string]int64{}, Truncated: map[string]bool{}, Executions: map[string]journalExecution{}, Generations: map[string]int64{}}, flushKick: make(chan struct{}, 1), flushStop: make(chan struct{}), flushDone: make(chan struct{})}
	file, err := root.Open("journal.json")
	if errors.Is(err, os.ErrNotExist) {
		go journal.flushLoop()
		return journal, nil
	}
	if err != nil {
		root.Close()
		return nil, err
	}
	defer file.Close()
	fileInfo, err := file.Stat()
	if err != nil || !fileInfo.Mode().IsRegular() || fileInfo.Mode().Perm() != 0600 || fileInfo.Size() > maxBytes {
		root.Close()
		return nil, workerprotocol.ErrProtocol
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		root.Close()
		return nil, workerprotocol.ErrSpoolFull
	}
	if err := json.Unmarshal(data, &journal.state); err != nil {
		root.Close()
		return nil, workerprotocol.ErrProtocol
	}
	// 版本不匹配 = 指纹算法或状态结构升级：旧 spool 的执行指纹与新代码必然
	// 失配（workerprotocol.ErrProtocol 死循环），重置为新 spool 重新开始——观察与幂等事实在
	// 控制面持久化，重放只会重执行未完成操作，安全。
	if journal.state.Version != 1 {
		journal.state = journalState{Version: 1, Sequences: map[string]int64{}, LogBytes: map[string]int64{}, Truncated: map[string]bool{}, Entries: []journalEntry{}, Executions: map[string]journalExecution{}, Generations: map[string]int64{}}
		if err := journal.save(); err != nil {
			root.Close()
			return nil, err
		}
	}
	if journal.state.Sequences == nil || journal.state.LogBytes == nil || journal.state.Truncated == nil || journal.state.Executions == nil || journal.state.Generations == nil {
		root.Close()
		return nil, workerprotocol.ErrProtocol
	}
	for _, entry := range journal.state.Entries {
		var message platformv1.WorkerEnvelope
		if err := proto.Unmarshal(entry.Payload, &message); err != nil {
			root.Close()
			return nil, workerprotocol.ErrProtocol
		}
		channel, id, seq, err := eventIdentity(&message)
		if err != nil || channel != entry.Channel || id != entry.ExecutionID || seq != entry.Seq {
			root.Close()
			return nil, workerprotocol.ErrProtocol
		}
	}
	// Resume the completion counter above any persisted order so newly
	// completed executions always sort newer than reloaded ones.
	for _, value := range journal.state.Executions {
		if value.Order > journal.completedCounter {
			journal.completedCounter = value.Order
		}
	}
	go journal.flushLoop()
	return journal, nil
}
func (j *Journal) Close() error {
	j.closeOnce.Do(func() {
		close(j.flushStop)
		<-j.flushDone
		j.mu.Lock()
		if j.dirty {
			j.closeErr = j.save()
		}
		j.mu.Unlock()
		j.closeErr = errors.Join(j.closeErr, j.root.Close())
	})
	return j.closeErr
}

// flushLoop coalesces high-frequency journal mutations into periodic disk
// writes so log appends and acks never stall the worker stream on fsync.
// Failures keep the dirty flag so the next tick retries; callers observe the
// latest error through Flush and Close.
func (j *Journal) flushLoop() {
	defer close(j.flushDone)
	ticker := time.NewTicker(journalFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-j.flushStop:
			return
		case <-j.flushKick:
		case <-ticker.C:
		}
		// Coalesce bursts: one snapshot per wake covers concurrent mutations.
		select {
		case <-j.flushKick:
		default:
		}
		_ = j.Flush()
	}
}

// Flush persists pending high-frequency mutations to disk; it is a no-op
// when nothing is dirty and safe to call concurrently.
func (j *Journal) Flush() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.dirty {
		return nil
	}
	return j.save()
}
func (j *Journal) save() error {
	data, err := json.Marshal(j.state)
	if err != nil {
		return err
	}
	if err := j.writeSnapshot(data); err != nil {
		return err
	}
	j.dirty = false
	return nil
}

// writeSnapshot atomically replaces journal.json with the pre-marshaled
// snapshot bytes (0600, fsync on file and directory). Callers hold j.mu.
func (j *Journal) writeSnapshot(data []byte) error {
	if int64(len(data)) > j.maxBytes {
		return workerprotocol.ErrSpoolFull
	}
	file, err := j.root.OpenFile("journal.tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := file.Chmod(0600); err != nil {
		file.Close()
		return err
	}
	_, writeErr := file.Write(data)
	syncErr := file.Sync()
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := j.root.Rename("journal.tmp", "journal.json"); err != nil {
		return err
	}
	directory, err := j.root.Open(".")
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func (j *Journal) markDirtyLocked() {
	j.dirty = true
	select {
	case j.flushKick <- struct{}{}:
	default:
	}
}
func eventIdentity(message *platformv1.WorkerEnvelope) (string, string, int64, error) {
	switch value := message.Payload.(type) {
	case *platformv1.WorkerEnvelope_BuildEvent:
		if value.BuildEvent != nil {
			return "build-event", value.BuildEvent.AttemptId, value.BuildEvent.Seq, nil
		}
	case *platformv1.WorkerEnvelope_BuildLog:
		if value.BuildLog != nil {
			return "build-log", value.BuildLog.AttemptId, value.BuildLog.Seq, nil
		}
	case *platformv1.WorkerEnvelope_DeploymentObservation:
		if value.DeploymentObservation != nil {
			return "deployment", value.DeploymentObservation.OperationId, value.DeploymentObservation.Seq, nil
		}
	case *platformv1.WorkerEnvelope_RuntimeMetric:
		if value.RuntimeMetric != nil {
			// 采样没有独立序号，采集毫秒时间同时充当 journal 序号与控制面幂等键；
			// 与 WorkerAck.Seq 对账即可清理对应待确认条目。
			return "runtime-metric", value.RuntimeMetric.PodUid, value.RuntimeMetric.CollectedUnixMilli, nil
		}
	}
	return "", "", 0, workerprotocol.ErrProtocol
}
func setEventSequence(message *platformv1.WorkerEnvelope, seq int64) {
	switch value := message.Payload.(type) {
	case *platformv1.WorkerEnvelope_BuildEvent:
		value.BuildEvent.Seq = seq
	case *platformv1.WorkerEnvelope_BuildLog:
		value.BuildLog.Seq = seq
	case *platformv1.WorkerEnvelope_DeploymentObservation:
		value.DeploymentObservation.Seq = seq
	}
}

func (j *Journal) append(message *platformv1.WorkerEnvelope) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	message = proto.Clone(message).(*platformv1.WorkerEnvelope)
	channel, id, seq, err := eventIdentity(message)
	if err != nil || id == "" || len(id) > 128 || seq < 0 {
		return workerprotocol.ErrProtocol
	}
	key := channel + ":" + id
	oldLog, oldTruncated := j.state.LogBytes[id], j.state.Truncated[id]
	if log := message.GetBuildLog(); log != nil {
		if len(log.Content) > 16<<10 {
			return workerprotocol.ErrProtocol
		}
		if j.state.Truncated[id] {
			return nil
		}
		if oldLog+int64(len(log.Content)) > maxAttemptLogBytes {
			log.Content = []byte("\n[平台提示：构建日志已截断，关键状态继续上报]\n")
			log.Truncated = true
			j.state.Truncated[id] = true
		} else {
			j.state.LogBytes[id] += int64(len(log.Content))
		}
	}
	// 采样没有独立序号字段，采集毫秒时间充当 journal 序号；0 不是合法采集时间。
	if channel == "runtime-metric" && seq <= 0 {
		return workerprotocol.ErrProtocol
	}
	oldSeq := j.state.Sequences[key]
	if seq == 0 {
		seq = oldSeq + 1
		setEventSequence(message, seq)
	}
	payload, err := (proto.MarshalOptions{Deterministic: true}).Marshal(message)
	if err != nil {
		return err
	}
	if seq <= oldSeq {
		for _, entry := range j.state.Entries {
			if entry.Channel == channel && entry.ExecutionID == id && entry.Seq == seq && bytes.Equal(entry.Payload, payload) {
				j.state.LogBytes[id], j.state.Truncated[id] = oldLog, oldTruncated
				return nil
			}
		}
		j.state.LogBytes[id], j.state.Truncated[id] = oldLog, oldTruncated
		return workerprotocol.ErrProtocol
	}
	// 采样间隔不固定，允许跳号；只拒绝时间回退与同键异值（上面的 seq<=oldSeq 分支）。
	if channel != "runtime-metric" && seq != oldSeq+1 {
		j.state.LogBytes[id], j.state.Truncated[id] = oldLog, oldTruncated
		return workerprotocol.ErrProtocol
	}
	entry := journalEntry{Channel: channel, ExecutionID: id, Seq: seq, Payload: payload}
	j.state.Entries = append(j.state.Entries, entry)
	j.state.Sequences[key] = seq
	// Marshal once: the same bytes feed both the capacity guards and the
	// snapshot write, removing the previous per-chunk double marshal.
	data, err := json.Marshal(j.state)
	if err == nil && channel == "build-log" {
		// 给关键状态保留1MiB空间，日志满时不能阻塞成功/停止事实的持久发送。
		if int64(len(data)) > j.maxBytes-(1<<20) {
			err = workerprotocol.ErrSpoolFull
		}
	}
	if err != nil {
		j.state.Entries = j.state.Entries[:len(j.state.Entries)-1]
		j.state.Sequences[key] = oldSeq
		j.state.LogBytes[id], j.state.Truncated[id] = oldLog, oldTruncated
		return err
	}
	rollback := func() {
		j.state.Entries = j.state.Entries[:len(j.state.Entries)-1]
		j.state.Sequences[key] = oldSeq
		j.state.LogBytes[id], j.state.Truncated[id] = oldLog, oldTruncated
	}
	if channel == "build-event" || channel == "deployment" {
		// Critical durability transition: terminal build facts and deployment
		// observations flush synchronously so crash recovery invariants hold.
		// writeSnapshot persists the whole state, including earlier coalesced
		// mutations, so a successful write clears the dirty flag.
		if err := j.writeSnapshot(data); err != nil {
			rollback()
			return err
		}
		j.dirty = false
		return nil
	}
	// High-frequency log/metric chunks take the coalesced path: mutate
	// memory, mark dirty and wake the flusher without ever fsyncing inline.
	j.markDirtyLocked()
	return nil
}
func (j *Journal) ack(value *platformv1.WorkerAck) error {
	if value == nil || value.Seq < 1 {
		return workerprotocol.ErrProtocol
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	index := -1
	for i, entry := range j.state.Entries {
		if entry.Channel == value.Channel && entry.ExecutionID == value.ExecutionId && entry.Seq == value.Seq {
			index = i
			break
		}
	}
	if index < 0 {
		return nil
	}
	if value.Channel == "deployment" && (value.State == "SUCCEEDED" || value.State == "FAILED" || value.State == "CANCELED" || value.State == "STOPPED") {
		for _, key := range []string{"deployment:" + value.ExecutionId, "deployment:" + value.ExecutionId + ":RECONCILE"} {
			if execution, ok := j.state.Executions[key]; ok && !execution.Done {
				j.completedCounter++
				execution.Done, execution.Order = true, j.completedCounter
				j.state.Executions[key] = execution
			}
		}
	}
	old := j.state.Entries
	j.state.Entries = append(append([]journalEntry(nil), old[:index]...), old[index+1:]...)
	lastForStream := true
	for _, entry := range j.state.Entries {
		if entry.Channel == value.Channel && entry.ExecutionID == value.ExecutionId {
			lastForStream = false
			break
		}
	}
	// The ack may have fully drained a completed execution: compact now so
	// its bookkeeping does not linger forever.
	if lastForStream {
		j.pruneCompletedLocked()
	}
	// Acks are high-frequency: mutate memory and coalesce the disk write.
	// A crash before the flush only loses the ack itself; the entry is then
	// redelivered at-least-once, which the control plane deduplicates.
	j.markDirtyLocked()
	return nil
}

func (j *Journal) discard(channel, executionID string, seq int64) error {
	return j.ack(&platformv1.WorkerAck{Channel: channel, ExecutionId: executionID, Seq: seq})
}

// seedSequence advances a stream's next sequence to nextSeq-1 so the first
// newly appended event is numbered nextSeq. The control plane carries
// NextEventSeq on deployment commands because stateless k3s workers must not
// rely on local journal history after a restart. Seeding only moves forward:
// an already higher local sequence is never rewound, and inert arguments
// (nextSeq <= 1, empty identity) are a no-op.
func (j *Journal) seedSequence(channel, executionID string, nextSeq int64) error {
	if nextSeq <= 1 || channel == "" || executionID == "" {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	key := channel + ":" + executionID
	old, exists := j.state.Sequences[key]
	if exists && old >= nextSeq-1 {
		return nil
	}
	j.state.Sequences[key] = nextSeq - 1
	if err := j.save(); err != nil {
		if exists {
			j.state.Sequences[key] = old
		} else {
			delete(j.state.Sequences, key)
		}
		return err
	}
	return nil
}

// resyncSequence applies a control-plane SEQUENCE_CONFLICT hint for the
// deployment observation channel. It rewrites the stream's next sequence to
// expectedNextSeq-1 and drops every queued entry for that (channel,
// executionID) whose sequence mismatches expectedNextSeq: those entries can
// never be accepted, and fresh observations are appended starting at
// expectedNextSeq immediately after, so keeping them would only cause cascading
// conflicts. Other channels keep the plain single-entry discard because the
// control plane cannot reseed their sequences.
func (j *Journal) resyncSequence(channel, executionID string, expectedNextSeq int64) error {
	if channel != "deployment" {
		return nil
	}
	if expectedNextSeq < 1 || executionID == "" {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	key := channel + ":" + executionID
	oldSeq := j.state.Sequences[key]
	oldEntries := j.state.Entries
	kept := make([]journalEntry, 0, len(oldEntries))
	for _, entry := range oldEntries {
		if entry.Channel == channel && entry.ExecutionID == executionID && entry.Seq != expectedNextSeq {
			continue
		}
		kept = append(kept, entry)
	}
	j.state.Sequences[key] = expectedNextSeq - 1
	j.state.Entries = kept
	if err := j.save(); err != nil {
		j.state.Sequences[key] = oldSeq
		j.state.Entries = oldEntries
		return err
	}
	return nil
}
func (j *Journal) pending() ([]*platformv1.WorkerEnvelope, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	result := make([]*platformv1.WorkerEnvelope, 0, len(j.state.Entries))
	for _, entry := range j.state.Entries {
		var message platformv1.WorkerEnvelope
		if err := proto.Unmarshal(entry.Payload, &message); err != nil {
			return nil, err
		}
		result = append(result, &message)
	}
	return result, nil
}
func (j *Journal) begin(key, fingerprint string) (bool, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if value, ok := j.state.Executions[key]; ok {
		if value.Fingerprint != fingerprint {
			return false, false, workerprotocol.ErrProtocol
		}
		return true, value.Done, nil
	}
	// Capacity check: completed executions with no pending entries are
	// compacted first, so only genuinely active or unacked executions count
	// against the wall and long-lived workers never hit a cumulative limit.
	if len(j.state.Executions) >= maxTrackedExecutions {
		j.pruneCompletedLocked()
		if len(j.state.Executions) >= maxTrackedExecutions {
			return false, false, workerprotocol.ErrSpoolFull
		}
	}
	j.state.Executions[key] = journalExecution{Fingerprint: fingerprint}
	if err := j.save(); err != nil {
		delete(j.state.Executions, key)
		return false, false, err
	}
	return false, false, nil
}
func (j *Journal) bindDeployment(key, slot string, generation int64) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	for k, execution := range j.state.Executions {
		if k != key && execution.Slot == slot && execution.Generation > 0 && execution.Generation < generation && !execution.Done {
			j.completedCounter++
			execution.Done, execution.Order = true, j.completedCounter
			j.state.Executions[k] = execution
		}
	}
	if execution, ok := j.state.Executions[key]; ok {
		execution.Slot, execution.Generation = slot, generation
		j.state.Executions[key] = execution
	}
	j.pruneCompletedLocked()
	return j.save()
}
func (j *Journal) done(key string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	value, ok := j.state.Executions[key]
	if !ok {
		return workerprotocol.ErrProtocol
	}
	old := value
	value.Done = true
	j.completedCounter++
	value.Order = j.completedCounter
	j.state.Executions[key] = value
	// A freshly completed execution with nothing pending makes older
	// completed executions evictable; compact before persisting so the
	// snapshot stays small no matter how many executions ever ran.
	j.pruneCompletedLocked()
	if err := j.save(); err != nil {
		j.state.Executions[key] = old
		return err
	}
	return nil
}

// pruneCompleted evicts completed executions that carry no pending entries,
// keeping the newest completedDedupWindow for immediate-redelivery dedup.
// Their sequence and log-accounting keys are evicted with them so the spool
// stays bounded. Active (non-done) executions and completed ones with
// unacked entries always survive; unknown key shapes are never evicted.
// Caller must hold j.mu.
func (j *Journal) pruneCompletedLocked() {
	if len(j.state.Executions) == 0 {
		return
	}
	pendingBuild := make(map[string]bool)
	pendingDeploy := make(map[string]bool)
	for _, entry := range j.state.Entries {
		switch entry.Channel {
		case "build-event", "build-log":
			pendingBuild[entry.ExecutionID] = true
		case "deployment":
			pendingDeploy[entry.ExecutionID] = true
		}
	}
	type evictable struct {
		key   string
		id    string
		order uint64
	}
	var evictableExecutions []evictable
	for key, value := range j.state.Executions {
		if !value.Done {
			continue
		}
		var id string
		switch {
		case strings.HasPrefix(key, "build:"):
			id = strings.TrimPrefix(key, "build:")
			if pendingBuild[id] {
				continue
			}
		case strings.HasPrefix(key, "deployment:"):
			id = strings.TrimPrefix(key, "deployment:")
			if reconciled, ok := strings.CutSuffix(id, ":RECONCILE"); ok {
				id = reconciled
			}
			if pendingDeploy[id] {
				continue
			}
		default:
			continue
		}
		evictableExecutions = append(evictableExecutions, evictable{key: key, id: id, order: value.Order})
	}
	if len(evictableExecutions) <= completedDedupWindow {
		return
	}
	sort.Slice(evictableExecutions, func(a, b int) bool { return evictableExecutions[a].order < evictableExecutions[b].order })
	for _, candidate := range evictableExecutions[:len(evictableExecutions)-completedDedupWindow] {
		delete(j.state.Executions, candidate.key)
		if strings.HasPrefix(candidate.key, "build:") {
			delete(j.state.LogBytes, candidate.id)
			delete(j.state.Truncated, candidate.id)
			delete(j.state.Sequences, "build-event:"+candidate.id)
			delete(j.state.Sequences, "build-log:"+candidate.id)
		} else if _, a := j.state.Executions["deployment:"+candidate.id]; !a {
			if _, b := j.state.Executions["deployment:"+candidate.id+":RECONCILE"]; !b {
				delete(j.state.Sequences, "deployment:"+candidate.id)
			}
		}
	}
}

// generationKey derives the generation-tracking map key scoped to one
// deployment slot identifier when present; empty deploymentID falls back to
// the caller's legacy key so older commands keep working unchanged.
func generationKey(deploymentID, fallback string) string {
	if deploymentID != "" {
		return "deployment:" + deploymentID
	}
	return fallback
}

func (j *Journal) generationForSlot(deploymentID, fallback string, generation int64) error {
	return j.generation(generationKey(deploymentID, fallback), generation)
}

func (j *Journal) generation(app string, generation int64) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	old := j.state.Generations[app]
	if generation < old {
		return workerprotocol.ErrIdentity
	}
	if generation == old {
		return nil
	}
	j.state.Generations[app] = generation
	if err := j.save(); err != nil {
		j.state.Generations[app] = old
		return err
	}
	return nil
}

// 指纹只覆盖跨重投不可变字段；源码短期令牌、Job UID 可能变化。部署的
// action 不参与指纹：同一操作的原命令与观察恢复（RECONCILE）命令在此语义
// 上是同一执行，集群侧已写入的注解指纹按此口径核对。
// 凭据与明文秘密不写 journal，也不把低熵秘密的摘要持久化。
func buildFingerprint(value *platformv1.WorkerBuildCommand) (string, error) {
	frozen := &platformv1.WorkerBuildCommand{BuildId: value.BuildId, AttemptId: value.AttemptId, WorkspaceId: value.WorkspaceId, ApplicationId: value.ApplicationId, NodeId: value.NodeId, WorkerId: value.WorkerId, StableJobName: value.StableJobName, SourceSnapshotId: value.SourceSnapshotId, SourceSha256: value.SourceSha256, Dockerfile: value.Dockerfile, ContextPath: value.ContextPath, Target: value.Target, BuildArgs: value.BuildArgs, Repository: value.Repository, Tag: value.Tag, Platform: value.Platform, DeadlineUnix: value.DeadlineUnix}
	return fingerprintMessage(frozen)
}

// deploymentFingerprint deliberately excludes next_event_seq and the mutable
// hook authorization fields (skip_pre_deploy_hook, authorized_hook_job_uid):
// they advance on authorized hook redeliveries and RECONCILE and must never
// invalidate execution identity.
func deploymentFingerprint(value *platformv1.WorkerDeploymentCommand) (string, error) {
	frozen := &platformv1.WorkerDeploymentCommand{WorkspaceId: value.WorkspaceId, ApplicationId: value.ApplicationId, OperationId: value.OperationId, ReleaseId: value.ReleaseId, Generation: value.Generation, NodeId: value.NodeId, WorkerId: value.WorkerId, ClusterNodeUid: value.ClusterNodeUid, Repository: value.Repository, Digest: value.Digest, Platform: value.Platform, RestartMarker: value.RestartMarker, Config: value.Config}
	return fingerprintMessage(frozen)
}

func fingerprintMessage(value proto.Message) (string, error) {
	data, err := (proto.MarshalOptions{Deterministic: true}).Marshal(value)
	if err != nil {
		return "", workerprotocol.ErrProtocol
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
