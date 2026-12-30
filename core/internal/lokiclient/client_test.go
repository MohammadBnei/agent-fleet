package lokiclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A line that is not JSON comes back whole, with the stream's own level when it has one; its source is the pod and
// container, else the machine, else the CI task. PodName stays what it was (the pod alone): a fleet component's read is
// grouped and headed by it.
func TestParseResponse_PlainLines(t *testing.T) {
	body := []byte(`{"status":"success","data":{"result":[
	{"stream":{"host":"pihole","unit":"pihole-FTL.service","detected_level":"warn"},"values":[["1700000000000000000","plain text, not json"]]},
	{"stream":{"pod":"p-1","container":"sidecar"},"values":[["1700000000000000001","{\"level\":\"INFO\",\"event\":\"no msg field\"}"]]},
	{"stream":{"job":"forgejo-actions","actions_task":"7"},"values":[["1700000000000000002","ci line"]]}]}}`)
	es, err := parseResponse(body, "", "")
	if err != nil || len(es) != 3 {
		t.Fatalf("%v %v", es, err)
	}
	want := []struct{ line, level, src, pod string }{
		{"plain text, not json", "warn", "pihole/pihole-FTL.service", ""},
		{`{"level":"INFO","event":"no msg field"}`, "warn", "p-1/sidecar", "p-1"},
		{"ci line", "", "task 7", ""},
	}
	want[1].level = "" // the JSON level is the entry's Level; the stream has no label
	for i, w := range want {
		if es[i].Line != w.line || es[i].StreamLevel != w.level || es[i].Source != w.src || es[i].PodName != w.pod {
			t.Errorf("%d: %+v, want %+v", i, es[i], w)
		}
	}
	if es[1].Level != "INFO" || es[1].Msg != "" {
		t.Errorf("a JSON line with no msg: %+v", es[1])
	}
}

// What core reads of one Loki answer is bounded: a body over MaxBody is refused, for a query and for a list of labels.
func TestLokiAnswerIsBounded(t *testing.T) {
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":["` + strings.Repeat("x", MaxBody) + `"]}`))
	}))
	defer big.Close()
	c := New(big.URL)
	if _, err := c.Query(context.Background(), QueryRequest{Labels: map[string]string{"a": "b"}, Start: time.Now().Add(-time.Hour), End: time.Now()}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("query: %v", err)
	}
	if _, err := c.Labels(context.Background(), "a", nil, time.Now().Add(-time.Hour), time.Now()); !errors.Is(err, ErrTooLarge) {
		t.Errorf("labels: %v", err)
	}
}

// The body of a failing answer is bounded too.
func TestLokiErrorBodyIsBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(strings.Repeat("e", MaxBody*2)))
	}))
	defer srv.Close()
	_, err := New(srv.URL).Query(context.Background(), QueryRequest{Labels: map[string]string{"a": "b"}, Start: time.Now().Add(-time.Hour), End: time.Now()})
	if err == nil || len(err.Error()) > 1024 {
		t.Errorf("the error carries the whole body: %d bytes", len(fmt.Sprint(err)))
	}
}
