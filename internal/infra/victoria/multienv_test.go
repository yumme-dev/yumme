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

func TestMemoryStoreEnvironmentIsolation(t *testing.T) {
	store := NewMemoryStore(0)
	ctx := context.Background()
	base := time.UnixMilli(1700000000000).UTC()

	// Same workspace, application, pod, container, restartCount, and seq across
	// two environments plus one legacy unscoped entry must remain distinct.
	if err := store.WriteRuntimeLog(ctx,
		RuntimeLogEntry{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-dev", ReleaseID: "rel-dev", PodUID: "pod-1", Container: "main", RestartCount: 0, Seq: 1, Content: "dev-line-1", Timestamp: base},
		RuntimeLogEntry{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-dev", ReleaseID: "rel-dev", PodUID: "pod-1", Container: "main", RestartCount: 0, Seq: 2, Content: "dev-line-2", Timestamp: base.Add(time.Second)},
		RuntimeLogEntry{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-prod", ReleaseID: "rel-prod", PodUID: "pod-1", Container: "main", RestartCount: 0, Seq: 1, Content: "prod-line-1", Timestamp: base.Add(2 * time.Second)},
		RuntimeLogEntry{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "", ReleaseID: "rel-legacy", PodUID: "pod-1", Container: "main", RestartCount: 0, Seq: 1, Content: "legacy-line-1", Timestamp: base.Add(3 * time.Second)},
	); err != nil {
		t.Fatalf("WriteRuntimeLog: %v", err)
	}

	devLogs, err := store.QueryRuntimeLogs(ctx, RuntimeLogQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-dev"})
	if err != nil || len(devLogs) != 2 || devLogs[0].Content != "dev-line-1" || devLogs[1].Content != "dev-line-2" {
		t.Fatalf("dev logs mismatch: %#v (err=%v)", devLogs, err)
	}
	prodLogs, err := store.QueryRuntimeLogs(ctx, RuntimeLogQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-prod"})
	if err != nil || len(prodLogs) != 1 || prodLogs[0].Content != "prod-line-1" || prodLogs[0].EnvironmentID != "env-prod" {
		t.Fatalf("prod logs mismatch: %#v (err=%v)", prodLogs, err)
	}
	// Empty EnvironmentID matches all entries (legacy backward-compatible behavior).
	allLogs, err := store.QueryRuntimeLogs(ctx, RuntimeLogQuery{WorkspaceID: "ws", ApplicationID: "app"})
	if err != nil || len(allLogs) != 4 {
		t.Fatalf("unscoped logs mismatch: len=%d (err=%v)", len(allLogs), err)
	}

	latestDev, err := store.LatestRuntimeLogForEnv(ctx, "ws", "app", "env-dev", "pod-1", "main", 0)
	if err != nil || latestDev == nil || latestDev.Seq != 2 || latestDev.Content != "dev-line-2" {
		t.Fatalf("LatestRuntimeLogForEnv dev mismatch: %#v (err=%v)", latestDev, err)
	}
	latestProd, err := store.LatestRuntimeLogForEnv(ctx, "ws", "app", "env-prod", "pod-1", "main", 0)
	if err != nil || latestProd == nil || latestProd.Seq != 1 || latestProd.Content != "prod-line-1" {
		t.Fatalf("LatestRuntimeLogForEnv prod mismatch: %#v (err=%v)", latestProd, err)
	}

	// Events isolation.
	if err := store.WriteEvent(ctx,
		EventEntry{Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-dev", RefID: "op-dev", Seq: 1, Kind: "OBSERVED", Timestamp: base},
		EventEntry{Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-prod", RefID: "op-prod", Seq: 1, Kind: "OBSERVED", Timestamp: base.Add(time.Second)},
	); err != nil {
		t.Fatalf("WriteEvent: %v", err)
	}
	devEvents, err := store.QueryEvents(ctx, EventQuery{Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-dev"})
	if err != nil || len(devEvents) != 1 || devEvents[0].RefID != "op-dev" {
		t.Fatalf("dev events mismatch: %#v (err=%v)", devEvents, err)
	}
	prodEvents, err := store.QueryEvents(ctx, EventQuery{Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-prod"})
	if err != nil || len(prodEvents) != 1 || prodEvents[0].RefID != "op-prod" {
		t.Fatalf("prod events mismatch: %#v (err=%v)", prodEvents, err)
	}

	// Metrics isolation (even with identical pod_uid and timestamp).
	if err := store.WriteRuntimeMetric(ctx,
		RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-dev", ReleaseID: "rel-dev", Generation: 1, PodUID: "pod-1", CPUNanoCores: 100, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 1024, CollectedAt: base},
		RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-prod", ReleaseID: "rel-prod", Generation: 1, PodUID: "pod-1", CPUNanoCores: 900, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 8192, CollectedAt: base},
		RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "", ReleaseID: "rel-legacy", Generation: 1, PodUID: "pod-1", CPUNanoCores: 500, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 4096, CollectedAt: base},
	); err != nil {
		t.Fatalf("WriteRuntimeMetric: %v", err)
	}
	devMetrics, err := store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-dev"})
	if err != nil || len(devMetrics) != 1 || devMetrics[0].CPUNanoCores != 100 || devMetrics[0].EnvironmentID != "env-dev" {
		t.Fatalf("dev metrics mismatch: %#v (err=%v)", devMetrics, err)
	}
	prodMetrics, err := store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-prod"})
	if err != nil || len(prodMetrics) != 1 || prodMetrics[0].CPUNanoCores != 900 || prodMetrics[0].EnvironmentID != "env-prod" {
		t.Fatalf("prod metrics mismatch: %#v (err=%v)", prodMetrics, err)
	}
	allMetrics, err := store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app"})
	if err != nil || len(allMetrics) != 3 {
		t.Fatalf("unscoped metrics mismatch: len=%d (err=%v)", len(allMetrics), err)
	}
}

func TestClientEnvironmentTaggingAndFiltering(t *testing.T) {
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
				"_time":          base.Format(time.RFC3339Nano),
				"_msg":           "dev-msg",
				"stream":         StreamRuntimeLog,
				"workspace_id":   "ws",
				"application_id": "app",
				"environment_id": "env-dev",
				"release_id":     "rel-dev",
				"pod_uid":        "pod-1",
				"container":      "main",
				"restart_count":  0,
				"seq":            1,
				"truncated":      false,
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
						"__name__":       pair.name,
						"workspace_id":   "ws",
						"application_id": "app",
						"environment_id": "env-dev",
						"release_id":     "rel-dev",
						"generation":     "1",
						"pod_uid":        "pod-1",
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

	if err := client.WriteRuntimeLog(ctx, RuntimeLogEntry{
		WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-dev", ReleaseID: "rel-dev",
		PodUID: "pod-1", Container: "main", RestartCount: 0, Seq: 1, Content: "dev-msg", Timestamp: base,
	}); err != nil {
		t.Fatalf("WriteRuntimeLog: %v", err)
	}
	if !strings.Contains(capturedLogInsert, `"environment_id":"env-dev"`) {
		t.Fatalf("expected environment_id in VictoriaLogs insert, got: %s", capturedLogInsert)
	}

	gotLogs, err := client.QueryRuntimeLogs(ctx, RuntimeLogQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-dev"})
	if err != nil || len(gotLogs) != 1 || gotLogs[0].EnvironmentID != "env-dev" {
		t.Fatalf("QueryRuntimeLogs mismatch: %#v (err=%v)", gotLogs, err)
	}
	if !strings.Contains(capturedLogQuery, `environment_id:="env-dev"`) {
		t.Fatalf("expected environment_id filter in LogsQL, got: %s", capturedLogQuery)
	}

	latest, err := client.LatestRuntimeLogForEnv(ctx, "ws", "app", "env-dev", "pod-1", "main", 0)
	if err != nil || latest == nil || latest.EnvironmentID != "env-dev" {
		t.Fatalf("LatestRuntimeLogForEnv mismatch: %#v (err=%v)", latest, err)
	}
	if !strings.Contains(capturedLogQuery, `environment_id:="env-dev"`) {
		t.Fatalf("expected environment_id filter in LatestRuntimeLogForEnv LogsQL, got: %s", capturedLogQuery)
	}

	if err := client.WriteRuntimeMetric(ctx, RuntimeMetricSample{
		WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-dev", ReleaseID: "rel-dev",
		Generation: 1, PodUID: "pod-1", CPUNanoCores: 250, CPUWindowMillis: 1000, MemoryWorkingSetBytes: 4096, CollectedAt: base,
	}); err != nil {
		t.Fatalf("WriteRuntimeMetric: %v", err)
	}
	if !strings.Contains(capturedMetricInsert, `environment_id="env-dev"`) {
		t.Fatalf("expected environment_id label in VictoriaMetrics import, got: %s", capturedMetricInsert)
	}

	gotMetrics, err := client.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app", EnvironmentID: "env-dev"})
	if err != nil || len(gotMetrics) != 1 || gotMetrics[0].EnvironmentID != "env-dev" || gotMetrics[0].CPUNanoCores != 250 {
		t.Fatalf("QueryRuntimeMetrics mismatch: %#v (err=%v)", gotMetrics, err)
	}
	if !strings.Contains(capturedMetricMatch, `environment_id="env-dev"`) {
		t.Fatalf("expected environment_id matcher in PromQL, got: %s", capturedMetricMatch)
	}
}
