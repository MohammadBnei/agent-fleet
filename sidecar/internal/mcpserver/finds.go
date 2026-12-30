package mcpserver

import (
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// What a found record says besides its state and its address: the few facts a true sentence needs, taken from the very
// answer the call got (docs/adr/0091 amendment 2026-12-25). Never a body or a comment of an issue; a person-written field
// the fleet withholds stays withheld, because the answer already holds the marker and it is copied as it stands; every
// string is cleaned of hidden characters and capped; the lists are short. A log is the exception to short: the owner
// reads raw logs to operate, so a view_logs find carries the lines its answer rests on, raw, bounded for size alone,
// and what is needed to open the whole log again.
const (
	maxFactText  = 80    // runes of a title, name or login
	maxFactItems = 5     // entries of a list
	maxLogLines  = 200   // rows of a log find: the newest ones, and "more" says how many were left out
	maxLogBytes  = 20000 // bytes of those rows together
	// withheld is provisioner/internal/forge Withheld, the marker the forge tools put where an untrusted author's prose was.
	withheld = "[withheld: author untrusted]"
)

// clean drops hidden characters and caps the text. The withheld marker passes whole.
func clean(s string) string {
	if s == withheld {
		return s
	}
	s = strings.Map(func(r rune) rune {
		if _, bad := hiddenChar(string(r)); bad || r == '\n' || r == '\t' {
			return -1
		}
		return r
	}, s)
	if utf8.RuneCountInString(s) > maxFactText {
		s = string([]rune(s)[:maxFactText])
	}
	return strings.TrimSpace(s)
}

// fact keeps the non-empty fields of m after cleaning them.
func fact(m map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		switch x := v.(type) {
		case string:
			if c := clean(x); c != "" {
				out[k] = c
			}
		case float64:
			out[k] = int64(x)
		}
	}
	return out
}

func text(m map[string]any, k string) string { s, _ := m[k].(string); return s }

func list(v any) []any {
	l, _ := v.([]any)
	if len(l) > maxFactItems {
		l = l[:maxFactItems]
	}
	return l
}

// now is the clock of a find; a test sets it.
var now = time.Now

// factsOf is the facts of a found answer, or nil when the answer is not what the tool says it is (a cut or foreign text).
// args are the call's own arguments: a log find names the selector the owner opens the whole log with.
// logBytes is how many bytes of log lines the find may carry: 0 for a record that may hold none.
func factsOf(tool, answer string, args map[string]any, logBytes int) map[string]any {
	if tool == "view_logs" {
		return logFacts(answer, args, logBytes)
	}
	var v any
	if json.Unmarshal([]byte(strings.TrimSpace(answer)), &v) != nil {
		return nil
	}
	m, _ := v.(map[string]any)
	if m == nil {
		return nil
	}
	item := func(x any) map[string]any {
		i, _ := x.(map[string]any)
		return fact(map[string]any{"number": i["number"], "title": text(i, "title"), "author": text(i, "author"), "state": text(i, "state"),
			"created": text(i, "created"), "updated": text(i, "updated")})
	}
	switch tool {
	case "forge_read": // an item: number, title, author, state. No body, no comment. The forge gives no date.
		return item(m)
	case "forge_list": // {"items": [...]}
		all, _ := m["items"].([]any)
		var items []any
		for _, x := range list(m["items"]) {
			items = append(items, item(x))
		}
		return map[string]any{"count": len(all), "items": items}
	case "forge_ci": // {"runs": [...], "statuses": [...]}
		out := map[string]any{}
		if all, _ := m["runs"].([]any); len(all) > 0 {
			var runs []any
			for _, x := range list(m["runs"]) {
				r, _ := x.(map[string]any)
				runs = append(runs, fact(map[string]any{"id": r["id"], "name": text(r, "workflow"), "title": text(r, "title"), "status": text(r, "status"), "at": text(r, "created")}))
			}
			out["count"], out["runs"] = len(all), runs
		}
		if all, _ := m["statuses"].([]any); len(all) > 0 {
			var sts []any
			for _, x := range list(m["statuses"]) {
				s, _ := x.(map[string]any)
				sts = append(sts, fact(map[string]any{"name": text(s, "context"), "state": text(s, "state")}))
			}
			out["statuses"] = sts
		}
		return out
	case "query_metrics": // Prometheus' data envelope: the first series' name and the time of its (last) sample.
		res, _ := m["data"].(map[string]any)
		if res == nil {
			res = m
		}
		all, _ := res["result"].([]any)
		if len(all) == 0 {
			return nil
		}
		s, _ := all[0].(map[string]any)
		metric, _ := s["metric"].(map[string]any)
		out := map[string]any{"series": len(all), "name": clean(text(metric, "__name__"))}
		sample, _ := s["value"].([]any)
		if vs, _ := s["values"].([]any); len(vs) > 0 {
			sample, _ = vs[len(vs)-1].([]any)
		}
		if len(sample) > 0 {
			if ts, ok := sample[0].(float64); ok {
				out["at"] = time.Unix(int64(ts), 0).UTC().Format(time.RFC3339)
			}
		}
		if len(sample) > 1 { // the last value, as a number: Prometheus writes it as a string
			if s, ok := sample[1].(string); ok {
				if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
					out["value"] = f
				}
			}
		}
		return out
	}
	return nil // the rest: nothing but the address
}

var (
	logRow    = regexp.MustCompile(`^(\d{2}-\d{2} )?\d{2}:\d{2}:\d{2} `)
	cutLine   = regexp.MustCompile(`^\[(\d+ (line\(s\) cut at |older rows left out)|limit of \d+ rows reached)`)
	logHeader = regexp.MustCompile(`^(\d+) entries(?: · .*)?$`)
)

// rawLine drops hidden characters and nothing else: a log line is shown as it is.
func rawLine(s string) string {
	return strings.Map(func(r rune) rune {
		if _, bad := hiddenChar(string(r)); bad {
			return -1
		}
		return r
	}, s)
}

// logFacts reads view_logs' answer ("N entries · pod · date", then one row per entry "15:04:05 level message", a header
// "== CI task 7 ==" before each CI task's block): how many entries, where, when, and the newest rows the answer rests on,
// oldest first so the newest is last, raw. The rows are bounded for size alone and "more" says how many were left out.
// selector is the call's own arguments, enough to open the whole log again, and at is when it was read.
func logFacts(answer string, args map[string]any, logBytes int) map[string]any {
	var rows []string // rows and task headers, in the order the answer gave them
	entries, cut := 0, false
	out := map[string]any{}
	for _, l := range strings.Split(answer, "\n") {
		l = strings.TrimRight(rawLine(l), " ")
		switch {
		case strings.TrimSpace(l) == "" || l == "No logs found.":
		case strings.HasPrefix(l, "[OUTPUT TRUNCATED"), cutLine.MatchString(l), l == "[more rows left out]":
			cut = true // the tool or core left something out
		case logHeader.MatchString(l):
			parts := strings.Split(l, " · ")
			n, _ := strconv.Atoi(strings.Fields(parts[0])[0])
			entries += n
			for _, p := range parts[1:] {
				if len(p) == 10 && p[4] == '-' {
					out["date"] = clean(p)
				} else {
					out["pod"] = clean(p)
				}
			}
		default: // a row, a task header, a continuation: all part of the answer
			rows = append(rows, l)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	// newest last: a log answered newest first is turned round
	var stamped []string
	for _, r := range rows {
		if logRow.MatchString(r) {
			stamped = append(stamped, r)
		}
	}
	if len(stamped) > 1 && stamped[0][:len(logRow.FindString(stamped[0]))] > stamped[len(stamped)-1][:len(logRow.FindString(stamped[len(stamped)-1]))] {
		slices.Reverse(rows)
	}
	if len(stamped) > 0 { // the span of the whole answer, whatever lines are kept
		out["from"] = strings.TrimSpace(logRow.FindString(firstStamped(rows)))
		out["to"] = strings.TrimSpace(logRow.FindString(lastStamped(rows)))
	}
	keep, size := 0, 0
	for i := len(rows) - 1; i >= 0 && keep < maxLogLines && size+len(rows[i]) <= min(maxLogBytes, logBytes); i-- {
		size += len(rows[i])
		keep++
	}
	more := len(rows) - keep
	if keep > 0 {
		out["lines"] = rows[more:]
	}
	out["entries"] = entries
	if more > 0 {
		out["more"] = more
	}
	if cut {
		out["cut"] = true // the tool itself cut the answer: it had more than it returns
	}
	sel := map[string]any{}
	for _, k := range []string{"component", "app_name", "namespace", "level", "duration", "start_time", "end_time", "job", "actions_task", "contains", "list"} {
		if s, _ := args[k].(string); s != "" {
			sel[k] = clean(s)
		}
	}
	if l, _ := args["labels"].(map[string]any); len(l) > 0 {
		labels := map[string]any{}
		for k, v := range l {
			if s, _ := v.(string); s != "" {
				labels[clean(k)] = clean(s)
			}
		}
		sel["labels"] = labels
	}
	out["selector"], out["at"] = sel, now().UTC().Format(time.RFC3339)
	return out
}

func firstStamped(rows []string) string {
	for _, r := range rows {
		if logRow.MatchString(r) {
			return r
		}
	}
	return ""
}

func lastStamped(rows []string) string {
	for i := len(rows) - 1; i >= 0; i-- {
		if logRow.MatchString(rows[i]) {
			return rows[i]
		}
	}
	return ""
}
