package lokiclient

import "testing"

// A line that is not JSON comes back whole as its message, with the stream's own level when it has one, and its source
// is the pod and container, else the machine, else the CI task.
func TestParseResponse_PlainLines(t *testing.T) {
	body := []byte(`{"status":"success","data":{"result":[
	{"stream":{"host":"pihole","unit":"pihole-FTL.service","detected_level":"warn"},"values":[["1700000000000000000","plain text, not json"]]},
	{"stream":{"pod":"p-1","container":"sidecar"},"values":[["1700000000000000001","{\"level\":\"INFO\",\"msg\":\"json line\"}"]]},
	{"stream":{"job":"forgejo-actions","actions_task":"7"},"values":[["1700000000000000002","ci line"]]}]}}`)
	es, err := parseResponse(body, "", "")
	if err != nil || len(es) != 3 {
		t.Fatalf("%v %v", es, err)
	}
	want := []struct{ msg, level, src string }{
		{"plain text, not json", "warn", "pihole/pihole-FTL.service"},
		{"json line", "INFO", "p-1/sidecar"},
		{"ci line", "", "task 7"},
	}
	for i, w := range want {
		if es[i].Msg != w.msg || es[i].Level != w.level || es[i].PodName != w.src {
			t.Errorf("%d: %+v, want %+v", i, es[i], w)
		}
	}
}
