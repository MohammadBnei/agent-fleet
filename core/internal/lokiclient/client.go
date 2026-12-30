package lokiclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Querier is the interface for querying Loki logs.
// Implemented by *Client and can be mocked in tests.
type Querier interface {
	Query(ctx context.Context, req QueryRequest) ([]LogEntry, error)
	// Labels lists the label names (name "") or the values of one label, in the streams the exact labels select
	// (none: all), over [start, end].
	Labels(ctx context.Context, name string, labels map[string]string, start, end time.Time) ([]string, error)
}

// Client queries Loki for log entries via its HTTP API.
type Client struct {
	baseURL    string
	httpClient *http.Client
}

// Ensure Client implements Querier interface.
var _ Querier = (*Client)(nil)

// New creates a Loki client. lokiURL should be the base URL (e.g., http://platform-loki.monitoring.svc.cluster.local:3100).
func New(lokiURL string) *Client {
	return &Client{
		baseURL: lokiURL,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// QueryRequest specifies filters for log queries.
type QueryRequest struct {
	TaskID    string // Optional - filter by task-id label
	Namespace string // "agent-fleet", "default", etc.
	// Job is an off-cluster Loki job label (docs/adr/0090): the selector is job (and ActionsTask) alone, no namespace.
	Job         string
	ActionsTask string
	Repo        string // with Job: the "owner/name" of the stream's repo label
	Contains    string // a line filter (a literal): with Job to find which tasks mention it, with Labels the voice's word
	// Labels are exact stream labels (the voice's read); every value is quoted into the query.
	Labels    map[string]string
	Component string // "worker", "sidecar", "core", "provisioner", "app"
	AppName   string // Optional - for component="app"
	Level     string // "debug", "info", "warn", "error" (empty = all)
	Start     time.Time
	End       time.Time
	Limit     int // Max 1000
}

// LogEntry represents a single log entry returned from Loki.
type LogEntry struct {
	Timestamp time.Time
	Level     string
	Msg       string
	Component string
	PodName   string
	// The voice's read shows the line whole and says where it came from; the entry's Msg is what a fleet component's
	// JSON line says, "" when it has no msg field.
	Line        string
	Source      string // pod/container, host/unit, or task N: where the line came from
	StreamLevel string // the stream's level label, else the level Loki detected
	Namespace   string
	ActionsTask string // the stream's actions_task label (a forgejo-actions job)
	FieldsJSON  string // All other slog fields as JSON
}

// Query executes a LogQL query and returns parsed log entries.
func (c *Client) Query(ctx context.Context, req QueryRequest) ([]LogEntry, error) {
	if c.baseURL == "" {
		return nil, fmt.Errorf("loki not configured (LOKI_URL is empty)")
	}

	// Build LogQL query
	logQL := buildLogQL(req)

	// Build HTTP request
	queryURL := fmt.Sprintf("%s/loki/api/v1/query_range", c.baseURL)
	values := url.Values{}
	values.Set("query", logQL)
	values.Set("start", fmt.Sprintf("%d", req.Start.UnixNano()))
	values.Set("end", fmt.Sprintf("%d", req.End.UnixNano()))

	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	values.Set("limit", fmt.Sprintf("%d", limit))

	httpReq, err := http.NewRequestWithContext(ctx, "GET", queryURL+"?"+values.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("create HTTP request: %w", err)
	}

	// Execute request
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("query Loki: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512)) // an error body is read to say what it says, never whole
		return nil, fmt.Errorf("loki returned status %d: %s", resp.StatusCode, string(body))
	}

	// Parse response
	body, err := readCapped(resp.Body)
	if err != nil {
		return nil, err
	}

	entries, err := parseResponse(body, req.Namespace, req.Component)
	if err != nil {
		return nil, fmt.Errorf("parse Loki response: %w", err)
	}

	return entries, nil
}

// Labels asks Loki which label names (name "") or which values of a label exist, in the streams the exact labels select.
func (c *Client) Labels(ctx context.Context, name string, labels map[string]string, start, end time.Time) ([]string, error) {
	if c.baseURL == "" {
		return nil, fmt.Errorf("loki not configured (LOKI_URL is empty)")
	}
	if name != "" && !ValidLabel(name) {
		return nil, fmt.Errorf("%q is not a label name", name)
	}
	p := "/loki/api/v1/labels"
	if name != "" {
		p = "/loki/api/v1/label/" + url.PathEscape(name) + "/values"
	}
	values := url.Values{}
	values.Set("start", fmt.Sprintf("%d", start.UnixNano()))
	values.Set("end", fmt.Sprintf("%d", end.UnixNano()))
	if len(labels) > 0 {
		values.Set("query", Selector(labels))
	}
	httpReq, err := http.NewRequestWithContext(ctx, "GET", c.baseURL+p+"?"+values.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("create HTTP request: %w", err)
	}
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("query Loki: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := readCapped(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("loki returned status %d: %s", resp.StatusCode, string(body))
	}
	var out struct {
		Status string   `json:"status"`
		Data   []string `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Status != "success" {
		return nil, fmt.Errorf("parse Loki response: %v", err)
	}
	return out.Data, nil
}

// MaxBody bounds what core reads of one Loki answer (as promclient's does): a body over it is refused, never held.
const MaxBody = 3 << 20

// ErrTooLarge is an answer over MaxBody.
var ErrTooLarge = errors.New("the Loki answer is over 3 MiB: lower the limit, shorten the window or name the stream more closely")

func readCapped(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, MaxBody+1))
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}
	if len(body) > MaxBody {
		return nil, ErrTooLarge
	}
	return body, nil
}

// lokiResponse matches Loki's /loki/api/v1/query_range JSON structure.
type lokiResponse struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Stream map[string]string `json:"stream"`
			Values [][]string        `json:"values"` // [[timestamp_ns, log_line], ...]
		} `json:"result"`
	} `json:"data"`
}

// parseResponse extracts LogEntry structs from Loki's JSON response.
func parseResponse(body []byte, namespace, component string) ([]LogEntry, error) {
	var resp lokiResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("unmarshal JSON: %w", err)
	}

	if resp.Status != "success" {
		return nil, fmt.Errorf("loki returned status: %s", resp.Status)
	}

	var entries []LogEntry
	for _, result := range resp.Data.Result {
		// Extract labels from stream
		podName := result.Stream["kubernetes_pod_name"]
		if podName == "" {
			podName = result.Stream["pod"]
		}
		source := podName
		switch {
		case podName != "" && result.Stream["container"] != "":
			source += "/" + result.Stream["container"]
		case podName != "":
		case result.Stream["host"] != "":
			source = result.Stream["host"]
			if u := result.Stream["unit"]; u != "" {
				source += "/" + u
			}
		case result.Stream["actions_task"] != "":
			source = "task " + result.Stream["actions_task"]
		}
		streamLevel := result.Stream["level"]
		if streamLevel == "" {
			streamLevel = result.Stream["detected_level"]
		}

		for _, value := range result.Values {
			if len(value) != 2 {
				continue
			}

			// Parse timestamp (nanoseconds)
			tsNano := value[0]
			ts, err := parseTimestampNano(tsNano)
			if err != nil {
				continue
			}

			// Parse log line as JSON
			logLine := value[1]
			level, msg, fieldsJSON := parseLogLine(logLine)

			entries = append(entries, LogEntry{
				Timestamp:   ts,
				Level:       level,
				Msg:         msg,
				Component:   component,
				PodName:     podName,
				Line:        logLine,
				Source:      source,
				StreamLevel: streamLevel,
				Namespace:   namespace,
				ActionsTask: result.Stream["actions_task"],
				FieldsJSON:  fieldsJSON,
			})
		}
	}

	return entries, nil
}

// parseTimestampNano converts Loki's nanosecond timestamp string to time.Time.
func parseTimestampNano(tsNano string) (time.Time, error) {
	var nanos int64
	if _, err := fmt.Sscanf(tsNano, "%d", &nanos); err != nil {
		return time.Time{}, err
	}
	return time.Unix(0, nanos), nil
}
