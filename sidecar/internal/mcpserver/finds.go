package mcpserver

import (
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"
)

// What a found record says besides its state and its address: the few facts a true sentence needs, taken from the very
// answer the call got (docs/adr/0091 amendment 2026-12-25). Never a log line (a log can hold a secret), never a body or
// a comment; a person-written field the fleet withholds stays withheld, because the answer already holds the marker and
// it is copied as it stands; every string is cleaned of hidden characters and capped; the lists are short.
const (
	maxFactText  = 80 // runes of a title, name or login
	maxFactItems = 5  // entries of a list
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

// factsOf is the facts of a found answer, or nil when the answer is not what the tool says it is (a cut or foreign text).
func factsOf(tool, answer string) map[string]any {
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
		return fact(map[string]any{"number": i["number"], "title": text(i, "title"), "author": text(i, "author"), "state": text(i, "state")})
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
		return out
	}
	return nil // view_logs and the rest: nothing but the address
}
