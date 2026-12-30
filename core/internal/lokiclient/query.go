package lokiclient

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// buildLogQL constructs a LogQL query from the request filters.
func buildLogQL(req QueryRequest) string {
	var parts []string

	// Base selector: namespace + component/app + task. The task filter lives
	// INSIDE the selector, as a stream label — Alloy promotes agent-fleet's
	// agent-fleet.dev/task-id pod label to task_id (infra-bootstrap ADR-0027's
	// pipeline). It was previously a `| task_id=` line filter placed before
	// `| json`, which made it a matcher against a stream label that did not
	// exist, so it silently dropped every line and task-scoped queries always
	// came back empty.
	//
	// A stream label is also the only thing that works for e2e-preview pods:
	// their output is the target app's (vite, code-server, Chromium), not the
	// fleet's JSON, so any `| json`-based filter discards all of it.
	// A read by labels (the voice's) and an off-cluster job both name their streams by exact label matchers.
	labels := req.Labels
	if req.Job != "" {
		labels = map[string]string{"job": req.Job}
		if req.Repo != "" { // the stream's repo label is "owner/name"
			labels["repo"] = req.Repo
		}
		if req.ActionsTask != "" {
			labels["actions_task"] = req.ActionsTask
		}
	}
	if len(labels) > 0 {
		parts = append(parts, Selector(labels))
		if req.Contains != "" {
			parts = append(parts, fmt.Sprintf(`|= %q`, req.Contains))
		}
		return strings.Join(append(parts, levelFilter(req.Level)...), " ")
	}
	selector := buildSelector(req.Namespace, req.Component, req.AppName, req.TaskID)
	parts = append(parts, selector)

	return strings.Join(append(parts, levelFilter(req.Level)...), " ")
}

// Selector is a stream selector of exact matchers. Every value is quoted, so a quote, a brace or a backslash in one
// stays inside its string and cannot change the query; names are checked by ValidLabel before they get here.
func Selector(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		keys[i] = fmt.Sprintf("%s=%q", k, labels[k])
	}
	return "{" + strings.Join(keys, ", ") + "}"
}

var labelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,63}$`)

// ValidLabel is whether s can be a label name in a selector (a value is quoted, a name cannot be).
func ValidLabel(s string) bool { return labelName.MatchString(s) }

// levelFilter is the level filter, nothing when no level is asked. It matches Loki's own detected_level (set for JSON and
// plain lines alike: slog's "INFO", a journal's text, a CI line), whatever the case of the request. There is no `| json`:
// the entries are parsed here, and it is the level filter's old way that dropped every plain line, which has no
// "level" field to extract (checked against the live Loki: `| json` itself keeps plain lines, with an __error__ label).
func levelFilter(level string) []string {
	if level == "" {
		return nil
	}
	return []string{fmt.Sprintf(`| detected_level=~%q`, "(?i)"+regexp.QuoteMeta(level))}
}

// buildSelector constructs the log stream selector part of LogQL.
func buildSelector(namespace, component, appName, taskID string) string {
	if namespace == "" {
		namespace = "agent-fleet"
	}

	// Start with namespace
	selector := fmt.Sprintf(`{namespace=%q`, namespace)

	// task_id is a real stream label (Alloy promotes the pod label), so this
	// narrows at the index rather than after parsing — and works for every
	// component, including e2e pods whose lines are not JSON.
	if taskID != "" {
		selector += fmt.Sprintf(`, task_id=%q`, taskID)
	}

	// Every value below was verified against the live Loki label set. Alloy
	// emits job as "<namespace>/<pod>", and LogQL fully anchors regex label
	// matchers — so the previous `job=~"worker-.*"` could never match
	// "agent-fleet/worker-abc123" and returned zero streams for every worker
	// and sidecar query. Same story for app: core's label is
	// "agent-fleet-core", not "core", and the provisioner carries no app
	// label at all. All four selectors matched nothing.
	switch component {
	case "worker":
		// Worker and sidecar share a pod, so they share a job label; they are
		// separated by `container` downstream, not here.
		selector += `, job=~".*/worker-.*"`
	case "sidecar":
		selector += `, job=~".*/worker-.*"`
	case "core":
		selector += `, app="agent-fleet-core"`
	case "provisioner":
		// No app label on this Deployment — the job label is the only handle.
		selector += `, job=~".*/provisioner-.*"`
	// "e2e" was a component here until docs/adr/0048 §6 deleted the pod it
	// selected. A session's app now logs from the session's own pod, which is
	// the "worker" selector above.
	case "app":
		// Deployed app: use appName for app label
		if appName != "" {
			selector += fmt.Sprintf(`, app=%q`, appName)
		}
	default:
		// No app filter - returns all pods in namespace
	}

	selector += `}`
	return selector
}
