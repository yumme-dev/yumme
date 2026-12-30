package victoria

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	insertLogsPath = "/insert/jsonline"
	selectLogsPath = "/select/logsql/query"
	importPath     = "/api/v1/import/prometheus"
	exportPath     = "/api/v1/export"

	// Ingestion common parameters: stream identity fields, message field and
	// time field for every NDJSON line this client writes.
	ingestStreamFields = "stream,workspace_id,application_id"
	ingestMsgField     = "_msg"
	ingestTimeField    = "_time"

	contentTypeJSON = "application/json"
	contentTypeForm = "application/x-www-form-urlencoded"
	contentTypeText = "text/plain; charset=utf-8"

	// maxErrorSnippetBytes caps how much of a non-2xx response body is kept in
	// the returned Error.
	maxErrorSnippetBytes = 4 << 10
	// drainLimit caps how much of an unread response body is drained before
	// closing, so connections can be reused without buffering huge bodies.
	drainLimit = 1 << 20

	defaultHTTPTimeout = 60 * time.Second
)

// maxResponseBodyBytes caps query response bodies. It is a variable so tests
// can shrink it; production code must not mutate it.
var maxResponseBodyBytes int64 = 32 << 20

// Error reports a non-2xx HTTP response from a Victoria service. Endpoint
// names the operation (for example "VictoriaLogs insert") and Body carries a
// capped snippet of the response body.
type Error struct {
	Endpoint   string
	StatusCode int
	Body       string
}

func (e *Error) Error() string {
	return fmt.Sprintf("victoria: %s returned status %d: %s", e.Endpoint, e.StatusCode, e.Body)
}

// Config configures Client. Both URLs are optional: a Client built without
// LogsURL rejects log/event operations and one built without MetricsURL
// rejects metric operations (ErrNotConfigured). HTTPClient may be nil, in
// which case a client with a 60s timeout and a tuned idle-connection pool is
// used.
type Config struct {
	LogsURL     string
	MetricsURL  string
	BearerToken string
	HTTPClient  *http.Client
}

// Client implements LogStore and MetricStore on top of VictoriaLogs and
// VictoriaMetrics. It is safe for concurrent use.
type Client struct {
	http       *http.Client
	logsURL    *url.URL // nil when LogsURL was not configured
	metricsURL *url.URL // nil when MetricsURL was not configured
	token      string
}

// NewClient validates the configured URLs and returns a Client. Empty URLs
// are allowed and disable the corresponding operations; non-empty URLs must
// parse as absolute http(s) URLs.
func NewClient(cfg Config) (*Client, error) {
	c := &Client{token: cfg.BearerToken, http: cfg.HTTPClient}
	if c.http == nil {
		// http.DefaultTransport keeps only two idle connections per host,
		// which serializes bursts of concurrent Victoria queries. Clone it
		// with a deeper per-host pool so parallel log/metric reads reuse
		// connections instead of churn-dialing new ones.
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConns = 64
		tr.MaxIdleConnsPerHost = 32
		tr.IdleConnTimeout = 90 * time.Second
		c.http = &http.Client{Timeout: defaultHTTPTimeout, Transport: tr}
	}
	if raw := strings.TrimSpace(cfg.LogsURL); raw != "" {
		u, err := parseBaseURL("LogsURL", raw)
		if err != nil {
			return nil, err
		}
		c.logsURL = u
	}
	if raw := strings.TrimSpace(cfg.MetricsURL); raw != "" {
		u, err := parseBaseURL("MetricsURL", raw)
		if err != nil {
			return nil, err
		}
		c.metricsURL = u
	}
	return c, nil
}

func parseBaseURL(name, raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("victoria: invalid %s %q: %w", name, raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("victoria: %s must use http or https scheme, got %q", name, raw)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("victoria: %s must contain a host, got %q", name, raw)
	}
	return u, nil
}

// resolveURL joins an API path onto a base URL, dropping any query or fragment.
func resolveURL(base *url.URL, path string) *url.URL {
	u := *base
	u.Path = strings.TrimSuffix(u.Path, "/") + path
	u.RawQuery = ""
	u.Fragment = ""
	return &u
}

func (c *Client) setAuth(req *http.Request) {
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	c.setAuth(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("victoria: %s %s: %w", req.Method, req.URL.Path, err)
	}
	return resp, nil
}

// drainAndClose discards a bounded remainder of the body and closes it so the
// underlying connection can return to the pool.
func drainAndClose(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainLimit))
	_ = resp.Body.Close()
}

func newHTTPError(endpoint string, resp *http.Response) error {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorSnippetBytes))
	return &Error{Endpoint: endpoint, StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(snippet))}
}

// readCappedBody reads the whole body while refusing responses larger than
// limit bytes.
func readCappedBody(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("victoria: read response body: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("victoria: response body exceeds %d bytes", limit)
	}
	return data, nil
}

func validateEntry(workspaceID, applicationID string, timestamp time.Time) error {
	if workspaceID == "" || applicationID == "" {
		return ErrMissingScope
	}
	if timestamp.IsZero() {
		return ErrMissingTimestamp
	}
	return nil
}

// validateNodeMetricSample enforces the node metric contract shared by Client
// and MemoryStore: node metrics are cluster-scoped (ErrMissingClusterScope)
// and carry a non-zero sample time (ErrMissingTimestamp).
func validateNodeMetricSample(s NodeMetricSample) error {
	if s.ClusterID == "" {
		return ErrMissingClusterScope
	}
	if s.SampledAt.IsZero() {
		return ErrMissingTimestamp
	}
	return nil
}

// ---------- VictoriaLogs ingestion ----------

func buildLogFields(e BuildLogEntry) map[string]any {
	return map[string]any{
		"_time":          e.Timestamp.UTC().Format(time.RFC3339Nano),
		"_msg":           e.Content,
		"stream":         StreamBuildLog,
		"workspace_id":   e.WorkspaceID,
		"application_id": e.ApplicationID,
		"build_id":       e.BuildID,
		"attempt_id":     e.AttemptID,
		"seq":            e.Seq,
		"truncated":      e.Truncated,
	}
}

func eventFields(e EventEntry) (map[string]any, error) {
	if e.Stream != StreamBuildEvent && e.Stream != StreamRuntimeObservation {
		return nil, ErrInvalidStream
	}
	// The message field must be non-empty for every ingested entry; events use
	// their kind (falling back to the stream name) as the message.
	msg := e.Kind
	if msg == "" {
		msg = e.Stream
	}
	fields := map[string]any{
		"_time":          e.Timestamp.UTC().Format(time.RFC3339Nano),
		"_msg":           msg,
		"stream":         e.Stream,
		"workspace_id":   e.WorkspaceID,
		"application_id": e.ApplicationID,
		"ref_id":         e.RefID,
		"kind":           e.Kind,
		"seq":            e.Seq,
	}
	if e.EnvironmentID != "" {
		fields["environment_id"] = e.EnvironmentID
	}
	if e.DeploymentID != "" {
		fields["deployment_id"] = e.DeploymentID
	}
	if e.DeploymentName != "" {
		fields["deployment_name"] = e.DeploymentName
	}
	if e.Payload != nil {
		raw, err := json.Marshal(e.Payload)
		if err != nil {
			return nil, fmt.Errorf("victoria: encode event payload: %w", err)
		}
		fields["payload"] = json.RawMessage(raw)
	}
	return fields, nil
}

// WriteBuildLog implements LogStore.
func (c *Client) WriteBuildLog(ctx context.Context, entries ...BuildLogEntry) error {
	lines := make([][]byte, 0, len(entries))
	for _, e := range entries {
		if err := validateEntry(e.WorkspaceID, e.ApplicationID, e.Timestamp); err != nil {
			return err
		}
		line, err := json.Marshal(buildLogFields(e))
		if err != nil {
			return fmt.Errorf("victoria: encode build log line: %w", err)
		}
		lines = append(lines, line)
	}
	return c.insertLines(ctx, lines)
}

// WriteEvent implements LogStore.
func (c *Client) WriteEvent(ctx context.Context, entries ...EventEntry) error {
	lines := make([][]byte, 0, len(entries))
	for _, e := range entries {
		if err := validateEntry(e.WorkspaceID, e.ApplicationID, e.Timestamp); err != nil {
			return err
		}
		fields, err := eventFields(e)
		if err != nil {
			return err
		}
		line, err := json.Marshal(fields)
		if err != nil {
			return fmt.Errorf("victoria: encode event line: %w", err)
		}
		lines = append(lines, line)
	}
	return c.insertLines(ctx, lines)
}

// insertLines posts NDJSON log lines to the VictoriaLogs JSON stream API.
func (c *Client) insertLines(ctx context.Context, lines [][]byte) error {
	if len(lines) == 0 {
		return nil
	}
	if c.logsURL == nil {
		return fmt.Errorf("%w: LogsURL (VictoriaLogs insert)", ErrNotConfigured)
	}
	target := resolveURL(c.logsURL, insertLogsPath)
	q := target.Query()
	q.Set("_stream_fields", ingestStreamFields)
	q.Set("_msg_field", ingestMsgField)
	q.Set("_time_field", ingestTimeField)
	target.RawQuery = q.Encode()
	var body bytes.Buffer
	for _, line := range lines {
		body.Write(line)
		body.WriteByte('\n')
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body.Bytes()))
	if err != nil {
		return fmt.Errorf("victoria: build insert request: %w", err)
	}
	req.Header.Set("Content-Type", contentTypeJSON)
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer drainAndClose(resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newHTTPError("VictoriaLogs insert", resp)
	}
	return nil
}

// ---------- LogsQL construction ----------

// quoteLogsQL renders value as a double-quoted LogsQL string literal,
// escaping every character that could otherwise break out of the literal
// (backslash, double quote and the control characters with Go-style escapes
// that LogsQL decodes).
func quoteLogsQL(value string) string {
	var b strings.Builder
	b.Grow(len(value) + 2)
	b.WriteByte('"')
	for _, r := range value {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// exactField renders an exact-match filter on the named LogsQL field
// (field:="value"), which works for stream and non-stream fields alike.
func exactField(field, value string) string {
	return field + ":=" + quoteLogsQL(value)
}

func buildBuildLogsQuery(q BuildLogQuery) string {
	filters := []string{
		exactField("stream", StreamBuildLog),
		exactField("workspace_id", q.WorkspaceID),
		exactField("application_id", q.ApplicationID),
	}
	if q.BuildID != "" {
		filters = append(filters, exactField("build_id", q.BuildID))
	}
	if q.AfterSeq > 0 {
		filters = append(filters, "seq:>"+strconv.FormatInt(q.AfterSeq, 10))
	}
	return strings.Join(filters, " AND ")
}

func buildEventsQuery(q EventQuery) string {
	// Stream placement first: exact filters on stream fields are the cheapest
	// pruning step for VictoriaLogs.
	var streamFilters []string
	if q.Stream != "" {
		streamFilters = append(streamFilters, exactField("stream", q.Stream))
	} else {
		streamFilters = append(streamFilters,
			"("+exactField("stream", StreamBuildEvent)+" OR "+exactField("stream", StreamRuntimeObservation)+")")
	}
	filters := append(streamFilters,
		exactField("workspace_id", q.WorkspaceID),
		exactField("application_id", q.ApplicationID),
	)
	if q.EnvironmentID != "" {
		filters = append(filters, exactField("environment_id", q.EnvironmentID))
	}
	if q.DeploymentID != "" {
		filters = append(filters, exactField("deployment_id", q.DeploymentID))
	}
	if q.DeploymentName != "" {
		filters = append(filters, exactField("deployment_name", q.DeploymentName))
	}
	if q.RefID != "" {
		filters = append(filters, exactField("ref_id", q.RefID))
	}
	return strings.Join(filters, " AND ")
}

func clampLimit(limit int) int {
	if limit <= 0 {
		return DefaultQueryLimit
	}
	if limit > MaxQueryLimit {
		return MaxQueryLimit
	}
	return limit
}

// ---------- VictoriaLogs querying ----------

// QueryBuildLogs implements LogStore.
func (c *Client) QueryBuildLogs(ctx context.Context, q BuildLogQuery) ([]BuildLogEntry, error) {
	if q.WorkspaceID == "" || q.ApplicationID == "" {
		return nil, ErrMissingScope
	}
	limit := clampLimit(q.Limit)
	records, err := c.queryLogs(ctx, buildBuildLogsQuery(q), limit)
	if err != nil {
		return nil, err
	}
	entries := make([]BuildLogEntry, 0, len(records))
	for _, rec := range records {
		if fieldString(rec, "stream") != StreamBuildLog {
			continue
		}
		ts, err := recordTime(rec)
		if err != nil {
			return nil, err
		}
		entries = append(entries, BuildLogEntry{
			WorkspaceID:   fieldString(rec, "workspace_id"),
			ApplicationID: fieldString(rec, "application_id"),
			BuildID:       fieldString(rec, "build_id"),
			AttemptID:     fieldString(rec, "attempt_id"),
			Seq:           fieldInt64(rec, "seq"),
			Content:       fieldString(rec, "_msg"),
			Truncated:     fieldBool(rec, "truncated"),
			Timestamp:     ts,
		})
	}
	sortBuildLogs(entries)
	if len(entries) > limit {
		entries = entries[:limit]
	}
	return entries, nil
}

// QueryEvents implements LogStore.
func (c *Client) QueryEvents(ctx context.Context, q EventQuery) ([]EventEntry, error) {
	if q.WorkspaceID == "" || q.ApplicationID == "" {
		return nil, ErrMissingScope
	}
	if q.Stream != "" && q.Stream != StreamBuildEvent && q.Stream != StreamRuntimeObservation {
		return nil, ErrInvalidStream
	}
	limit := clampLimit(q.Limit)
	records, err := c.queryLogs(ctx, buildEventsQuery(q), limit)
	if err != nil {
		return nil, err
	}
	entries := make([]EventEntry, 0, len(records))
	for _, rec := range records {
		stream := fieldString(rec, "stream")
		if stream != StreamBuildEvent && stream != StreamRuntimeObservation {
			continue
		}
		ts, err := recordTime(rec)
		if err != nil {
			return nil, err
		}
		entries = append(entries, EventEntry{
			Stream:         stream,
			WorkspaceID:    fieldString(rec, "workspace_id"),
			ApplicationID:  fieldString(rec, "application_id"),
			EnvironmentID:  fieldString(rec, "environment_id"),
			DeploymentID:   fieldString(rec, "deployment_id"),
			DeploymentName: fieldString(rec, "deployment_name"),
			RefID:          fieldString(rec, "ref_id"),
			Seq:            fieldInt64(rec, "seq"),
			Kind:           fieldString(rec, "kind"),
			Payload:        fieldPayload(rec),
			Timestamp:      ts,
		})
	}
	sortEvents(entries)
	if len(entries) > limit {
		entries = entries[:limit]
	}
	return entries, nil
}

// queryLogs posts a LogsQL query to the VictoriaLogs HTTP query API and
// returns the decoded NDJSON records. Since/Until are passed as the API's
// global start/end bounds (RFC3339Nano); VictoriaLogs injects the
// corresponding inclusive _time filter itself.
func (c *Client) queryLogs(ctx context.Context, logsQL string, limit int, since ...time.Time) ([]map[string]any, error) {
	if c.logsURL == nil {
		return nil, fmt.Errorf("%w: LogsURL (VictoriaLogs query)", ErrNotConfigured)
	}
	target := resolveURL(c.logsURL, selectLogsPath)
	params := target.Query()
	if len(since) >= 1 && !since[0].IsZero() {
		params.Set("start", since[0].UTC().Format(time.RFC3339Nano))
	}
	if len(since) >= 2 && !since[1].IsZero() {
		params.Set("end", since[1].UTC().Format(time.RFC3339Nano))
	}
	if limit > 0 {
		params.Set("limit", strconv.Itoa(limit))
	}
	target.RawQuery = params.Encode()
	form := url.Values{}
	form.Set("query", logsQL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("victoria: build query request: %w", err)
	}
	req.Header.Set("Content-Type", contentTypeForm)
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newHTTPError("VictoriaLogs query", resp)
	}
	data, err := readCappedBody(resp.Body, maxResponseBodyBytes)
	if err != nil {
		return nil, err
	}
	return parseLogRecords(data)
}

// parseLogRecords decodes VictoriaLogs NDJSON query responses into generic
// field records, preserving integer precision via json.Number.
func parseLogRecords(data []byte) ([]map[string]any, error) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), len(data)+1)
	records := make([]map[string]any, 0, 64)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		record := make(map[string]any, 16)
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		if err := dec.Decode(&record); err != nil {
			return nil, fmt.Errorf("victoria: decode log line: %w", err)
		}
		records = append(records, record)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("victoria: scan log response: %w", err)
	}
	return records, nil
}

func recordTime(rec map[string]any) (time.Time, error) {
	value, ok := rec["_time"]
	if !ok || value == nil {
		return time.Time{}, fmt.Errorf("victoria: log record missing _time field")
	}
	raw, ok := value.(string)
	if !ok {
		return time.Time{}, fmt.Errorf("victoria: log record has non-string _time field %v", value)
	}
	ts, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("victoria: parse log _time %q: %w", raw, err)
	}
	return ts, nil
}

// fieldString coerces a record field to its string form. VictoriaLogs may
// return structured fields as JSON strings, numbers or booleans depending on
// the stored value type.
func fieldString(rec map[string]any, key string) string {
	switch value := rec[key].(type) {
	case string:
		return value
	case json.Number:
		return value.String()
	case bool:
		if value {
			return "true"
		}
		return "false"
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", value)
	}
}

func fieldInt64(rec map[string]any, key string) int64 {
	switch value := rec[key].(type) {
	case json.Number:
		if n, err := value.Int64(); err == nil {
			return n
		}
		if f, err := value.Float64(); err == nil {
			return int64(f)
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
			return n
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
			return int64(f)
		}
	case bool:
		if value {
			return 1
		}
		return 0
	case float64:
		return int64(value)
	case int64:
		return value
	}
	return 0
}

func fieldBool(rec map[string]any, key string) bool {
	switch value := rec[key].(type) {
	case bool:
		return value
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(value))
		return err == nil && b
	case json.Number:
		return value.String() != "0"
	case nil:
		return false
	default:
		return false
	}
}

// fieldPayload decodes the event payload field. It was written as a JSON
// object, so it may come back either as a nested object or as a JSON-encoded
// string; both shapes decode to a map.
func fieldPayload(rec map[string]any) map[string]any {
	switch value := rec["payload"].(type) {
	case map[string]any:
		return value
	case string:
		return decodePayloadString(value)
	case json.Number:
		return decodePayloadString(value.String())
	case nil:
		return nil
	default:
		return nil
	}
}

func decodePayloadString(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil || payload == nil {
		return nil
	}
	return payload
}

// ---------- Log entry sorting ----------

func sortBuildLogs(entries []BuildLogEntry) {
	slices.SortStableFunc(entries, func(a, b BuildLogEntry) int {
		return cmp.Or(
			a.Timestamp.Compare(b.Timestamp),
			cmp.Compare(a.Seq, b.Seq),
			strings.Compare(a.AttemptID, b.AttemptID),
		)
	})
}

func sortEvents(entries []EventEntry) {
	slices.SortStableFunc(entries, func(a, b EventEntry) int {
		return cmp.Or(
			a.Timestamp.Compare(b.Timestamp),
			cmp.Compare(a.Seq, b.Seq),
			strings.Compare(a.RefID, b.RefID),
		)
	})
}

// ---------- VictoriaMetrics ingestion ----------

// quotePromString renders value as a double-quoted PromQL / Prometheus
// exposition string, escaping the characters the format requires.
func quotePromString(value string) string {
	var b strings.Builder
	b.Grow(len(value) + 2)
	b.WriteByte('"')
	for _, r := range value {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func metricLabels(s RuntimeMetricSample) string {
	var b strings.Builder
	b.WriteString("{workspace_id=")
	b.WriteString(quotePromString(s.WorkspaceID))
	b.WriteString(",application_id=")
	b.WriteString(quotePromString(s.ApplicationID))
	if s.EnvironmentID != "" {
		b.WriteString(",environment_id=")
		b.WriteString(quotePromString(s.EnvironmentID))
	}
	if s.DeploymentID != "" {
		b.WriteString(",deployment_id=")
		b.WriteString(quotePromString(s.DeploymentID))
	}
	if s.DeploymentName != "" {
		b.WriteString(",deployment_name=")
		b.WriteString(quotePromString(s.DeploymentName))
	}
	b.WriteString(",release_id=")
	b.WriteString(quotePromString(s.ReleaseID))
	b.WriteString(",generation=")
	b.WriteString(quotePromString(strconv.FormatInt(s.Generation, 10)))
	b.WriteString(",pod_uid=")
	b.WriteString(quotePromString(s.PodUID))
	b.WriteByte('}')
	return b.String()
}

func metricLine(name string, s RuntimeMetricSample, value int64, timestampMillis int64) string {
	return name + metricLabels(s) + " " + strconv.FormatInt(value, 10) + " " + strconv.FormatInt(timestampMillis, 10) + "\n"
}

// nodeMetricLabels renders the fixed cluster-scoped label set shared by all
// seven node series. Every label value is escaped via quotePromString.
func nodeMetricLabels(s NodeMetricSample) string {
	var b strings.Builder
	b.WriteString("{cluster_id=")
	b.WriteString(quotePromString(s.ClusterID))
	b.WriteString(",machine_uid=")
	b.WriteString(quotePromString(s.MachineUID))
	b.WriteString(",machine_name=")
	b.WriteString(quotePromString(s.MachineName))
	b.WriteByte('}')
	return b.String()
}

func nodeMetricLine(name string, s NodeMetricSample, value float64, timestampMillis int64) string {
	return name + nodeMetricLabels(s) + " " + strconv.FormatFloat(value, 'g', -1, 64) + " " + strconv.FormatInt(timestampMillis, 10) + "\n"
}

// WriteNodeMetric implements NodeMetricStore. Each sample is written as seven
// Prometheus text exposition series with an explicit millisecond timestamp, so
// the exact raw sample can be recovered losslessly via the export API.
func (c *Client) WriteNodeMetric(ctx context.Context, samples ...NodeMetricSample) error {
	if len(samples) == 0 {
		return nil
	}
	for _, s := range samples {
		if err := validateNodeMetricSample(s); err != nil {
			return err
		}
	}
	if c.metricsURL == nil {
		return fmt.Errorf("%w: MetricsURL (VictoriaMetrics import)", ErrNotConfigured)
	}
	var body bytes.Buffer
	for _, s := range samples {
		ts := s.SampledAt.UnixMilli()
		body.WriteString(nodeMetricLine(MetricNodeCPUUtilization, s, s.CPUUtilization, ts))
		body.WriteString(nodeMetricLine(MetricNodeMemoryUsedBytes, s, float64(s.MemoryUsedBytes), ts))
		body.WriteString(nodeMetricLine(MetricNodeMemoryCapacityBytes, s, float64(s.MemoryCapacityBytes), ts))
		body.WriteString(nodeMetricLine(MetricNodeDiskUsedBytes, s, float64(s.DiskUsedBytes), ts))
		body.WriteString(nodeMetricLine(MetricNodeDiskCapacityBytes, s, float64(s.DiskCapacityBytes), ts))
		body.WriteString(nodeMetricLine(MetricNodeNetworkRxBytesPerSec, s, float64(s.NetworkRxBytesPerSec), ts))
		body.WriteString(nodeMetricLine(MetricNodeNetworkTxBytesPerSec, s, float64(s.NetworkTxBytesPerSec), ts))
	}
	target := resolveURL(c.metricsURL, importPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body.Bytes()))
	if err != nil {
		return fmt.Errorf("victoria: build import request: %w", err)
	}
	req.Header.Set("Content-Type", contentTypeText)
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer drainAndClose(resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newHTTPError("VictoriaMetrics import", resp)
	}
	return nil
}

// WriteRuntimeMetric implements MetricStore. Each sample is written as three
// Prometheus text exposition series with an explicit millisecond timestamp, so
// the exact raw sample can be recovered losslessly via the export API.
func (c *Client) WriteRuntimeMetric(ctx context.Context, samples ...RuntimeMetricSample) error {
	if len(samples) == 0 {
		return nil
	}
	var body bytes.Buffer
	for _, s := range samples {
		if err := validateEntry(s.WorkspaceID, s.ApplicationID, s.CollectedAt); err != nil {
			return err
		}
	}
	if c.metricsURL == nil {
		return fmt.Errorf("%w: MetricsURL (VictoriaMetrics import)", ErrNotConfigured)
	}
	for _, s := range samples {
		ts := s.CollectedAt.UnixMilli()
		body.WriteString(metricLine(MetricCPUNanoCores, s, s.CPUNanoCores, ts))
		body.WriteString(metricLine(MetricCPUWindowMillis, s, s.CPUWindowMillis, ts))
		body.WriteString(metricLine(MetricMemoryWorkingSetBytes, s, s.MemoryWorkingSetBytes, ts))
		if s.NetworkRxBytesPerSec != nil {
			body.WriteString(metricLine(MetricNetworkRxBytesPerSec, s, *s.NetworkRxBytesPerSec, ts))
		}
		if s.NetworkTxBytesPerSec != nil {
			body.WriteString(metricLine(MetricNetworkTxBytesPerSec, s, *s.NetworkTxBytesPerSec, ts))
		}
		if s.DiskReadBytesPerSec != nil {
			body.WriteString(metricLine(MetricDiskReadBytesPerSec, s, *s.DiskReadBytesPerSec, ts))
		}
		if s.DiskWriteBytesPerSec != nil {
			body.WriteString(metricLine(MetricDiskWriteBytesPerSec, s, *s.DiskWriteBytesPerSec, ts))
		}
	}
	target := resolveURL(c.metricsURL, importPath)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body.Bytes()))
	if err != nil {
		return fmt.Errorf("victoria: build import request: %w", err)
	}
	req.Header.Set("Content-Type", contentTypeText)
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer drainAndClose(resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return newHTTPError("VictoriaMetrics import", resp)
	}
	return nil
}

// ---------- VictoriaMetrics querying ----------

// metricNamesRegex matches the runtime metric series of a sample, including
// optional network and disk I/O rates.
const metricNamesRegex = "^yumme_runtime_(cpu_nano_cores|cpu_window_millis|memory_working_set_bytes|network_rx_bytes_per_sec|network_tx_bytes_per_sec|disk_read_bytes_per_sec|disk_write_bytes_per_sec)$"

// nodeMetricNamesRegex matches the seven cluster node metric series.
const nodeMetricNamesRegex = "^yumme_node_(cpu_utilization|memory_used_bytes|memory_capacity_bytes|disk_used_bytes|disk_capacity_bytes|network_rx_bytes_per_sec|network_tx_bytes_per_sec)$"

func runtimeMetricSelector(q RuntimeMetricQuery) string {
	matchers := []string{
		// The metric-name filter must use the regex matcher: a plain
		// __name__= equality matcher would compare the whole series name
		// against the regex text itself and select nothing.
		"__name__=~" + quotePromString(metricNamesRegex),
		"workspace_id=" + quotePromString(q.WorkspaceID),
		"application_id=" + quotePromString(q.ApplicationID),
	}
	if q.EnvironmentID != "" {
		matchers = append(matchers, "environment_id="+quotePromString(q.EnvironmentID))
	}
	if q.DeploymentID != "" {
		matchers = append(matchers, "deployment_id="+quotePromString(q.DeploymentID))
	}
	if q.DeploymentName != "" {
		matchers = append(matchers, "deployment_name="+quotePromString(q.DeploymentName))
	}
	if q.ReleaseID != "" {
		matchers = append(matchers, "release_id="+quotePromString(q.ReleaseID))
	}
	if q.PodUID != "" {
		matchers = append(matchers, "pod_uid="+quotePromString(q.PodUID))
	}
	return "{" + strings.Join(matchers, ",") + "}"
}

// QueryRuntimeMetrics implements MetricStore. It uses /api/v1/export to fetch
// raw samples without downsampling loss, reconstructs exact sample points by
// grouping the three metric series on (pod_uid, collected_at), sorts them
// ascending by CollectedAt, applies the time window and returns the newest
// limit samples in ascending order (tail semantics, matching MemoryStore and
// deployment.ListRuntimeMetrics).
func (c *Client) QueryRuntimeMetrics(ctx context.Context, q RuntimeMetricQuery) ([]RuntimeMetricSample, error) {
	if q.WorkspaceID == "" || q.ApplicationID == "" {
		return nil, ErrMissingScope
	}
	if c.metricsURL == nil {
		return nil, fmt.Errorf("%w: MetricsURL (VictoriaMetrics export)", ErrNotConfigured)
	}
	target := resolveURL(c.metricsURL, exportPath)
	params := target.Query()
	params.Set("match[]", runtimeMetricSelector(q))
	if !q.Since.IsZero() {
		params.Set("start", strconv.FormatInt(q.Since.Unix(), 10))
	}
	if !q.Until.IsZero() {
		params.Set("end", strconv.FormatInt(q.Until.Unix(), 10))
	}
	target.RawQuery = params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("victoria: build export request: %w", err)
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newHTTPError("VictoriaMetrics export", resp)
	}
	data, err := readCappedBody(resp.Body, maxResponseBodyBytes)
	if err != nil {
		return nil, err
	}
	samples, err := parseMetricExport(data)
	if err != nil {
		return nil, err
	}
	// The export window bounds are seconds-granular; refine to the exact
	// inclusive [Since, Until] window over millisecond timestamps.
	filtered := samples[:0]
	for _, s := range samples {
		if !q.Since.IsZero() && s.CollectedAt.Before(q.Since) {
			continue
		}
		if !q.Until.IsZero() && s.CollectedAt.After(q.Until) {
			continue
		}
		filtered = append(filtered, s)
	}
	sortMetrics(filtered)
	limit := clampLimit(q.Limit)
	if len(filtered) > limit {
		// Keep the newest limit samples; the ascending order is preserved.
		filtered = filtered[len(filtered)-limit:]
	}
	return filtered, nil
}

type sampleKey struct {
	environmentID                string
	deploymentID, deploymentName string
	podUID                       string
	collectedMs                  int64
}

type sampleAccum struct {
	sample      RuntimeMetricSample
	collectedMs int64
}

// parseMetricExport decodes VictoriaMetrics JSON-line export responses. Each
// line carries {"metric":{...},"values":[...],"timestamps":[...]} where
// timestamps are milliseconds since the epoch.
func parseMetricExport(data []byte) ([]RuntimeMetricSample, error) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), len(data)+1)
	accums := make(map[sampleKey]*sampleAccum)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var series struct {
			Metric     map[string]any    `json:"metric"`
			Values     []json.RawMessage `json:"values"`
			Timestamps []json.RawMessage `json:"timestamps"`
		}
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		if err := dec.Decode(&series); err != nil {
			return nil, fmt.Errorf("victoria: decode metric export line: %w", err)
		}
		name := fieldString(series.Metric, "__name__")
		switch name {
		case MetricCPUNanoCores, MetricCPUWindowMillis, MetricMemoryWorkingSetBytes,
			MetricNetworkRxBytesPerSec, MetricNetworkTxBytesPerSec,
			MetricDiskReadBytesPerSec, MetricDiskWriteBytesPerSec:
		default:
			continue
		}
		if len(series.Values) != len(series.Timestamps) {
			return nil, fmt.Errorf("victoria: metric export series %s has %d values but %d timestamps", name, len(series.Values), len(series.Timestamps))
		}
		podUID := fieldString(series.Metric, "pod_uid")
		envID := fieldString(series.Metric, "environment_id")
		deploymentID := fieldString(series.Metric, "deployment_id")
		deployName := fieldString(series.Metric, "deployment_name")
		for i := range series.Values {
			value, err := parseExportValue(series.Values[i])
			if err != nil {
				return nil, fmt.Errorf("victoria: metric export series %s: %w", name, err)
			}
			tsMillis, err := parseExportTimestamp(series.Timestamps[i])
			if err != nil {
				return nil, fmt.Errorf("victoria: metric export series %s: %w", name, err)
			}
			key := sampleKey{environmentID: envID, deploymentID: deploymentID, deploymentName: deployName, podUID: podUID, collectedMs: tsMillis}
			acc, ok := accums[key]
			if !ok {
				acc = &sampleAccum{collectedMs: tsMillis}
				acc.sample = RuntimeMetricSample{
					WorkspaceID:    fieldString(series.Metric, "workspace_id"),
					ApplicationID:  fieldString(series.Metric, "application_id"),
					EnvironmentID:  envID,
					DeploymentID:   deploymentID,
					DeploymentName: deployName,
					ReleaseID:      fieldString(series.Metric, "release_id"),
					Generation:     fieldInt64(series.Metric, "generation"),
					PodUID:         podUID,
					CollectedAt:    time.UnixMilli(tsMillis),
				}
				accums[key] = acc
			}
			switch name {
			case MetricCPUNanoCores:
				acc.sample.CPUNanoCores = value
			case MetricCPUWindowMillis:
				acc.sample.CPUWindowMillis = value
			case MetricMemoryWorkingSetBytes:
				acc.sample.MemoryWorkingSetBytes = value
			case MetricNetworkRxBytesPerSec:
				v := value
				acc.sample.NetworkRxBytesPerSec = &v
			case MetricNetworkTxBytesPerSec:
				v := value
				acc.sample.NetworkTxBytesPerSec = &v
			case MetricDiskReadBytesPerSec:
				v := value
				acc.sample.DiskReadBytesPerSec = &v
			case MetricDiskWriteBytesPerSec:
				v := value
				acc.sample.DiskWriteBytesPerSec = &v
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("victoria: scan metric export response: %w", err)
	}
	samples := make([]RuntimeMetricSample, 0, len(accums))
	for _, acc := range accums {
		samples = append(samples, acc.sample)
	}
	return samples, nil
}

// parseExportValue decodes an exported sample value. VictoriaMetrics exports
// Prometheus-format values as strings; numeric values from other export
// flavors are tolerated.
func parseExportValue(raw json.RawMessage) (int64, error) {
	text := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if text == "" || text == "null" {
		return 0, nil
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return n, nil
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0, fmt.Errorf("parse sample value %q: %w", text, err)
	}
	return int64(f), nil
}

// parseExportTimestamp decodes an exported timestamp. VictoriaMetrics export
// uses millisecond timestamps; float seconds from other flavors are
// tolerated.
func parseExportTimestamp(raw json.RawMessage) (int64, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return 0, fmt.Errorf("empty export timestamp")
	}
	text = strings.Trim(text, `"`)
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return n, nil
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0, fmt.Errorf("parse export timestamp %q: %w", text, err)
	}
	// Heuristic: values below 1e11 cannot be plausible millisecond timestamps
	// (before 1973), so treat them as seconds.
	if f < 1e11 {
		f *= 1000
	}
	return int64(f), nil
}

// parseExportFloat decodes an exported sample value preserving fractional
// precision (CPU utilization is a true float, unlike the integer runtime
// series).
func parseExportFloat(raw json.RawMessage) (float64, error) {
	text := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if text == "" || text == "null" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0, fmt.Errorf("parse sample value %q: %w", text, err)
	}
	return f, nil
}

// ---------- VictoriaMetrics node metric querying ----------

// nodeMetricSelector builds the match[] selector for the seven node series
// scoped to one cluster, with an optional exact machine_name filter. Every
// label value is escaped via quotePromString so query strings can never
// inject PromQL syntax.
func nodeMetricSelector(q NodeMetricQuery) string {
	matchers := []string{
		// The metric-name filter must use the regex matcher: a plain
		// __name__= equality matcher would compare the whole series name
		// against the regex text itself and select nothing.
		"__name__=~" + quotePromString(nodeMetricNamesRegex),
		"cluster_id=" + quotePromString(q.ClusterID),
	}
	if q.MachineName != "" {
		matchers = append(matchers, "machine_name="+quotePromString(q.MachineName))
	}
	return "{" + strings.Join(matchers, ",") + "}"
}

// QueryNodeMetrics implements NodeMetricStore. It uses /api/v1/export to fetch
// raw samples without downsampling loss, merges the seven series per
// (cluster_id, machine_uid, machine_name, timestampMs), refines the seconds-
// granular export window to the exact inclusive [Since, Until] range, sorts
// ascending by (SampledAt, MachineName, MachineUID) and returns the newest
// limit samples in ascending order (tail semantics, matching MemoryStore).
func (c *Client) QueryNodeMetrics(ctx context.Context, q NodeMetricQuery) ([]NodeMetricSample, error) {
	if q.ClusterID == "" {
		return nil, ErrMissingClusterScope
	}
	if c.metricsURL == nil {
		return nil, fmt.Errorf("%w: MetricsURL (VictoriaMetrics export)", ErrNotConfigured)
	}
	target := resolveURL(c.metricsURL, exportPath)
	params := target.Query()
	params.Set("match[]", nodeMetricSelector(q))
	if !q.Since.IsZero() {
		params.Set("start", strconv.FormatInt(q.Since.Unix(), 10))
	}
	if !q.Until.IsZero() {
		// The export window bound is seconds-granular; a sub-second Until would
		// clip samples inside (floor(Until), Until] before the exact inclusive
		// millisecond filter below runs. Extend end by one second in that case;
		// the exact filter re-applies the true bound.
		end := q.Until.Unix()
		if q.Until.Nanosecond() > 0 {
			end++
		}
		params.Set("end", strconv.FormatInt(end, 10))
	}
	target.RawQuery = params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("victoria: build export request: %w", err)
	}
	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newHTTPError("VictoriaMetrics export", resp)
	}
	data, err := readCappedBody(resp.Body, maxResponseBodyBytes)
	if err != nil {
		return nil, err
	}
	samples, err := parseNodeMetricExport(data)
	if err != nil {
		return nil, err
	}
	// The export window bounds are seconds-granular; refine to the exact
	// inclusive [Since, Until] window over millisecond timestamps.
	filtered := samples[:0]
	for _, s := range samples {
		if !q.Since.IsZero() && s.SampledAt.Before(q.Since) {
			continue
		}
		if !q.Until.IsZero() && s.SampledAt.After(q.Until) {
			continue
		}
		filtered = append(filtered, s)
	}
	sortNodeMetrics(filtered)
	limit := clampLimit(q.Limit)
	if len(filtered) > limit {
		// Keep the newest limit samples; the ascending order is preserved.
		filtered = filtered[len(filtered)-limit:]
	}
	return filtered, nil
}

type nodeSampleKey struct {
	clusterID, machineUID, machineName string
	sampledMs                          int64
}

type nodeSampleAccum struct {
	sample    NodeMetricSample
	sampledMs int64
}

// parseNodeMetricExport decodes VictoriaMetrics JSON-line export responses
// for the node metric series. Each line carries {"metric":{...},"values":[...],
// "timestamps":[...]} where timestamps are milliseconds since the epoch; the
// seven series of one sample are merged on (cluster_id, machine_uid,
// machine_name, timestampMs).
func parseNodeMetricExport(data []byte) ([]NodeMetricSample, error) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), len(data)+1)
	accums := make(map[nodeSampleKey]*nodeSampleAccum)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var series struct {
			Metric     map[string]any    `json:"metric"`
			Values     []json.RawMessage `json:"values"`
			Timestamps []json.RawMessage `json:"timestamps"`
		}
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.UseNumber()
		if err := dec.Decode(&series); err != nil {
			return nil, fmt.Errorf("victoria: decode metric export line: %w", err)
		}
		name := fieldString(series.Metric, "__name__")
		switch name {
		case MetricNodeCPUUtilization, MetricNodeMemoryUsedBytes, MetricNodeMemoryCapacityBytes,
			MetricNodeDiskUsedBytes, MetricNodeDiskCapacityBytes,
			MetricNodeNetworkRxBytesPerSec, MetricNodeNetworkTxBytesPerSec:
		default:
			continue
		}
		if len(series.Values) != len(series.Timestamps) {
			return nil, fmt.Errorf("victoria: metric export series %s has %d values but %d timestamps", name, len(series.Values), len(series.Timestamps))
		}
		clusterID := fieldString(series.Metric, "cluster_id")
		machineUID := fieldString(series.Metric, "machine_uid")
		machineName := fieldString(series.Metric, "machine_name")
		for i := range series.Values {
			tsMillis, err := parseExportTimestamp(series.Timestamps[i])
			if err != nil {
				return nil, fmt.Errorf("victoria: metric export series %s: %w", name, err)
			}
			key := nodeSampleKey{clusterID: clusterID, machineUID: machineUID, machineName: machineName, sampledMs: tsMillis}
			acc, ok := accums[key]
			if !ok {
				acc = &nodeSampleAccum{sampledMs: tsMillis}
				acc.sample = NodeMetricSample{
					ClusterID:   clusterID,
					MachineUID:  machineUID,
					MachineName: machineName,
					SampledAt:   time.UnixMilli(tsMillis),
				}
				accums[key] = acc
			}
			switch name {
			case MetricNodeCPUUtilization:
				value, err := parseExportFloat(series.Values[i])
				if err != nil {
					return nil, fmt.Errorf("victoria: metric export series %s: %w", name, err)
				}
				acc.sample.CPUUtilization = value
			default:
				value, err := parseExportValue(series.Values[i])
				if err != nil {
					return nil, fmt.Errorf("victoria: metric export series %s: %w", name, err)
				}
				switch name {
				case MetricNodeMemoryUsedBytes:
					acc.sample.MemoryUsedBytes = value
				case MetricNodeMemoryCapacityBytes:
					acc.sample.MemoryCapacityBytes = value
				case MetricNodeDiskUsedBytes:
					acc.sample.DiskUsedBytes = value
				case MetricNodeDiskCapacityBytes:
					acc.sample.DiskCapacityBytes = value
				case MetricNodeNetworkRxBytesPerSec:
					acc.sample.NetworkRxBytesPerSec = value
				case MetricNodeNetworkTxBytesPerSec:
					acc.sample.NetworkTxBytesPerSec = value
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("victoria: scan metric export response: %w", err)
	}
	samples := make([]NodeMetricSample, 0, len(accums))
	for _, acc := range accums {
		samples = append(samples, acc.sample)
	}
	return samples, nil
}

func sortMetrics(samples []RuntimeMetricSample) {
	slices.SortStableFunc(samples, func(a, b RuntimeMetricSample) int {
		if c := a.CollectedAt.Compare(b.CollectedAt); c != 0 {
			return c
		}
		return strings.Compare(a.PodUID, b.PodUID)
	})
}
