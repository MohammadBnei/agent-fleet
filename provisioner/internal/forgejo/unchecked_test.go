package forgejo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MohammadBnei/agent-fleet/provisioner/internal/forge"
)

func st(runIdx int, job, context, desc string) runStatus {
	return runStatus{Context: context, Status: "success", Description: desc,
		TargetURL: "/MohammadBnei/notes/actions/runs/" + string(rune('0'+runIdx)) + "/jobs/" + job}
}

func TestCheckedNothing(t *testing.T) {
	fresh := st(3, "0", "main / fresh (push)", "Successful in 1s")
	cases := []struct {
		name          string
		in            []runStatus
		nothing, know bool
	}{
		{"fresh, skipped and 0s to 4s", []runStatus{fresh, st(3, "1", "main / web (push)", "Has been skipped"), st(3, "2", "main / go (push)", "Successful in 0s"), st(3, "3", "main / app (push)", "Successful in 4s")}, true, true},
		{"fresh alone", []runStatus{fresh}, true, true},
		{"another job took five seconds", []runStatus{fresh, st(3, "1", "main / web (push)", "Successful in 5s")}, false, true},
		{"another job took minutes", []runStatus{fresh, st(3, "1", "main / web (push)", "Successful in 1m2s")}, false, true},
		{"no fresh job: a real run that is fast", []runStatus{st(3, "1", "ci / lint (push)", "Successful in 2s")}, false, true},
		{"a job that failed", []runStatus{fresh, st(3, "1", "main / web (push)", "Failing after 2s")}, false, true},
		{"statuses of another run do not count", []runStatus{fresh, st(4, "1", "main / web (push)", "Successful in 90s")}, true, true},
		{"no status names the run", []runStatus{st(4, "1", "main / web (push)", "Successful in 90s")}, false, false},
	}
	for _, c := range cases {
		n, k := checkedNothing(c.in, "MohammadBnei", "notes", 3)
		if n != c.nothing || k != c.know {
			t.Errorf("%s: got nothing=%v known=%v", c.name, n, k)
		}
	}
}

// A successful run says what it did through ReadCI: its word is replaced only when it checked nothing, or when that
// cannot be read. A failed run keeps its own word and costs no extra request.
func TestCI_SuccessOfARunThatCheckedNothingIsNotSuccess(t *testing.T) {
	c, _ := setup(t)
	runs := []any{
		fixture(t, "run.json", map[string]any{"id": 1, "index_in_repo": 3, "status": "success", "commit_sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "event": "push", "trigger_event": "push", "prettyref": "main"}),
		fixture(t, "run.json", map[string]any{"id": 2, "index_in_repo": 4, "status": "success", "commit_sha": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "event": "push", "trigger_event": "push", "prettyref": "main"}),
		fixture(t, "run.json", map[string]any{"id": 3, "index_in_repo": 5, "status": "success", "commit_sha": "cccccccccccccccccccccccccccccccccccccccc", "event": "push", "trigger_event": "push", "prettyref": "main"}),
		fixture(t, "run.json", map[string]any{"id": 4, "index_in_repo": 6, "status": "failure", "commit_sha": "dddddddddddddddddddddddddddddddddddddddd", "event": "push", "trigger_event": "push", "prettyref": "main"}),
	}
	var statusReads []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, _ := strings.CutPrefix(r.URL.EscapedPath(), "/api/v1")
		var out any
		switch {
		case path == "/user/repos":
			out = []map[string]any{repoJSON("MohammadBnei/notes", false)}
			if r.URL.Query().Get("page") != "1" {
				out = []any{}
			}
		case path == "/repos/MohammadBnei/notes/actions/runs":
			out = map[string]any{"total_count": len(runs), "workflow_runs": runs}
		case strings.HasSuffix(path, "/statuses"):
			statusReads = append(statusReads, path)
			sha := strings.Split(path, "/")[5]
			switch sha[0] {
			case 'a': // fresh and nothing else
				out = []runStatus{st(3, "0", "main / fresh (push)", "Successful in 1s"), st(3, "1", "main / web (push)", "Has been skipped")}
			case 'b': // a real run
				out = []runStatus{st(4, "0", "main / fresh (push)", "Successful in 1s"), st(4, "1", "main / web (push)", "Successful in 2m0s")}
			default: // unreadable
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
		default:
			http.Error(w, "no route", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	c.URL = srv.URL
	res, err := c.ReadCI(context.Background(), "MohammadBnei", "notes", forge.CIQuery{Kind: "runs"})
	if err != nil {
		t.Fatal(err)
	}
	got := byID(res.Runs)
	want := map[int64]string{1: StatusNotChecked, 2: "success", 3: StatusNotKnown, 4: "failure"}
	for id, w := range want {
		if got[id].Status != w {
			t.Errorf("run %d: status %q, want %q", id, got[id].Status, w)
		}
	}
	if len(statusReads) != 3 {
		t.Errorf("statuses read for the three successful runs only: %v", statusReads)
	}
}
