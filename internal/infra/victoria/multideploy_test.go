package victoria

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMemoryStoreDeploymentIsolation(t *testing.T) {
	store := NewMemoryStore(0)
	ctx := context.Background()
	base := time.UnixMilli(1700000000000).UTC()

	// Events isolation per deployment slot.
	if err := store.WriteEvent(ctx,
		EventEntry{Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentName: "default", RefID: "op-def", Seq: 1, Kind: "OBSERVED", Timestamp: base},
		EventEntry{Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentName: "worker", RefID: "op-wkr", Seq: 1, Kind: "OBSERVED", Timestamp: base.Add(time.Second)},
	); err != nil {
		t.Fatalf("WriteEvent: %v", err)
	}
	defEvents, err := store.QueryEvents(ctx, EventQuery{Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentName: "default"})
	if err != nil || len(defEvents) != 1 || defEvents[0].RefID != "op-def" || defEvents[0].DeploymentName != "default" {
		t.Fatalf("default events mismatch: %#v (err=%v)", defEvents, err)
	}
	wkrEvents, err := store.QueryEvents(ctx, EventQuery{Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentName: "worker"})
	if err != nil || len(wkrEvents) != 1 || wkrEvents[0].RefID != "op-wkr" {
		t.Fatalf("worker events mismatch: %#v (err=%v)", wkrEvents, err)
	}

	// Metrics isolation. The idempotency key is (EnvironmentID, DeploymentName,
	// PodUID, CollectedAt): identical pod and millisecond across slots stay
	// distinct samples, and a same-slot rewrite replaces in place.
	if err := store.WriteRuntimeMetric(ctx,
		RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentName: "default", ReleaseID: "rel-def", Generation: 1, PodUID: "pod-1", CPUNanoCores: 100, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 1024, CollectedAt: base},
		RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentName: "worker", ReleaseID: "rel-wkr", Generation: 1, PodUID: "pod-1", CPUNanoCores: 900, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 8192, CollectedAt: base},
		RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", ReleaseID: "rel-legacy", Generation: 1, PodUID: "pod-1", CPUNanoCores: 500, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 4096, CollectedAt: base},
	); err != nil {
		t.Fatalf("WriteRuntimeMetric: %v", err)
	}
	// Same slot + key rewrite (drifted content is last-writer-wins) must not
	// touch the worker slot's sample.
	if err := store.WriteRuntimeMetric(ctx,
		RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentName: "default", ReleaseID: "rel-def", Generation: 2, PodUID: "pod-1", CPUNanoCores: 111, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 2048, CollectedAt: base},
	); err != nil {
		t.Fatalf("WriteRuntimeMetric rewrite: %v", err)
	}
	defMetrics, err := store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentName: "default"})
	if err != nil || len(defMetrics) != 1 || defMetrics[0].CPUNanoCores != 111 || defMetrics[0].DeploymentName != "default" {
		t.Fatalf("default metrics mismatch: %#v (err=%v)", defMetrics, err)
	}
	wkrMetrics, err := store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentName: "worker"})
	if err != nil || len(wkrMetrics) != 1 || wkrMetrics[0].CPUNanoCores != 900 || wkrMetrics[0].DeploymentName != "worker" {
		t.Fatalf("worker metrics mismatch: %#v (err=%v)", wkrMetrics, err)
	}
	allMetrics, err := store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app"})
	if err != nil || len(allMetrics) != 3 {
		t.Fatalf("unscoped metrics mismatch: len=%d (err=%v)", len(allMetrics), err)
	}
}

func TestClientDeploymentTaggingAndFiltering(t *testing.T) {
	ctx := context.Background()
	base := time.UnixMilli(1700000000000).UTC()

	var (
		capturedLogInsert    string
		capturedLogQuery     string
		capturedMetricInsert string
		capturedMetricMatch  string
	)
	logsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case insertLogsPath:
			raw, _ := io.ReadAll(r.Body)
			capturedLogInsert = string(raw)
			w.WriteHeader(http.StatusOK)
		case selectLogsPath:
			_ = r.ParseForm()
			capturedLogQuery = r.FormValue("query")
			line, _ := json.Marshal(map[string]any{
				"_time":           base.Format(time.RFC3339Nano),
				"_msg":            "OBSERVED",
				"stream":          StreamRuntimeObservation,
				"workspace_id":    "ws",
				"application_id":  "app",
				"environment_id":  "env-1",
				"deployment_name": "worker",
				"ref_id":          "op-wkr",
				"kind":            "OBSERVED",
				"seq":             1,
			})
			_, _ = w.Write(append(line, '\n'))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer logsSrv.Close()

	metricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case importPath:
			raw, _ := io.ReadAll(r.Body)
			capturedMetricInsert = string(raw)
			w.WriteHeader(http.StatusNoContent)
		case exportPath:
			capturedMetricMatch = r.URL.Query().Get("match[]")
			for _, pair := range []struct {
				name string
				val  string
			}{
				{MetricCPUNanoCores, "250"},
				{MetricCPUWindowMillis, "1000"},
				{MetricMemoryWorkingSetBytes, "4096"},
			} {
				line, _ := json.Marshal(map[string]any{
					"metric": map[string]any{
						"__name__":        pair.name,
						"workspace_id":    "ws",
						"application_id":  "app",
						"environment_id":  "env-1",
						"deployment_name": "default",
						"release_id":      "rel-def",
						"generation":      "1",
						"pod_uid":         "pod-1",
					},
					"values":     []string{pair.val},
					"timestamps": []int64{base.UnixMilli()},
				})
				_, _ = w.Write(append(line, '\n'))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer metricsSrv.Close()

	client, err := NewClient(Config{LogsURL: logsSrv.URL, MetricsURL: metricsSrv.URL})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if err := client.WriteEvent(ctx, EventEntry{
		Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentName: "worker",
		RefID: "op-wkr", Seq: 1, Kind: "OBSERVED", Timestamp: base,
	}); err != nil {
		t.Fatalf("WriteEvent: %v", err)
	}
	if !strings.Contains(capturedLogInsert, `"deployment_name":"worker"`) {
		t.Fatalf("expected deployment_name on event insert, got: %s", capturedLogInsert)
	}
	gotEvents, err := client.QueryEvents(ctx, EventQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentName: "worker"})
	if err != nil || len(gotEvents) != 1 || gotEvents[0].DeploymentName != "worker" || gotEvents[0].EnvironmentID != "env-1" {
		t.Fatalf("QueryEvents mismatch: %#v (err=%v)", gotEvents, err)
	}
	if !strings.Contains(capturedLogQuery, `deployment_name:="worker"`) {
		t.Fatalf("expected deployment_name filter in event LogsQL, got: %s", capturedLogQuery)
	}

	if err := client.WriteRuntimeMetric(ctx, RuntimeMetricSample{
		WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentName: "default", ReleaseID: "rel-def",
		Generation: 1, PodUID: "pod-1", CPUNanoCores: 250, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 4096, CollectedAt: base,
	}); err != nil {
		t.Fatalf("WriteRuntimeMetric: %v", err)
	}
	if !strings.Contains(capturedMetricInsert, `deployment_name="default"`) {
		t.Fatalf("expected deployment_name label in VictoriaMetrics import, got: %s", capturedMetricInsert)
	}

	// The export response carries the label back onto the decoded sample.
	gotMetrics, err := client.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentName: "default"})
	if err != nil || len(gotMetrics) != 1 || gotMetrics[0].DeploymentName != "default" || gotMetrics[0].CPUNanoCores != 250 {
		t.Fatalf("QueryRuntimeMetrics mismatch: %#v (err=%v)", gotMetrics, err)
	}
	if !strings.Contains(capturedMetricMatch, `deployment_name="default"`) {
		t.Fatalf("expected deployment_name matcher in PromQL, got: %s", capturedMetricMatch)
	}
}
