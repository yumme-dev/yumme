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

	// Metrics isolation across both deployment name and deployment ID (delete and recreate).
	if err := store.WriteRuntimeMetric(ctx,
		RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "1", DeploymentName: "default", ReleaseID: "rel-def", Generation: 1, PodUID: "pod-1", CPUNanoCores: 100, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 1024, CollectedAt: base},
		RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "2", DeploymentName: "worker", ReleaseID: "rel-wkr", Generation: 1, PodUID: "pod-1", CPUNanoCores: 900, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 8192, CollectedAt: base},
		RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "3", DeploymentName: "worker", ReleaseID: "rel-wkr-new", Generation: 1, PodUID: "pod-1", CPUNanoCores: 700, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 6144, CollectedAt: base},
		RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", ReleaseID: "rel-legacy", Generation: 1, PodUID: "pod-1", CPUNanoCores: 500, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 4096, CollectedAt: base},
	); err != nil {
		t.Fatalf("WriteRuntimeMetric: %v", err)
	}
	// Same slot + deployment ID rewrite replaces in place without touching sibling IDs.
	if err := store.WriteRuntimeMetric(ctx,
		RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "1", DeploymentName: "default", ReleaseID: "rel-def", Generation: 2, PodUID: "pod-1", CPUNanoCores: 111, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 2048, CollectedAt: base},
	); err != nil {
		t.Fatalf("WriteRuntimeMetric rewrite: %v", err)
	}
	defMetrics, err := store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "1", DeploymentName: "default"})
	if err != nil || len(defMetrics) != 1 || defMetrics[0].CPUNanoCores != 111 || defMetrics[0].DeploymentID != "1" || defMetrics[0].DeploymentName != "default" {
		t.Fatalf("default metrics mismatch: %#v (err=%v)", defMetrics, err)
	}
	wkrOldMetrics, err := store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "2"})
	if err != nil || len(wkrOldMetrics) != 1 || wkrOldMetrics[0].CPUNanoCores != 900 || wkrOldMetrics[0].DeploymentID != "2" {
		t.Fatalf("worker old deployment_id metrics mismatch: %#v (err=%v)", wkrOldMetrics, err)
	}
	wkrNewMetrics, err := store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "3"})
	if err != nil || len(wkrNewMetrics) != 1 || wkrNewMetrics[0].CPUNanoCores != 700 || wkrNewMetrics[0].DeploymentID != "3" {
		t.Fatalf("worker new deployment_id metrics mismatch: %#v (err=%v)", wkrNewMetrics, err)
	}
	allMetrics, err := store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app"})
	if err != nil || len(allMetrics) != 4 {
		t.Fatalf("unscoped metrics mismatch: len=%d (err=%v)", len(allMetrics), err)
	}

	// Event filtering by deployment ID distinguishes recreated slots with the same slug.
	if err := store.WriteEvent(ctx,
		EventEntry{Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "2", DeploymentName: "worker", RefID: "op-wkr-old", Seq: 1, Kind: "OBSERVED", Timestamp: base.Add(2 * time.Second)},
		EventEntry{Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "3", DeploymentName: "worker", RefID: "op-wkr-new", Seq: 1, Kind: "OBSERVED", Timestamp: base.Add(3 * time.Second)},
	); err != nil {
		t.Fatalf("WriteEvent same slug: %v", err)
	}
	evOld, err := store.QueryEvents(ctx, EventQuery{Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "2"})
	if err != nil || len(evOld) != 1 || evOld[0].RefID != "op-wkr-old" || evOld[0].DeploymentID != "2" {
		t.Fatalf("old deployment_id events mismatch: %#v (err=%v)", evOld, err)
	}
	evNew, err := store.QueryEvents(ctx, EventQuery{Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "3"})
	if err != nil || len(evNew) != 1 || evNew[0].RefID != "op-wkr-new" || evNew[0].DeploymentID != "3" {
		t.Fatalf("new deployment_id events mismatch: %#v (err=%v)", evNew, err)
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
				"deployment_id":   "2",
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
			for _, depID := range []string{"1", "9"} {
				for _, pair := range []struct {
					name string
					val  string
				}{
					{MetricCPUNanoCores, map[string]string{"1": "250", "9": "750"}[depID]},
					{MetricCPUWindowMillis, "1000"},
					{MetricMemoryWorkingSetBytes, "4096"},
				} {
					line, _ := json.Marshal(map[string]any{
						"metric": map[string]any{
							"__name__":        pair.name,
							"workspace_id":    "ws",
							"application_id":  "app",
							"environment_id":  "env-1",
							"deployment_id":   depID,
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
		Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "2", DeploymentName: "worker",
		RefID: "op-wkr", Seq: 1, Kind: "OBSERVED", Timestamp: base,
	}); err != nil {
		t.Fatalf("WriteEvent: %v", err)
	}
	if !strings.Contains(capturedLogInsert, `"deployment_id":"2"`) || !strings.Contains(capturedLogInsert, `"deployment_name":"worker"`) {
		t.Fatalf("expected deployment_id and deployment_name on event insert, got: %s", capturedLogInsert)
	}
	gotEvents, err := client.QueryEvents(ctx, EventQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "2", DeploymentName: "worker"})
	if err != nil || len(gotEvents) != 1 || gotEvents[0].DeploymentID != "2" || gotEvents[0].DeploymentName != "worker" || gotEvents[0].EnvironmentID != "env-1" {
		t.Fatalf("QueryEvents mismatch: %#v (err=%v)", gotEvents, err)
	}
	if !strings.Contains(capturedLogQuery, `deployment_id:="2"`) || !strings.Contains(capturedLogQuery, `deployment_name:="worker"`) {
		t.Fatalf("expected deployment_id and deployment_name filters in event LogsQL, got: %s", capturedLogQuery)
	}

	if err := client.WriteRuntimeMetric(ctx, RuntimeMetricSample{
		WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "1", DeploymentName: "default", ReleaseID: "rel-def",
		Generation: 1, PodUID: "pod-1", CPUNanoCores: 250, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 4096, CollectedAt: base,
	}); err != nil {
		t.Fatalf("WriteRuntimeMetric: %v", err)
	}
	if !strings.Contains(capturedMetricInsert, `deployment_id="1"`) || !strings.Contains(capturedMetricInsert, `deployment_name="default"`) {
		t.Fatalf("expected deployment_id and deployment_name labels in VictoriaMetrics import, got: %s", capturedMetricInsert)
	}

	// The export response carries both deployment labels and parseMetricExport keeps distinct deployment IDs separate.
	gotMetrics, err := client.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-1", DeploymentID: "1", DeploymentName: "default"})
	if err != nil || len(gotMetrics) != 2 {
		t.Fatalf("QueryRuntimeMetrics mismatch: %#v (err=%v)", gotMetrics, err)
	}
	byID := map[string]int64{}
	for _, s := range gotMetrics {
		byID[s.DeploymentID] = s.CPUNanoCores
		if s.DeploymentName != "default" {
			t.Fatalf("unexpected deployment_name: %#v", s)
		}
	}
	if byID["1"] != 250 || byID["9"] != 750 {
		t.Fatalf("expected distinct samples per deployment_id, got %#v", byID)
	}
	if !strings.Contains(capturedMetricMatch, `deployment_id="1"`) || !strings.Contains(capturedMetricMatch, `deployment_name="default"`) {
		t.Fatalf("expected deployment_id and deployment_name matchers in PromQL, got: %s", capturedMetricMatch)
	}
}
