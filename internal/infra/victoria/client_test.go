package victoria

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------- shared test helpers ----------

var testTime = time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)

// logsRecorder captures VictoriaLogs requests and echoes the last ingested
// NDJSON body back on query, so encode/decode symmetry can be asserted
// end-to-end against canned traffic.
type logsRecorder struct {
	mu            sync.Mutex
	ingestQuery   url.Values
	ingestBodies  [][]byte
	ingestAuth    string
	ingestCT      string
	queryForm     url.Values
	queryRawQuery url.Values
	queryAuth     string
}

func (r *logsRecorder) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/insert/jsonline":
			body, err := io.ReadAll(req.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			r.mu.Lock()
			r.ingestQuery = req.URL.Query()
			r.ingestBodies = append(r.ingestBodies, body)
			r.ingestAuth = req.Header.Get("Authorization")
			r.ingestCT = req.Header.Get("Content-Type")
			r.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case "/select/logsql/query":
			if err := req.ParseForm(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			r.mu.Lock()
			r.queryForm = req.PostForm
			r.queryRawQuery = req.URL.Query()
			r.queryAuth = req.Header.Get("Authorization")
			var echoed []byte
			for _, chunk := range r.ingestBodies {
				echoed = append(echoed, chunk...)
			}
			r.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(echoed)
		default:
			http.NotFound(w, req)
		}
	}
}

func (r *logsRecorder) snapshot() logsRecorder {
	r.mu.Lock()
	defer r.mu.Unlock()
	var bodies []byte
	for _, chunk := range r.ingestBodies {
		bodies = append(bodies, chunk...)
	}
	return logsRecorder{
		ingestQuery:   r.ingestQuery,
		ingestBodies:  [][]byte{bodies},
		ingestAuth:    r.ingestAuth,
		ingestCT:      r.ingestCT,
		queryForm:     r.queryForm,
		queryRawQuery: r.queryRawQuery,
		queryAuth:     r.queryAuth,
	}
}

// ingestedBody returns the concatenated NDJSON bodies of all ingest requests.
func (r *logsRecorder) ingestedBody(t *testing.T) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	var bodies []byte
	for _, chunk := range r.ingestBodies {
		bodies = append(bodies, chunk...)
	}
	if len(bodies) == 0 {
		t.Fatalf("no ingest request captured")
	}
	return bodies
}

func newLogsClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := NewClient(Config{LogsURL: server.URL, BearerToken: "tok-123"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client
}

// decodeIngestLines splits an NDJSON ingest body into decoded line objects.
func decodeIngestLines(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, raw := range strings.Split(strings.TrimRight(string(body), "\n"), "\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("decode ingest line %q: %v", raw, err)
		}
		lines = append(lines, line)
	}
	return lines
}

func mustEqualTime(t *testing.T, got, want time.Time, label string) {
	t.Helper()
	if !got.Equal(want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

// ---------- Config / NewClient ----------

func TestNewClientValidation(t *testing.T) {
	if _, err := NewClient(Config{LogsURL: "ftp://example.com"}); err == nil {
		t.Fatalf("expected error for non-http LogsURL")
	}
	if _, err := NewClient(Config{LogsURL: "http://"}); err == nil {
		t.Fatalf("expected error for hostless LogsURL")
	}
	if _, err := NewClient(Config{LogsURL: "::not-a-url"}); err == nil {
		t.Fatalf("expected error for unparsable LogsURL")
	}
	if _, err := NewClient(Config{MetricsURL: "example.com"}); err == nil {
		t.Fatalf("expected error for schemeless MetricsURL")
	}
	client, err := NewClient(Config{LogsURL: "http://localhost:9428/", MetricsURL: "https://vm.example.com/base/"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if client.logsURL.Path != "/" || client.metricsURL.Path != "/base/" {
		t.Fatalf("base URLs not parsed as expected: %q / %q", client.logsURL.Path, client.metricsURL.Path)
	}
}

func TestClientMissingEndpointConfiguration(t *testing.T) {
	logsOnly, err := NewClient(Config{LogsURL: "http://localhost:9428"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := logsOnly.WriteRuntimeMetric(context.Background(), RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app", CollectedAt: testTime}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("WriteRuntimeMetric without MetricsURL = %v, want ErrNotConfigured", err)
	}
	if _, err := logsOnly.QueryRuntimeMetrics(context.Background(), RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app"}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("QueryRuntimeMetrics without MetricsURL = %v, want ErrNotConfigured", err)
	}
	metricsOnly, err := NewClient(Config{MetricsURL: "http://localhost:8428"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := metricsOnly.WriteBuildLog(context.Background(), BuildLogEntry{WorkspaceID: "ws", ApplicationID: "app", Timestamp: testTime}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("WriteBuildLog without LogsURL = %v, want ErrNotConfigured", err)
	}
	if _, err := metricsOnly.QueryEvents(context.Background(), EventQuery{WorkspaceID: "ws", ApplicationID: "app"}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("QueryEvents without LogsURL = %v, want ErrNotConfigured", err)
	}
}

func TestClientEntryValidation(t *testing.T) {
	client, err := NewClient(Config{LogsURL: "http://localhost:9428"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()
	if err := client.WriteBuildLog(ctx, BuildLogEntry{ApplicationID: "app", Timestamp: testTime}); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("missing workspace = %v, want ErrMissingScope", err)
	}
	if err := client.WriteRuntimeLog(ctx, RuntimeLogEntry{WorkspaceID: "ws", Timestamp: testTime}); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("missing application = %v, want ErrMissingScope", err)
	}
	if err := client.WriteEvent(ctx, EventEntry{WorkspaceID: "ws", ApplicationID: "app", Stream: StreamBuildEvent}); !errors.Is(err, ErrMissingTimestamp) {
		t.Fatalf("zero timestamp = %v, want ErrMissingTimestamp", err)
	}
	if err := client.WriteEvent(ctx, EventEntry{WorkspaceID: "ws", ApplicationID: "app", Stream: "other", Timestamp: testTime}); !errors.Is(err, ErrInvalidStream) {
		t.Fatalf("invalid stream = %v, want ErrInvalidStream", err)
	}
	if err := client.WriteRuntimeMetric(ctx, RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app"}); !errors.Is(err, ErrMissingTimestamp) {
		t.Fatalf("zero collected_at = %v, want ErrMissingTimestamp", err)
	}
	if _, err := client.QueryEvents(ctx, EventQuery{WorkspaceID: "ws", ApplicationID: "app", Stream: "nope"}); !errors.Is(err, ErrInvalidStream) {
		t.Fatalf("invalid query stream = %v, want ErrInvalidStream", err)
	}
	// Empty writes are no-ops and must not require configuration.
	if err := client.WriteBuildLog(ctx); err != nil {
		t.Fatalf("empty WriteBuildLog = %v, want nil", err)
	}
}

// ---------- VictoriaLogs ingestion ----------

func TestClientInsertRequestShape(t *testing.T) {
	rec := &logsRecorder{}
	client := newLogsClient(t, rec.handler())

	entry := BuildLogEntry{
		WorkspaceID: "ws1", ApplicationID: "app1", BuildID: "b1", AttemptID: "a1",
		Seq: 7, Content: "step 1/3 done", Truncated: false, Timestamp: testTime,
	}
	if err := client.WriteBuildLog(context.Background(), entry); err != nil {
		t.Fatalf("WriteBuildLog: %v", err)
	}
	snap := rec.snapshot()
	if got := snap.ingestQuery.Get("_stream_fields"); got != "stream,workspace_id,application_id" {
		t.Fatalf("_stream_fields = %q", got)
	}
	if got := snap.ingestQuery.Get("_msg_field"); got != "_msg" {
		t.Fatalf("_msg_field = %q", got)
	}
	if got := snap.ingestQuery.Get("_time_field"); got != "_time" {
		t.Fatalf("_time_field = %q", got)
	}
	if snap.ingestAuth != "Bearer tok-123" {
		t.Fatalf("Authorization = %q, want bearer token", snap.ingestAuth)
	}
	if snap.ingestCT != "application/json" {
		t.Fatalf("Content-Type = %q", snap.ingestCT)
	}
	lines := decodeIngestLines(t, snap.ingestBodies[0])
	if len(lines) != 1 {
		t.Fatalf("ingest body has %d lines, want 1", len(lines))
	}
	line := lines[0]
	if line["_msg"] != "step 1/3 done" || line["stream"] != "build_log" ||
		line["workspace_id"] != "ws1" || line["application_id"] != "app1" ||
		line["build_id"] != "b1" || line["attempt_id"] != "a1" ||
		line["seq"] != float64(7) || line["truncated"] != false {
		t.Fatalf("unexpected build log line: %#v", line)
	}
	parsed, err := time.Parse(time.RFC3339Nano, line["_time"].(string))
	if err != nil {
		t.Fatalf("parse _time %v: %v", line["_time"], err)
	}
	mustEqualTime(t, parsed, testTime, "_time")
}

func TestClientInsertRuntimeLogAndEvent(t *testing.T) {
	rec := &logsRecorder{}
	client := newLogsClient(t, rec.handler())

	rtLog := RuntimeLogEntry{
		WorkspaceID: "ws1", ApplicationID: "app1", ReleaseID: "rel1",
		PodUID: "pod-1", Container: "app", RestartCount: 2,
		Seq: 3, Content: "listening on :8080", Timestamp: testTime,
	}
	event := EventEntry{
		Stream: StreamRuntimeObservation, WorkspaceID: "ws1", ApplicationID: "app1",
		RefID: "op-9", Seq: 1, Kind: "OBSERVE",
		Payload: map[string]any{"readyReplicas": 1, "podUid": "pod-1"}, Timestamp: testTime,
	}
	if err := client.WriteRuntimeLog(context.Background(), rtLog); err != nil {
		t.Fatalf("WriteRuntimeLog: %v", err)
	}
	if err := client.WriteEvent(context.Background(), event); err != nil {
		t.Fatalf("WriteEvent: %v", err)
	}
	lines := decodeIngestLines(t, rec.ingestedBody(t))
	if len(lines) != 2 {
		t.Fatalf("ingest body has %d lines, want 2", len(lines))
	}
	rt := lines[0]
	if rt["stream"] != "runtime_log" || rt["release_id"] != "rel1" || rt["pod_uid"] != "pod-1" ||
		rt["container"] != "app" || rt["restart_count"] != float64(2) || rt["seq"] != float64(3) ||
		rt["_msg"] != "listening on :8080" {
		t.Fatalf("unexpected runtime log line: %#v", rt)
	}
	ev := lines[1]
	if ev["stream"] != "runtime_observation" || ev["ref_id"] != "op-9" || ev["kind"] != "OBSERVE" ||
		ev["_msg"] != "OBSERVE" || ev["seq"] != float64(1) {
		t.Fatalf("unexpected event line: %#v", ev)
	}
	payload, ok := ev["payload"].(map[string]any)
	if !ok || payload["readyReplicas"] != float64(1) || payload["podUid"] != "pod-1" {
		t.Fatalf("unexpected event payload: %#v", ev["payload"])
	}
}

// TestClientLogRoundTrip writes entries with hostile values, lets the mock
// server echo the exact ingested lines back as a query response, and checks
// the typed entries are reconstructed losslessly.
func TestClientLogRoundTrip(t *testing.T) {
	rec := &logsRecorder{}
	client := newLogsClient(t, rec.handler())

	hostileWorkspace := `ws "quo"te\`
	hostileApp := `app'ba\ck`
	build := BuildLogEntry{
		WorkspaceID: hostileWorkspace, ApplicationID: hostileApp,
		BuildID: `b"1`, AttemptID: `at\t1`,
		Seq: 1, Content: "line1\nline\"2\\tail", Truncated: true, Timestamp: testTime,
	}
	runtime := RuntimeLogEntry{
		WorkspaceID: hostileWorkspace, ApplicationID: hostileApp, ReleaseID: `r"1`,
		PodUID: `pod\uid`, Container: `main"x`, RestartCount: 1,
		Seq: 2, Content: "panic: oops\n\tgoroutine", Truncated: false, Timestamp: testTime,
	}
	event := EventEntry{
		Stream: StreamBuildEvent, WorkspaceID: hostileWorkspace, ApplicationID: hostileApp,
		RefID: `at\t1`, Seq: 4, Kind: `SUCCEED"ED`,
		Payload: map[string]any{"digest": `sha256:abc"def`, "logsComplete": true}, Timestamp: testTime,
	}
	ctx := context.Background()
	if err := client.WriteBuildLog(ctx, build); err != nil {
		t.Fatalf("WriteBuildLog: %v", err)
	}
	if err := client.WriteRuntimeLog(ctx, runtime); err != nil {
		t.Fatalf("WriteRuntimeLog: %v", err)
	}
	if err := client.WriteEvent(ctx, event); err != nil {
		t.Fatalf("WriteEvent: %v", err)
	}

	// The recorder echoes the ingest NDJSON verbatim as the query response;
	// the server-side _time field is the only timestamp representation.
	gotBuild, err := client.QueryBuildLogs(ctx, BuildLogQuery{WorkspaceID: hostileWorkspace, ApplicationID: hostileApp})
	if err != nil {
		t.Fatalf("QueryBuildLogs: %v", err)
	}
	if len(gotBuild) != 1 {
		t.Fatalf("QueryBuildLogs returned %d entries, want 1", len(gotBuild))
	}
	if !reflect.DeepEqual(gotBuild[0], build) {
		t.Fatalf("build log roundtrip mismatch:\n got %#v\nwant %#v", gotBuild[0], build)
	}

	gotRuntime, err := client.QueryRuntimeLogs(ctx, RuntimeLogQuery{WorkspaceID: hostileWorkspace, ApplicationID: hostileApp})
	if err != nil {
		t.Fatalf("QueryRuntimeLogs: %v", err)
	}
	if len(gotRuntime) != 1 || !reflect.DeepEqual(gotRuntime[0], runtime) {
		t.Fatalf("runtime log roundtrip mismatch:\n got %#v\nwant %#v", gotRuntime, runtime)
	}

	gotEvents, err := client.QueryEvents(ctx, EventQuery{WorkspaceID: hostileWorkspace, ApplicationID: hostileApp})
	if err != nil {
		t.Fatalf("QueryEvents: %v", err)
	}
	if len(gotEvents) != 1 {
		t.Fatalf("QueryEvents returned %d entries, want 1", len(gotEvents))
	}
	if gotEvents[0].Stream != event.Stream || gotEvents[0].RefID != event.RefID ||
		gotEvents[0].Seq != event.Seq || gotEvents[0].Kind != event.Kind {
		t.Fatalf("event scalar fields mismatch: %#v", gotEvents[0])
	}
	mustEqualTime(t, gotEvents[0].Timestamp, event.Timestamp, "event timestamp")
	// Payload numbers arrive as json.Number; compare via canonical JSON.
	gotPayload, err := json.Marshal(gotEvents[0].Payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	wantPayload, err := json.Marshal(event.Payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if string(gotPayload) != string(wantPayload) {
		t.Fatalf("event payload mismatch: got %s want %s", gotPayload, wantPayload)
	}
}

// TestClientLogsQLEscaping asserts that special characters in filter values
// are escaped in the LogsQL query string so they cannot inject syntax.
func TestClientLogsQLEscaping(t *testing.T) {
	rec := &logsRecorder{}
	client := newLogsClient(t, rec.handler())

	_, err := client.QueryRuntimeLogs(context.Background(), RuntimeLogQuery{
		WorkspaceID: `a"b`, ApplicationID: `c\d`,
		ReleaseID: `r"x`, PodUID: `p\y`, Container: `c"z`,
		Search: `need "quote" here`,
		Since:  testTime, Until: testTime.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("QueryRuntimeLogs: %v", err)
	}
	snap := rec.snapshot()
	query := snap.queryForm.Get("query")
	// Hand-written expectations, independent of the quoteLogsQL helper.
	for _, want := range []string{
		`stream:="runtime_log"`,
		`workspace_id:="a\"b"`,
		`application_id:="c\\d"`,
		`release_id:="r\"x"`,
		`pod_uid:="p\\y"`,
		`container:="c\"z"`,
		`*"need \"quote\" here"*`,
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("query %q missing fragment %q", query, want)
		}
	}
	if got := snap.queryRawQuery.Get("limit"); got != strconv.Itoa(DefaultQueryLimit) {
		t.Fatalf("limit param = %q, want %d", got, DefaultQueryLimit)
	}
	if got := snap.queryRawQuery.Get("start"); got != testTime.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("start param = %q", got)
	}
	if got := snap.queryRawQuery.Get("end"); got != testTime.Add(time.Minute).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("end param = %q", got)
	}
}

func TestClientBuildLogsQueryFilters(t *testing.T) {
	rec := &logsRecorder{}
	client := newLogsClient(t, rec.handler())

	_, err := client.QueryBuildLogs(context.Background(), BuildLogQuery{
		WorkspaceID: "ws", ApplicationID: "app", BuildID: "b-7", AfterSeq: 12, Limit: 33,
	})
	if err != nil {
		t.Fatalf("QueryBuildLogs: %v", err)
	}
	query := rec.snapshot().queryForm.Get("query")
	for _, want := range []string{
		`stream:="build_log"`,
		`workspace_id:="ws"`,
		`application_id:="app"`,
		`build_id:="b-7"`,
		`seq:>12`,
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("query %q missing fragment %q", query, want)
		}
	}
	if got := rec.snapshot().queryRawQuery.Get("limit"); got != "33" {
		t.Fatalf("limit = %q, want 33", got)
	}
}

func TestClientEventsQueryDefaultStreams(t *testing.T) {
	rec := &logsRecorder{}
	client := newLogsClient(t, rec.handler())

	if _, err := client.QueryEvents(context.Background(), EventQuery{
		WorkspaceID: "ws", ApplicationID: "app", RefID: "op-1", Limit: 5,
	}); err != nil {
		t.Fatalf("QueryEvents: %v", err)
	}
	query := rec.snapshot().queryForm.Get("query")
	for _, want := range []string{
		`stream:="build_event" OR stream:="runtime_observation"`,
		`workspace_id:="ws"`,
		`application_id:="app"`,
		`ref_id:="op-1"`,
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("query %q missing fragment %q", query, want)
		}
	}
	if got := rec.snapshot().queryRawQuery.Get("limit"); got != "5" {
		t.Fatalf("limit = %q, want 5", got)
	}
}

func TestClientSortsEntriesByTimestampAndSeq(t *testing.T) {
	// The mock returns records out of order; the client must re-sort
	// chronologically regardless of transport order.
	handler := func(w http.ResponseWriter, req *http.Request) {
		late := testTime.Add(time.Second)
		lines := []string{
			fmt.Sprintf(`{"_time":%q,"_msg":"late","stream":"build_log","workspace_id":"ws","application_id":"app","build_id":"b","attempt_id":"a","seq":9,"truncated":false}`, late.Format(time.RFC3339Nano)),
			fmt.Sprintf(`{"_time":%q,"_msg":"early","stream":"build_log","workspace_id":"ws","application_id":"app","build_id":"b","attempt_id":"a","seq":1,"truncated":false}`, testTime.Format(time.RFC3339Nano)),
			fmt.Sprintf(`{"_time":%q,"_msg":"early2","stream":"build_log","workspace_id":"ws","application_id":"app","build_id":"b","attempt_id":"a","seq":2,"truncated":false}`, testTime.Format(time.RFC3339Nano)),
		}
		_, _ = w.Write([]byte(strings.Join(lines, "\n") + "\n"))
	}
	client := newLogsClient(t, handler)
	got, err := client.QueryBuildLogs(context.Background(), BuildLogQuery{WorkspaceID: "ws", ApplicationID: "app"})
	if err != nil {
		t.Fatalf("QueryBuildLogs: %v", err)
	}
	if len(got) != 3 || got[0].Content != "early" || got[1].Content != "early2" || got[2].Content != "late" {
		t.Fatalf("entries not sorted chronologically: %#v", got)
	}
}

// ---------- VictoriaLogs error handling ----------

func TestClientLogsErrorStatus(t *testing.T) {
	handler := func(w http.ResponseWriter, req *http.Request) {
		http.Error(w, "storage exploded", http.StatusInternalServerError)
	}
	client := newLogsClient(t, handler)
	ctx := context.Background()
	err := client.WriteBuildLog(ctx, BuildLogEntry{WorkspaceID: "ws", ApplicationID: "app", Timestamp: testTime})
	var httpErr *Error
	if !errors.As(err, &httpErr) {
		t.Fatalf("WriteBuildLog error = %v, want *Error", err)
	}
	if httpErr.StatusCode != 500 || httpErr.Endpoint != "VictoriaLogs insert" || !strings.Contains(httpErr.Body, "storage exploded") {
		t.Fatalf("unexpected Error value: %#v", httpErr)
	}
	_, err = client.QueryBuildLogs(ctx, BuildLogQuery{WorkspaceID: "ws", ApplicationID: "app"})
	if !errors.As(err, &httpErr) || httpErr.StatusCode != 500 || httpErr.Endpoint != "VictoriaLogs query" {
		t.Fatalf("QueryBuildLogs error = %v, want query *Error", err)
	}
}

func TestClientResponseBodyCap(t *testing.T) {
	origCap := maxResponseBodyBytes
	maxResponseBodyBytes = 128
	t.Cleanup(func() { maxResponseBodyBytes = origCap })
	handler := func(w http.ResponseWriter, req *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat(`{"_msg":"x"}`, 64)))
	}
	client := newLogsClient(t, handler)
	_, err := client.QueryBuildLogs(context.Background(), BuildLogQuery{WorkspaceID: "ws", ApplicationID: "app"})
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("capped response error = %v, want size-cap failure", err)
	}
}

func TestClientContextCancellation(t *testing.T) {
	client := newLogsClient(t, func(w http.ResponseWriter, req *http.Request) {
		time.Sleep(50 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := client.WriteBuildLog(ctx, BuildLogEntry{WorkspaceID: "ws", ApplicationID: "app", Timestamp: testTime})
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled write = %v, want context.Canceled", err)
	}
	_, err = client.QueryBuildLogs(ctx, BuildLogQuery{WorkspaceID: "ws", ApplicationID: "app"})
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled query = %v, want context.Canceled", err)
	}
}

// ---------- VictoriaMetrics ingestion ----------

func metricsRecorder(t *testing.T, status int, body string) (*Client, *[]string, *http.Header) {
	t.Helper()
	var bodies []string
	var headers http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		data, _ := io.ReadAll(req.Body)
		bodies = append(bodies, string(data))
		h := req.Header.Clone()
		headers = h
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(Config{MetricsURL: server.URL, BearerToken: "tok-123"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client, &bodies, &headers
}

func TestClientMetricImport(t *testing.T) {
	client, bodies, headers := metricsRecorder(t, http.StatusNoContent, "")
	sample := RuntimeMetricSample{
		WorkspaceID: "ws", ApplicationID: "app", ReleaseID: `r"1`,
		Generation: 3, PodUID: `p\od`, CPUNanoCores: 1_000_000_000,
		CPUWindowMillis: 1000, MemoryWorkingSetBytes: 52_428_800,
		CollectedAt: time.UnixMilli(1700000000123),
	}
	if err := client.WriteRuntimeMetric(context.Background(), sample); err != nil {
		t.Fatalf("WriteRuntimeMetric: %v", err)
	}
	if len(*bodies) != 1 {
		t.Fatalf("expected one import request, got %d", len(*bodies))
	}
	if (*headers).Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("Content-Type = %q", (*headers).Get("Content-Type"))
	}
	if (*headers).Get("Authorization") != "Bearer tok-123" {
		t.Fatalf("Authorization = %q", (*headers).Get("Authorization"))
	}
	want := strings.Join([]string{
		`yumme_runtime_cpu_nano_cores{workspace_id="ws",application_id="app",release_id="r\"1",generation="3",pod_uid="p\\od"} 1000000000 1700000000123`,
		`yumme_runtime_cpu_window_millis{workspace_id="ws",application_id="app",release_id="r\"1",generation="3",pod_uid="p\\od"} 1000 1700000000123`,
		`yumme_runtime_memory_working_set_bytes{workspace_id="ws",application_id="app",release_id="r\"1",generation="3",pod_uid="p\\od"} 52428800 1700000000123`,
	}, "\n") + "\n"
	if (*bodies)[0] != want {
		t.Fatalf("import body =\n%q\nwant\n%q", (*bodies)[0], want)
	}
}

func TestClientMetricImportErrorStatus(t *testing.T) {
	client, _, _ := metricsRecorder(t, http.StatusServiceUnavailable, "vm busy")
	err := client.WriteRuntimeMetric(context.Background(), RuntimeMetricSample{
		WorkspaceID: "ws", ApplicationID: "app", CollectedAt: testTime,
	})
	var httpErr *Error
	if !errors.As(err, &httpErr) || httpErr.StatusCode != 503 || httpErr.Endpoint != "VictoriaMetrics import" || !strings.Contains(httpErr.Body, "vm busy") {
		t.Fatalf("WriteRuntimeMetric error = %v, want import *Error", err)
	}
}

// ---------- VictoriaMetrics querying ----------

func exportHandler(t *testing.T, rawQuery *string, lines []string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/v1/export" || req.Method != http.MethodGet {
			http.NotFound(w, req)
			return
		}
		*rawQuery = req.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(strings.Join(lines, "\n") + "\n"))
	}
}

func exportSeries(name, pod, release string, generation string, value string, ts int64) string {
	labels := fmt.Sprintf(`"__name__":%q,"workspace_id":"ws","application_id":"app","release_id":%q,"generation":%q,"pod_uid":%q`, name, release, generation, pod)
	return fmt.Sprintf(`{"metric":{%s},"values":[%q],"timestamps":[%d]}`, labels, value, ts)
}

func TestClientMetricExportRoundTrip(t *testing.T) {
	var rawQuery string
	// Two samples at different timestamps/pods; the three series of the first
	// sample are spread across lines and unordered on purpose.
	lines := []string{
		exportSeries(MetricMemoryWorkingSetBytes, "pod-b", "rel2", "4", "2048", 1700000000567),
		exportSeries(MetricCPUWindowMillis, "pod-a", "rel1", "3", "1000", 1700000000123),
		exportSeries(MetricCPUNanoCores, "pod-a", "rel1", "3", "250000000", 1700000000123),
		exportSeries(MetricMemoryWorkingSetBytes, "pod-a", "rel1", "3", "52428800", 1700000000123),
		exportSeries(MetricCPUNanoCores, "pod-b", "rel2", "4", "400000000", 1700000000567),
		exportSeries(MetricCPUWindowMillis, "pod-b", "rel2", "4", "1000", 1700000000567),
	}
	server := httptest.NewServer(exportHandler(t, &rawQuery, lines))
	t.Cleanup(server.Close)
	client, err := NewClient(Config{MetricsURL: server.URL, BearerToken: "tok-123"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	got, err := client.QueryRuntimeMetrics(context.Background(), RuntimeMetricQuery{
		WorkspaceID: "ws", ApplicationID: "app",
		Since: time.UnixMilli(1700000000000), Until: time.UnixMilli(1700000000999),
	})
	if err != nil {
		t.Fatalf("QueryRuntimeMetrics: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("QueryRuntimeMetrics returned %d samples, want 2: %#v", len(got), got)
	}
	first, second := got[0], got[1]
	mustEqualTime(t, first.CollectedAt, time.UnixMilli(1700000000123), "sample[0].CollectedAt")
	mustEqualTime(t, second.CollectedAt, time.UnixMilli(1700000000567), "sample[1].CollectedAt")
	if first.PodUID != "pod-a" || first.ReleaseID != "rel1" || first.Generation != 3 ||
		first.CPUNanoCores != 250000000 || first.CPUWindowMillis != 1000 || first.MemoryWorkingSetBytes != 52428800 {
		t.Fatalf("sample[0] mismatch: %#v", first)
	}
	if second.PodUID != "pod-b" || second.CPUNanoCores != 400000000 || second.MemoryWorkingSetBytes != 2048 {
		t.Fatalf("sample[1] mismatch: %#v", second)
	}
	// Selector and window parameters.
	params, err := url.ParseQuery(rawQuery)
	if err != nil {
		t.Fatalf("parse export query: %v", err)
	}
	selector := params.Get("match[]")
	for _, want := range []string{
		`__name__=~"^yumme_runtime_(cpu_nano_cores|cpu_window_millis|memory_working_set_bytes)$"`,
		`workspace_id="ws"`,
		`application_id="app"`,
	} {
		if !strings.Contains(selector, want) {
			t.Fatalf("selector %q missing fragment %q", selector, want)
		}
	}
	if !strings.HasPrefix(selector, "{") || !strings.HasSuffix(selector, "}") {
		t.Fatalf("selector %q is not a matcher block", selector)
	}
	if got := params.Get("start"); got != "1700000000" {
		t.Fatalf("start = %q", got)
	}
	if got := params.Get("end"); got != "1700000000" {
		t.Fatalf("end = %q (unix truncation of 1700000000.999 expected to differ)", got)
	}
}

func TestClientMetricExportFilteringAndLimit(t *testing.T) {
	var rawQuery string
	base := int64(1700000000000)
	lines := make([]string, 0, 9)
	for i := 0; i < 3; i++ {
		ts := base + int64(i)*1000
		lines = append(lines,
			exportSeries(MetricCPUNanoCores, "pod-a", "rel1", "3", strconv.FormatInt(100+int64(i), 10), ts),
			exportSeries(MetricCPUWindowMillis, "pod-a", "rel1", "3", "1000", ts),
			exportSeries(MetricMemoryWorkingSetBytes, "pod-a", "rel1", "3", "42", ts),
		)
	}
	server := httptest.NewServer(exportHandler(t, &rawQuery, lines))
	t.Cleanup(server.Close)
	client, err := NewClient(Config{MetricsURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()

	// Limit keeps the newest samples of the window, in ascending order.
	got, err := client.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{
		WorkspaceID: "ws", ApplicationID: "app", Limit: 2,
	})
	if err != nil {
		t.Fatalf("QueryRuntimeMetrics: %v", err)
	}
	if len(got) != 2 || got[0].CPUNanoCores != 101 || got[1].CPUNanoCores != 102 {
		t.Fatalf("limit semantics mismatch: %#v", got)
	}

	// Release/pod filters are embedded in the selector.
	if _, err := client.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{
		WorkspaceID: "ws", ApplicationID: "app", ReleaseID: `r"1`, PodUID: `p\2`,
	}); err != nil {
		t.Fatalf("QueryRuntimeMetrics: %v", err)
	}
	params, _ := url.ParseQuery(rawQuery)
	selector := params.Get("match[]")
	if !strings.Contains(selector, `release_id="r\"1"`) || !strings.Contains(selector, `pod_uid="p\\2"`) {
		t.Fatalf("selector %q missing escaped release/pod matchers", selector)
	}

	// The inclusive time window is refined after the seconds-granular export.
	got, err = client.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{
		WorkspaceID: "ws", ApplicationID: "app",
		Since: time.UnixMilli(base + 1000), Until: time.UnixMilli(base + 1000),
	})
	if err != nil {
		t.Fatalf("QueryRuntimeMetrics: %v", err)
	}
	if len(got) != 1 || got[0].CPUNanoCores != 101 {
		t.Fatalf("inclusive window mismatch: %#v", got)
	}
}

func TestClientMetricExportErrorStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Error(w, "nope", http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(Config{MetricsURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = client.QueryRuntimeMetrics(context.Background(), RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app"})
	var httpErr *Error
	if !errors.As(err, &httpErr) || httpErr.StatusCode != 400 || httpErr.Endpoint != "VictoriaMetrics export" {
		t.Fatalf("QueryRuntimeMetrics error = %v, want export *Error", err)
	}
}

func TestClientQueryScopeValidation(t *testing.T) {
	client := &Client{http: &http.Client{}, logsURL: nil, metricsURL: nil}
	ctx := context.Background()
	if _, err := client.QueryBuildLogs(ctx, BuildLogQuery{ApplicationID: "app"}); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("QueryBuildLogs scope = %v, want ErrMissingScope", err)
	}
	if _, err := client.QueryRuntimeLogs(ctx, RuntimeLogQuery{WorkspaceID: "ws"}); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("QueryRuntimeLogs scope = %v, want ErrMissingScope", err)
	}
	if _, err := client.QueryEvents(ctx, EventQuery{}); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("QueryEvents scope = %v, want ErrMissingScope", err)
	}
	if _, err := client.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws"}); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("QueryRuntimeMetrics scope = %v, want ErrMissingScope", err)
	}
	if _, err := client.LatestRuntimeLog(ctx, "ws", "app", "", "main", 0); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("LatestRuntimeLog scope = %v, want ErrMissingScope", err)
	}
}

func TestRuntimeMetricSelectorRegexMatcher(t *testing.T) {
	selector := runtimeMetricSelector(RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app"})
	// The metric-name filter must be a regex matcher; a plain __name__=
	// equality matcher would compare the whole series name against the regex
	// text and select nothing.
	for _, want := range []string{
		`__name__=~"^yumme_runtime_(cpu_nano_cores|cpu_window_millis|memory_working_set_bytes)$"`,
		`workspace_id="ws"`,
		`application_id="app"`,
	} {
		if !strings.Contains(selector, want) {
			t.Fatalf("selector %q missing fragment %q", selector, want)
		}
	}
	if strings.Contains(selector, `__name__="`) {
		t.Fatalf("selector %q must use the regex matcher __name__=~", selector)
	}
}

func TestClientLatestRuntimeLog(t *testing.T) {
	rec := &logsRecorder{}
	client := newLogsClient(t, rec.handler())

	// Three chunks of one stream, deliberately out of Seq order with a later
	// timestamp on a lower Seq; the tail lookup must still surface Seq 9.
	mk := func(seq int64, ts time.Time) RuntimeLogEntry {
		return RuntimeLogEntry{
			WorkspaceID: "ws", ApplicationID: "app", ReleaseID: "rel1",
			PodUID: "pod-1", Container: "main", RestartCount: 2,
			Seq: seq, Content: fmt.Sprintf("chunk-%d", seq), Timestamp: ts,
		}
	}
	if err := client.WriteRuntimeLog(context.Background(),
		mk(9, testTime),
		mk(3, testTime.Add(time.Second)),
		mk(7, testTime),
	); err != nil {
		t.Fatalf("WriteRuntimeLog: %v", err)
	}

	got, err := client.LatestRuntimeLog(context.Background(), "ws", "app", "pod-1", "main", 2)
	if err != nil {
		t.Fatalf("LatestRuntimeLog: %v", err)
	}
	if got == nil {
		t.Fatalf("LatestRuntimeLog = nil, want the Seq-9 entry")
	}
	if got.Seq != 9 || got.Content != "chunk-9" {
		t.Fatalf("LatestRuntimeLog = seq %d content %q, want seq 9 chunk-9", got.Seq, got.Content)
	}
	if got.PodUID != "pod-1" || got.Container != "main" || got.RestartCount != 2 ||
		got.WorkspaceID != "ws" || got.ApplicationID != "app" {
		t.Fatalf("LatestRuntimeLog stream identity mismatch: %#v", got)
	}
	mustEqualTime(t, got.Timestamp, testTime, "LatestRuntimeLog timestamp")

	// The query must target the exact stream with a bounded newest-first tail.
	snap := rec.snapshot()
	query := snap.queryForm.Get("query")
	for _, want := range []string{
		`stream:="runtime_log"`,
		`workspace_id:="ws"`,
		`application_id:="app"`,
		`pod_uid:="pod-1"`,
		`container:="main"`,
		`restart_count:=2`,
		`| sort by (_time desc) | limit 16`,
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("query %q missing fragment %q", query, want)
		}
	}
	if gotLimit := snap.queryRawQuery.Get("limit"); gotLimit != strconv.Itoa(latestRuntimeLogTailLimit) {
		t.Fatalf("limit param = %q, want %d", gotLimit, latestRuntimeLogTailLimit)
	}
}

func TestClientLatestRuntimeLogEmptyStream(t *testing.T) {
	rec := &logsRecorder{}
	client := newLogsClient(t, rec.handler())
	got, err := client.LatestRuntimeLog(context.Background(), "ws", "app", "pod-1", "main", 0)
	if err != nil {
		t.Fatalf("LatestRuntimeLog: %v", err)
	}
	if got != nil {
		t.Fatalf("LatestRuntimeLog = %#v, want nil on empty stream", got)
	}
}

// ---------- MemoryStore ----------

func TestMemoryStoreBuildLogDedupAndPagination(t *testing.T) {
	store := NewMemoryStore(0)
	ctx := context.Background()
	for i := 1; i <= 10; i++ {
		if err := store.WriteBuildLog(ctx, BuildLogEntry{
			WorkspaceID: "ws", ApplicationID: "app", BuildID: "b1", AttemptID: "a1",
			Seq: int64(i), Content: fmt.Sprintf("chunk-%d", i), Timestamp: testTime.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("WriteBuildLog: %v", err)
		}
	}
	// Idempotent re-write of the same (attempt, seq) does not duplicate.
	dup := BuildLogEntry{WorkspaceID: "ws", ApplicationID: "app", BuildID: "b1", AttemptID: "a1", Seq: 5, Content: "chunk-5", Timestamp: testTime.Add(5 * time.Second)}
	if err := store.WriteBuildLog(ctx, dup); err != nil {
		t.Fatalf("WriteBuildLog dup: %v", err)
	}
	got, err := store.QueryBuildLogs(ctx, BuildLogQuery{WorkspaceID: "ws", ApplicationID: "app", BuildID: "b1", AfterSeq: 4, Limit: 3})
	if err != nil {
		t.Fatalf("QueryBuildLogs: %v", err)
	}
	if len(got) != 3 || got[0].Seq != 5 || got[1].Seq != 6 || got[2].Seq != 7 {
		t.Fatalf("pagination mismatch: %#v", got)
	}
	if got[0].Content != "chunk-5" {
		t.Fatalf("idempotent rewrite did not keep stored content: %#v", got[0])
	}
	// Conflicting rewrite on the same key is last-writer-wins.
	if err := store.WriteBuildLog(ctx, BuildLogEntry{WorkspaceID: "ws", ApplicationID: "app", BuildID: "b1", AttemptID: "a1", Seq: 5, Content: "chunk-5-fixed", Timestamp: testTime.Add(5 * time.Second)}); err != nil {
		t.Fatalf("WriteBuildLog conflict: %v", err)
	}
	got, err = store.QueryBuildLogs(ctx, BuildLogQuery{WorkspaceID: "ws", ApplicationID: "app", BuildID: "b1", AfterSeq: 4, Limit: 1})
	if err != nil || len(got) != 1 || got[0].Content != "chunk-5-fixed" {
		t.Fatalf("conflict rewrite mismatch: %#v (err=%v)", got, err)
	}
	// Scope filters.
	if _, err := store.QueryBuildLogs(ctx, BuildLogQuery{WorkspaceID: "other", ApplicationID: "app"}); err != nil || len(mustQueryBuild(t, store, "other", "app")) != 0 {
		t.Fatalf("foreign scope returned entries")
	}
	if _, err := store.QueryBuildLogs(ctx, BuildLogQuery{WorkspaceID: "ws"}); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("QueryBuildLogs scope = %v, want ErrMissingScope", err)
	}
}

func mustQueryBuild(t *testing.T, store *MemoryStore, ws, app string) []BuildLogEntry {
	t.Helper()
	got, err := store.QueryBuildLogs(context.Background(), BuildLogQuery{WorkspaceID: ws, ApplicationID: app})
	if err != nil {
		t.Fatalf("QueryBuildLogs: %v", err)
	}
	return got
}

func TestMemoryStoreRuntimeLogFilters(t *testing.T) {
	store := NewMemoryStore(0)
	ctx := context.Background()
	base := testTime
	write := func(pod, container, release string, seq int64, content string, ts time.Time) {
		if err := store.WriteRuntimeLog(ctx, RuntimeLogEntry{
			WorkspaceID: "ws", ApplicationID: "app", ReleaseID: release,
			PodUID: pod, Container: container, RestartCount: 1,
			Seq: seq, Content: content, Timestamp: ts,
		}); err != nil {
			t.Fatalf("WriteRuntimeLog: %v", err)
		}
	}
	write("pod-a", "web", "rel1", 1, "GET /health 200", base)
	write("pod-a", "web", "rel1", 2, "GET /metrics 200", base.Add(time.Second))
	write("pod-a", "worker", "rel1", 1, "job scheduled", base.Add(2*time.Second))
	write("pod-b", "web", "rel2", 1, "GET /health 500", base.Add(3*time.Second))

	got, err := store.QueryRuntimeLogs(ctx, RuntimeLogQuery{WorkspaceID: "ws", ApplicationID: "app", ReleaseID: "rel1", PodUID: "pod-a", Container: "web"})
	if err != nil {
		t.Fatalf("QueryRuntimeLogs: %v", err)
	}
	if len(got) != 2 || got[0].Seq != 1 || got[1].Seq != 2 {
		t.Fatalf("release/pod/container filter mismatch: %#v", got)
	}

	got, err = store.QueryRuntimeLogs(ctx, RuntimeLogQuery{WorkspaceID: "ws", ApplicationID: "app", Search: "/health"})
	if err != nil || len(got) != 2 {
		t.Fatalf("substring search mismatch: %#v (err=%v)", got, err)
	}
	got, err = store.QueryRuntimeLogs(ctx, RuntimeLogQuery{WorkspaceID: "ws", ApplicationID: "app", Search: "/HEALTH"})
	if err != nil || len(got) != 0 {
		t.Fatalf("search must be case-sensitive: %#v (err=%v)", got, err)
	}

	got, err = store.QueryRuntimeLogs(ctx, RuntimeLogQuery{
		WorkspaceID: "ws", ApplicationID: "app",
		Since: base.Add(time.Second), Until: base.Add(2 * time.Second),
	})
	if err != nil || len(got) != 2 || got[0].Seq != 2 || got[0].Container != "web" || got[1].Container != "worker" {
		t.Fatalf("inclusive window mismatch: %#v (err=%v)", got, err)
	}

	// Same stream key replaces in place.
	write("pod-a", "web", "rel1", 1, "GET /health 200 (retried)", base)
	got, err = store.QueryRuntimeLogs(ctx, RuntimeLogQuery{WorkspaceID: "ws", ApplicationID: "app", PodUID: "pod-a", Container: "web"})
	if err != nil || len(got) != 2 || got[0].Content != "GET /health 200 (retried)" {
		t.Fatalf("runtime log dedup mismatch: %#v (err=%v)", got, err)
	}
}

func TestMemoryStoreEventsAndPayloadIsolation(t *testing.T) {
	store := NewMemoryStore(0)
	ctx := context.Background()
	buildEvent := EventEntry{
		Stream: StreamBuildEvent, WorkspaceID: "ws", ApplicationID: "app",
		RefID: "att-1", Seq: 1, Kind: "RUNNING",
		Payload: map[string]any{"stage": "BUILD"}, Timestamp: testTime,
	}
	obsEvent := EventEntry{
		Stream: StreamRuntimeObservation, WorkspaceID: "ws", ApplicationID: "app",
		RefID: "op-1", Seq: 1, Kind: "OBSERVE",
		Payload: map[string]any{"ready": 2}, Timestamp: testTime.Add(time.Second),
	}
	if err := store.WriteEvent(ctx, buildEvent, obsEvent); err != nil {
		t.Fatalf("WriteEvent: %v", err)
	}
	got, err := store.QueryEvents(ctx, EventQuery{WorkspaceID: "ws", ApplicationID: "app"})
	if err != nil || len(got) != 2 || got[0].Kind != "RUNNING" || got[1].Kind != "OBSERVE" {
		t.Fatalf("event query mismatch: %#v (err=%v)", got, err)
	}
	got, err = store.QueryEvents(ctx, EventQuery{WorkspaceID: "ws", ApplicationID: "app", Stream: StreamRuntimeObservation})
	if err != nil || len(got) != 1 || got[0].RefID != "op-1" {
		t.Fatalf("event stream filter mismatch: %#v (err=%v)", got, err)
	}
	got, err = store.QueryEvents(ctx, EventQuery{WorkspaceID: "ws", ApplicationID: "app", RefID: "att-1"})
	if err != nil || len(got) != 1 || got[0].Payload["stage"] != "BUILD" {
		t.Fatalf("event ref filter mismatch: %#v (err=%v)", got, err)
	}
	// Mutating a returned payload must not corrupt the stored entry.
	got[0].Payload["stage"] = "MUTATED"
	got[0].Payload["extra"] = "x"
	again, err := store.QueryEvents(ctx, EventQuery{WorkspaceID: "ws", ApplicationID: "app", RefID: "att-1"})
	if err != nil || again[0].Payload["stage"] != "BUILD" || len(again[0].Payload) != 1 {
		t.Fatalf("payload isolation violated: %#v (err=%v)", again, err)
	}
	if buildEvent.Payload["stage"] != "BUILD" {
		t.Fatalf("caller payload mutated by store: %#v", buildEvent.Payload)
	}
	if err := store.WriteEvent(ctx, EventEntry{Stream: "x", WorkspaceID: "ws", ApplicationID: "app", Timestamp: testTime}); !errors.Is(err, ErrInvalidStream) {
		t.Fatalf("invalid stream write = %v, want ErrInvalidStream", err)
	}
}

func TestMemoryStoreMetrics(t *testing.T) {
	store := NewMemoryStore(0)
	ctx := context.Background()
	base := time.UnixMilli(1700000000000)
	mk := func(pod string, ts time.Time, cpu int64) RuntimeMetricSample {
		return RuntimeMetricSample{
			WorkspaceID: "ws", ApplicationID: "app", ReleaseID: "rel1", Generation: 2,
			PodUID: pod, CPUNanoCores: cpu, CPUWindowMillis: 1000, MemoryWorkingSetBytes: cpu * 2, CollectedAt: ts,
		}
	}
	if err := store.WriteRuntimeMetric(ctx,
		mk("pod-a", base, 100),
		mk("pod-a", base.Add(time.Second), 200),
		mk("pod-b", base.Add(time.Second), 300),
	); err != nil {
		t.Fatalf("WriteRuntimeMetric: %v", err)
	}
	// Idempotent re-write on (pod, collected_at) replaces the sample.
	if err := store.WriteRuntimeMetric(ctx, mk("pod-a", base, 111)); err != nil {
		t.Fatalf("WriteRuntimeMetric dup: %v", err)
	}
	got, err := store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app"})
	if err != nil || len(got) != 3 || got[0].CPUNanoCores != 111 || got[1].PodUID != "pod-a" || got[2].PodUID != "pod-b" {
		t.Fatalf("metric store mismatch: %#v (err=%v)", got, err)
	}
	got, err = store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app", PodUID: "pod-b"})
	if err != nil || len(got) != 1 || got[0].CPUNanoCores != 300 {
		t.Fatalf("pod filter mismatch: %#v (err=%v)", got, err)
	}
	got, err = store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{
		WorkspaceID: "ws", ApplicationID: "app",
		Since: base.Add(time.Second), Until: base.Add(time.Second), Step: 30 * time.Second,
	})
	if err != nil || len(got) != 2 || got[0].PodUID != "pod-a" || got[1].PodUID != "pod-b" {
		t.Fatalf("window+step mismatch: %#v (err=%v)", got, err)
	}
	got, err = store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app", Limit: 1})
	// Newest-1 tail of the window: the pod-b sample at base+1s.
	if err != nil || len(got) != 1 || got[0].CPUNanoCores != 300 {
		t.Fatalf("metric limit mismatch: %#v (err=%v)", got, err)
	}
}

func TestMemoryStoreEviction(t *testing.T) {
	store := NewMemoryStore(4)
	ctx := context.Background()
	for i := 1; i <= 6; i++ {
		entry := BuildLogEntry{WorkspaceID: "ws", ApplicationID: "app", BuildID: "b", AttemptID: "a", Seq: int64(i), Content: fmt.Sprintf("c%d", i), Timestamp: testTime.Add(time.Duration(i) * time.Second)}
		if err := store.WriteBuildLog(ctx, entry); err != nil {
			t.Fatalf("WriteBuildLog: %v", err)
		}
		if err := store.WriteEvent(ctx, EventEntry{Stream: StreamBuildEvent, WorkspaceID: "ws", ApplicationID: "app", RefID: "a", Seq: int64(i), Kind: "K", Timestamp: testTime.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatalf("WriteEvent: %v", err)
		}
	}
	got, err := store.QueryBuildLogs(ctx, BuildLogQuery{WorkspaceID: "ws", ApplicationID: "app", Limit: MaxQueryLimit})
	if err != nil || len(got) != 4 || got[0].Seq != 3 || got[3].Seq != 6 {
		t.Fatalf("build log eviction mismatch: %#v (err=%v)", got, err)
	}
	events, err := store.QueryEvents(ctx, EventQuery{WorkspaceID: "ws", ApplicationID: "app", Limit: MaxQueryLimit})
	if err != nil || len(events) != 4 || events[0].Seq != 3 {
		t.Fatalf("event eviction mismatch: %#v (err=%v)", events, err)
	}
}

func TestMemoryStoreDefaultCap(t *testing.T) {
	store := NewMemoryStore(0) // default cap 10000
	ctx := context.Background()
	for i := 1; i <= 10001; i++ {
		if err := store.WriteBuildLog(ctx, BuildLogEntry{
			WorkspaceID: "ws", ApplicationID: "app", BuildID: "b", AttemptID: "a",
			Seq: int64(i), Content: "x", Timestamp: testTime.Add(time.Duration(i) * time.Millisecond),
		}); err != nil {
			t.Fatalf("WriteBuildLog: %v", err)
		}
	}
	got, err := store.QueryBuildLogs(ctx, BuildLogQuery{WorkspaceID: "ws", ApplicationID: "app", Limit: MaxQueryLimit})
	if err != nil || len(got) != 10000 || got[0].Seq != 2 || got[9999].Seq != 10001 {
		t.Fatalf("default cap trim mismatch: len=%d first=%d last=%d (err=%v)", len(got), firstSeq(got), lastSeq(got), err)
	}
}

func firstSeq(entries []BuildLogEntry) int64 {
	if len(entries) == 0 {
		return -1
	}
	return entries[0].Seq
}

func lastSeq(entries []BuildLogEntry) int64 {
	if len(entries) == 0 {
		return -1
	}
	return entries[len(entries)-1].Seq
}

func TestMemoryStoreConcurrentAccess(t *testing.T) {
	store := NewMemoryStore(500)
	ctx := context.Background()
	const writers = 8
	const perWriter = 200
	var wg sync.WaitGroup
	for g := 0; g < writers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				seq := int64(g*perWriter + i + 1)
				_ = store.WriteBuildLog(ctx, BuildLogEntry{WorkspaceID: "ws", ApplicationID: "app", BuildID: "b", AttemptID: "a", Seq: seq, Content: "x", Timestamp: testTime.Add(time.Duration(seq) * time.Millisecond)})
				_ = store.WriteRuntimeLog(ctx, RuntimeLogEntry{WorkspaceID: "ws", ApplicationID: "app", PodUID: "pod", Container: "c", Seq: seq, Content: "x", Timestamp: testTime.Add(time.Duration(seq) * time.Millisecond)})
				_ = store.WriteEvent(ctx, EventEntry{Stream: StreamBuildEvent, WorkspaceID: "ws", ApplicationID: "app", RefID: "a", Seq: seq, Kind: "K", Timestamp: testTime.Add(time.Duration(seq) * time.Millisecond)})
				_ = store.WriteRuntimeMetric(ctx, RuntimeMetricSample{WorkspaceID: "ws", ApplicationID: "app", PodUID: fmt.Sprintf("pod-%d", seq), CollectedAt: testTime.Add(time.Duration(seq) * time.Millisecond)})
				if i%25 == 0 {
					_, _ = store.QueryBuildLogs(ctx, BuildLogQuery{WorkspaceID: "ws", ApplicationID: "app", Limit: 10})
					_, _ = store.QueryRuntimeLogs(ctx, RuntimeLogQuery{WorkspaceID: "ws", ApplicationID: "app"})
					_, _ = store.QueryEvents(ctx, EventQuery{WorkspaceID: "ws", ApplicationID: "app"})
					_, _ = store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app"})
				}
			}
		}(g)
	}
	wg.Wait()

	got, err := store.QueryBuildLogs(ctx, BuildLogQuery{WorkspaceID: "ws", ApplicationID: "app", Limit: MaxQueryLimit})
	// Writers interleave, so eviction order follows insertion order, not seq
	// order; assert the cap holds and the surviving entries stay sorted.
	if err != nil || len(got) != 500 {
		t.Fatalf("concurrent build logs after eviction: len=%d first=%d last=%d (err=%v)", len(got), firstSeq(got), lastSeq(got), err)
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].Seq > got[i].Seq {
			t.Fatalf("concurrent build logs not sorted: %#v", got[max(0, i-2):i+1])
		}
	}
	metrics, err := store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{WorkspaceID: "ws", ApplicationID: "app", Limit: MaxQueryLimit})
	// 1600 unique (pod, ts) pairs, evicted to the cap of 500.
	if err != nil || len(metrics) != 500 {
		t.Fatalf("concurrent metrics after eviction: len=%d (err=%v)", len(metrics), err)
	}
}

func TestMemoryStoreMissingScope(t *testing.T) {
	store := NewMemoryStore(0)
	ctx := context.Background()
	if _, err := store.QueryBuildLogs(ctx, BuildLogQuery{}); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("QueryBuildLogs scope = %v", err)
	}
	if _, err := store.QueryRuntimeLogs(ctx, RuntimeLogQuery{}); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("QueryRuntimeLogs scope = %v", err)
	}
	if _, err := store.QueryEvents(ctx, EventQuery{}); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("QueryEvents scope = %v", err)
	}
	if _, err := store.QueryRuntimeMetrics(ctx, RuntimeMetricQuery{}); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("QueryRuntimeMetrics scope = %v", err)
	}
	if _, err := store.LatestRuntimeLog(ctx, "ws", "app", "", "main", 0); !errors.Is(err, ErrMissingScope) {
		t.Fatalf("LatestRuntimeLog scope = %v, want ErrMissingScope", err)
	}
}

func TestMemoryStoreLatestRuntimeLog(t *testing.T) {
	store := NewMemoryStore(0)
	ctx := context.Background()

	// Empty stream -> (nil, nil).
	entry, err := store.LatestRuntimeLog(ctx, "ws", "app", "pod-1", "main", 0)
	if err != nil {
		t.Fatalf("LatestRuntimeLog empty store: %v", err)
	}
	if entry != nil {
		t.Fatalf("LatestRuntimeLog empty store = %#v, want nil", entry)
	}

	mk := func(pod string, restart int32, seq int64) RuntimeLogEntry {
		return RuntimeLogEntry{
			WorkspaceID: "ws", ApplicationID: "app",
			PodUID: pod, Container: "main", RestartCount: restart,
			Seq: seq, Content: fmt.Sprintf("chunk-%d", seq),
			Timestamp: testTime.Add(time.Duration(seq) * time.Millisecond),
		}
	}
	if err := store.WriteRuntimeLog(ctx,
		mk("pod-1", 0, 1),
		mk("pod-1", 0, 5),
		mk("pod-1", 0, 3),
		mk("pod-1", 1, 2), // restart_count isolates the stream
		mk("pod-2", 0, 9), // pod isolates the stream
	); err != nil {
		t.Fatalf("WriteRuntimeLog: %v", err)
	}

	got, err := store.LatestRuntimeLog(ctx, "ws", "app", "pod-1", "main", 0)
	if err != nil || got == nil {
		t.Fatalf("LatestRuntimeLog = %#v, err=%v; want the Seq-5 entry", got, err)
	}
	if got.Seq != 5 || got.Content != "chunk-5" {
		t.Fatalf("LatestRuntimeLog = seq %d content %q, want seq 5 chunk-5", got.Seq, got.Content)
	}
	// The returned pointer must reference a copy, never the stored entry.
	got.Content = "mutated"
	again, err := store.LatestRuntimeLog(ctx, "ws", "app", "pod-1", "main", 0)
	if err != nil || again == nil || again.Content != "chunk-5" {
		t.Fatalf("caller mutation leaked into the store: %#v (err=%v)", again, err)
	}

	// Restart count and pod isolate streams even for the same app.
	restart1, err := store.LatestRuntimeLog(ctx, "ws", "app", "pod-1", "main", 1)
	if err != nil || restart1 == nil || restart1.Seq != 2 {
		t.Fatalf("LatestRuntimeLog restart=1 = %#v, err=%v; want the Seq-2 entry", restart1, err)
	}
	pod2, err := store.LatestRuntimeLog(ctx, "ws", "app", "pod-2", "main", 0)
	if err != nil || pod2 == nil || pod2.Seq != 9 {
		t.Fatalf("LatestRuntimeLog pod-2 = %#v, err=%v; want the Seq-9 entry", pod2, err)
	}

	// Unknown stream -> (nil, nil).
	missing, err := store.LatestRuntimeLog(ctx, "ws", "app", "pod-1", "sidecar", 0)
	if err != nil {
		t.Fatalf("LatestRuntimeLog unknown stream: %v", err)
	}
	if missing != nil {
		t.Fatalf("LatestRuntimeLog unknown stream = %#v, want nil", missing)
	}
}
