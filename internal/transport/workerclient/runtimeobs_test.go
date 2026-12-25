package workerclient

import (
	"errors"
	"testing"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

func TestJournalRuntimeMetricMillisecondSequence(t *testing.T) {
	journal, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	sample := func(millis int64, cpu int64) *platformv1.WorkerEnvelope {
		return &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimeMetric{RuntimeMetric: &platformv1.WorkerRuntimeMetric{PodUid: "pod-1", CpuNanoCores: cpu, CpuWindowMillis: 1000, CollectedUnixMilli: millis}}}
	}
	if err := journal.append(sample(1000, 1)); err != nil {
		t.Fatal(err)
	}
	if err := journal.append(sample(1000, 1)); err != nil {
		t.Fatal("相同采样重放应幂等:", err)
	}
	if err := journal.append(sample(1000, 2)); !errors.Is(err, workerprotocol.ErrProtocol) {
		t.Fatalf("同键不同值应冲突: %v", err)
	}
	if err := journal.append(sample(5000, 3)); err != nil {
		t.Fatal("采样间隔不固定，跳号应接受:", err)
	}
	if err := journal.append(sample(0, 4)); !errors.Is(err, workerprotocol.ErrProtocol) {
		t.Fatalf("缺采集时间应拒绝: %v", err)
	}
	pending, _ := journal.pending()
	if len(pending) != 2 || pending[0].GetRuntimeMetric().CollectedUnixMilli != 1000 || pending[1].GetRuntimeMetric().CollectedUnixMilli != 5000 {
		t.Fatalf("采样条目错误: %#v", pending)
	}
	if err := journal.ack(&platformv1.WorkerAck{Channel: "runtime-metric", ExecutionId: "pod-1", Seq: 1000}); err != nil {
		t.Fatal(err)
	}
	pending, _ = journal.pending()
	if len(pending) != 1 || pending[0].GetRuntimeMetric().CollectedUnixMilli != 5000 {
		t.Fatalf("按毫秒序号ACK失败: %#v", pending)
	}
}

func TestEmitterPersistsRuntimeObservability(t *testing.T) {
	journal, err := OpenJournal(journalDirectory(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	emitter := &journalEmitter{journal: journal}
	if err := emitter.RuntimeMetric(&platformv1.WorkerRuntimeMetric{PodUid: "pod-1", CollectedUnixMilli: 42, CpuNanoCores: 1, CpuWindowMillis: 1}); err != nil {
		t.Fatal(err)
	}
	if err := emitter.RuntimeMetric(nil); !errors.Is(err, workerprotocol.ErrProtocol) {
		t.Fatalf("空信封应拒绝: %v", err)
	}
	pending, err := journal.pending()
	if err != nil || len(pending) != 1 {
		t.Fatalf("持久化条目缺失: %d %v", len(pending), err)
	}
	if pending[0].GetRuntimeMetric().CollectedUnixMilli != 42 {
		t.Fatalf("采样条目错误: %#v", pending[0])
	}
}
