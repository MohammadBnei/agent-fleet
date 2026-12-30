package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// A picture as the CLI sends one, and the three model ids these tests name: one
// measured as seeing, one measured as blind, and one nobody measured.
const testImage = `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgoAAAANSUhEUg=="}}`

const (
	seeingModel  = "deepseek-v4-1-flash"
	blindModel   = "zai-org-glm-5"
	unknownModel = "nobody-measured-this"
)

func text(s string) string { return `{"type":"text","text":"` + s + `"}` }

func toolResult(id, inner string) string {
	return `{"type":"tool_result","tool_use_id":"` + id + `","content":[` + inner + `]}`
}

func userMsg(blocks ...string) string {
	return `{"role":"user","content":[` + strings.Join(blocks, ",") + `]}`
}

func bodyOf(model string, msgs ...string) string {
	return `{"model":"` + model + `","messages":[` + strings.Join(msgs, ",") + `]}`
}

func messages(t *testing.T, body []byte) []json.RawMessage {
	t.Helper()
	var top struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("body is not JSON: %v %s", err, body)
	}
	return top.Messages
}

func parts(t *testing.T, body []byte, i int) []json.RawMessage {
	t.Helper()
	msgs := messages(t, body)
	if i >= len(msgs) {
		t.Fatalf("message %d of %d: %s", i, len(msgs), body)
	}
	return innerBlocks(t, msgs[i])
}

func innerBlocks(t *testing.T, blk json.RawMessage) []json.RawMessage {
	t.Helper()
	var m struct {
		Content []json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(blk, &m); err != nil {
		t.Fatalf("block has no content array: %v %s", err, blk)
	}
	return m.Content
}

func kind(t *testing.T, blk json.RawMessage) string {
	t.Helper()
	var m struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(blk, &m); err != nil {
		t.Fatalf("block is not JSON: %v %s", err, blk)
	}
	return m.Type
}

func textOf(t *testing.T, blk json.RawMessage) string {
	t.Helper()
	var m struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(blk, &m); err != nil {
		t.Fatalf("block has no text: %v %s", err, blk)
	}
	return m.Text
}

// A picture inside a tool_result moves to the end of the turn, and its place in
// the tool_result says where it went.
func TestMovesThePictureOutOfTheToolResult(t *testing.T) {
	in := bodyOf(seeingModel, userMsg(toolResult("toolu_1", text("shot")+","+testImage)))
	got := movePictures([]byte(in))
	if bytes.Equal(got, []byte(in)) {
		t.Fatal("nothing moved")
	}
	blocks := parts(t, got, 0)
	if len(blocks) != 3 {
		t.Fatalf("%d blocks: %s", len(blocks), got)
	}
	if k := []string{kind(t, blocks[0]), kind(t, blocks[1]), kind(t, blocks[2])}; k[0] != "tool_result" || k[1] != "text" || k[2] != "image" {
		t.Fatalf("order %v: %s", k, got)
	}
	inner := innerBlocks(t, blocks[0])
	if len(inner) != 2 || kind(t, inner[0]) != "text" || textOf(t, inner[0]) != "shot" {
		t.Fatalf("tool_result content: %s", blocks[0])
	}
	if got, want := textOf(t, inner[1]), "[picture 1 of this turn: shown below, after the tool results]"; got != want {
		t.Errorf("place taken by %q, want %q", got, want)
	}
	if got, want := textOf(t, blocks[1]), "[picture 1, returned by tool call toolu_1]"; got != want {
		t.Errorf("tail text %q, want %q", got, want)
	}
	if string(blocks[2]) != testImage {
		t.Errorf("the picture changed: %s", blocks[2])
	}
}

// Both pictures come after every tool_result of the message, numbered in order,
// each naming its own tool call.
func TestBothPicturesComeAfterEveryToolResult(t *testing.T) {
	in := bodyOf(seeingModel, userMsg(toolResult("toolu_1", testImage), toolResult("toolu_2", testImage), text("after")))
	blocks := parts(t, movePictures([]byte(in)), 0)
	var kinds []string
	for _, b := range blocks {
		kinds = append(kinds, kind(t, b))
	}
	want := []string{"tool_result", "tool_result", "text", "text", "image", "text", "image"}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("blocks %v", kinds)
	}
	if got, want := textOf(t, blocks[3]), "[picture 1, returned by tool call toolu_1]"; got != want {
		t.Errorf("first tail %q, want %q", got, want)
	}
	if got, want := textOf(t, blocks[5]), "[picture 2, returned by tool call toolu_2]"; got != want {
		t.Errorf("second tail %q, want %q", got, want)
	}
	if string(blocks[4]) != testImage || string(blocks[6]) != testImage {
		t.Errorf("pictures changed: %s", blocks)
	}
}

// Two user messages in a row: the picture goes to the end of the second, the
// last of the run that holds a tool_result.
func TestPictureGoesToTheEndOfTheRun(t *testing.T) {
	in := bodyOf(seeingModel, userMsg(toolResult("toolu_1", testImage)), userMsg(toolResult("toolu_2", text("ok"))))
	got := movePictures([]byte(in))
	first := parts(t, got, 0)
	if len(first) != 1 || kind(t, first[0]) != "tool_result" {
		t.Fatalf("first message gained blocks: %s", got)
	}
	second := parts(t, got, 1)
	if len(second) != 3 || kind(t, second[1]) != "text" || kind(t, second[2]) != "image" {
		t.Fatalf("second message: %s", got)
	}
	if got, want := textOf(t, second[1]), "[picture 1, returned by tool call toolu_1]"; got != want {
		t.Errorf("tail %q, want %q", got, want)
	}
}

// The prompt cache reads the same bytes twice, and a turn appended later must
// not change a message that came before it.
func TestSameHistoryGivesTheSameBytes(t *testing.T) {
	run := []string{userMsg(toolResult("toolu_1", testImage)), userMsg(toolResult("toolu_2", text("ok")))}
	first := movePictures([]byte(bodyOf(seeingModel, run...)))
	if !bytes.Equal(first, movePictures([]byte(bodyOf(seeingModel, run...)))) {
		t.Fatal("the same body gave two answers")
	}
	for _, added := range []string{userMsg(text("hi")), `{"role":"user","content":"hi"}`} {
		grown := movePictures([]byte(bodyOf(seeingModel, append(append([]string{}, run...), added)...)))
		a, b := messages(t, first), messages(t, grown)
		if len(b) != len(a)+1 {
			t.Fatalf("grown to %d messages from %d: %s", len(b), len(a), grown)
		}
		for i := range a {
			if !bytes.Equal(a[i], b[i]) {
				t.Errorf("message %d changed: %s -> %s", i, a[i], b[i])
			}
		}
	}
}

// A model that cannot be given a picture is told so where the picture stood,
// and nothing is added for it.
func TestBlindAndUnknownModelsAreToldSo(t *testing.T) {
	for _, model := range []string{blindModel, unknownModel} {
		in := bodyOf(model, userMsg(toolResult("toolu_1", testImage)))
		got := movePictures([]byte(in))
		if bytes.Contains(got, []byte(`"type":"image"`)) {
			t.Errorf("%s: a picture is still there: %s", model, got)
		}
		blocks := parts(t, got, 0)
		if len(blocks) != 1 {
			t.Fatalf("%s: %d blocks: %s", model, len(blocks), got)
		}
		inner := innerBlocks(t, blocks[0])
		if len(inner) != 1 || textOf(t, inner[0]) != hiddenText {
			t.Errorf("%s: place taken by %s", model, got)
		}
	}
}

// Everything this step has nothing to do with goes on byte for byte.
func TestUnchangedByteForByte(t *testing.T) {
	for _, tc := range []struct{ name, in string }{
		{"no picture", bodyOf(seeingModel, userMsg(text("hello"), toolResult("t", text("ok"))))},
		{"picture directly in a user message", bodyOf(seeingModel, userMsg(testImage), userMsg(toolResult("t", text("ok"))))},
		{"tool_result with a string content", bodyOf(seeingModel, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"shot"}]}`)},
		{"the word image in a text", bodyOf(seeingModel, userMsg(toolResult("t", text("image"))))},
		{"broken JSON", `{"model":"deepseek-v4-1-flash","messages":[{"role":"user"`},
		{"no messages", `{"model":"deepseek-v4-1-flash"}`},
		{"empty", ""},
	} {
		if got := movePictures([]byte(tc.in)); !bytes.Equal(got, []byte(tc.in)) {
			t.Errorf("%s: rewritten to %s", tc.name, got)
		}
	}
}

// A body that IS rewritten keeps every value: only the objects on the path are
// decoded, and nothing is escaped on the way out.
func TestValuesSurviveARewrite(t *testing.T) {
	in := `{"model":"deepseek-v4-1-flash","messages":[` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"z":9007199254740993,"a":"<b>&"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[` + testImage + `]}]}]}`
	got := movePictures([]byte(in))
	if bytes.Equal(got, []byte(in)) {
		t.Fatal("nothing was rewritten")
	}
	for _, want := range []string{`"input":{"z":9007199254740993,"a":"<b>&"}`, `"source":{"type":"base64"`} {
		if !bytes.Contains(got, []byte(want)) {
			t.Errorf("lost %s in %s", want, got)
		}
	}
}

// A gateway that refuses the picture gets the same turn once more without it,
// and the client sees that answer.
func TestRefusedPicturesAreRetriedOnce(t *testing.T) {
	in := bodyOf(seeingModel, userMsg(toolResult("toolu_1", testImage)))
	for _, refuse := range []int{400, 413, 422, 502} {
		var mu sync.Mutex
		var got [][]byte
		h, _ := setup(t, "k", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			got = append(got, b)
			mu.Unlock()
			if bytes.Contains(b, []byte(`"type":"image"`)) {
				w.WriteHeader(refuse)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"no"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"msg_1"}`))
		}))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(in)))
		mu.Lock()
		first, second := string(got[0]), ""
		if len(got) > 1 {
			second = string(got[1])
		}
		calls := len(got)
		mu.Unlock()
		if w.Code != 200 || !strings.Contains(w.Body.String(), "msg_1") {
			t.Errorf("refused %d: client got %d %s", refuse, w.Code, w.Body)
		}
		if calls != 2 {
			t.Fatalf("refused %d: %d upstream calls", refuse, calls)
		}
		if !bytes.Contains([]byte(first), []byte(`"type":"image"`)) {
			t.Errorf("refused %d: first body had no picture: %s", refuse, first)
		}
		if bytes.Contains([]byte(second), []byte(`"type":"image"`)) || !strings.Contains(second, "picture not shown") {
			t.Errorf("refused %d: second body: %s", refuse, second)
		}
	}
	// Any other status is not a refusal of the picture: one call, passed on.
	var mu sync.Mutex
	var calls int
	h, _ := setup(t, "k", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(429)
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(in)))
	mu.Lock()
	defer mu.Unlock()
	if w.Code != 429 || calls != 1 {
		t.Errorf("429: code %d, %d calls", w.Code, calls)
	}
}

// A body over the limit, or of unknown length, is streamed through unread.
func TestBigBodyStreamsThrough(t *testing.T) {
	big := bodyOf(seeingModel, userMsg(toolResult("toolu_1", testImage+","+text(strings.Repeat("a", maxRewrite)))))
	if len(big) <= maxRewrite {
		t.Fatalf("fixture is %d bytes", len(big))
	}
	for _, tc := range []struct {
		name string
		size int64
	}{{"over the limit", 0}, {"unknown length", -1}} {
		var mu sync.Mutex
		var got []byte
		h, _ := setup(t, "k", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			got = b
			mu.Unlock()
		}))
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(big))
		if tc.size < 0 {
			r.ContentLength = -1
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
		mu.Lock()
		same := string(got) == big
		mu.Unlock()
		if !same {
			t.Errorf("%s: body changed", tc.name)
		}
	}
}

// Through the handler: the upstream gets the rewritten body and its length, and
// a compressed body it never reads.
func TestNewRewritesTheBodyItSends(t *testing.T) {
	var mu sync.Mutex
	var gotLen int64
	var gotHdr string
	var gotBody []byte
	h, _ := setup(t, "k", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotLen, gotHdr, gotBody = r.ContentLength, r.Header.Get("Content-Length"), b
		mu.Unlock()
	}))
	in := bodyOf(seeingModel, userMsg(toolResult("toolu_1", testImage)))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/messages", strings.NewReader(in)))
	mu.Lock()
	body, n, hdr := gotBody, gotLen, gotHdr
	mu.Unlock()
	if !bytes.Contains(body, []byte("[picture 1, returned by tool call toolu_1]")) {
		t.Errorf("upstream body not rewritten: %s", body)
	}
	if n != int64(len(body)) || hdr != strconv.Itoa(len(body)) {
		t.Errorf("ContentLength %d, header %q, for %d bytes", n, hdr, len(body))
	}

	mu.Lock()
	gotBody = nil
	mu.Unlock()
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(in))
	r.Header.Set("Content-Encoding", "gzip")
	h.ServeHTTP(httptest.NewRecorder(), r)
	mu.Lock()
	body = gotBody
	mu.Unlock()
	if string(body) != in {
		t.Errorf("a compressed body was touched: %s", body)
	}
}

// Rule 4: cache_control rides on the tool_result block, which keeps it.
func TestCacheControlStaysOnTheToolResult(t *testing.T) {
	in := bodyOf(seeingModel, userMsg(`{"type":"tool_result","tool_use_id":"toolu_1","cache_control":{"type":"ephemeral"},"content":[`+testImage+`]}`))
	got := movePictures([]byte(in))
	if !bytes.Contains(got, []byte(`"cache_control":{"type":"ephemeral"}`)) {
		t.Errorf("cache_control lost: %s", got)
	}
	if !bytes.Contains(got, []byte(`"type":"image"`)) {
		t.Errorf("nothing moved: %s", got)
	}
}

// Each run of consecutive user messages counts its pictures from 1 again.
func TestEachRunNumbersFromOne(t *testing.T) {
	in := bodyOf(seeingModel,
		userMsg(toolResult("toolu_1", testImage)),
		`{"role":"assistant","content":[{"type":"text","text":"ok"}]}`,
		userMsg(toolResult("toolu_2", testImage)))
	got := movePictures([]byte(in))
	first := parts(t, got, 0)
	third := parts(t, got, 2)
	if got, want := textOf(t, innerBlocks(t, first[0])[0]), "[picture 1 of this turn: shown below, after the tool results]"; got != want {
		t.Errorf("first run: %q, want %q", got, want)
	}
	if got, want := textOf(t, third[1]), "[picture 1, returned by tool call toolu_2]"; got != want {
		t.Errorf("second run: %q, want %q", got, want)
	}
}

// badBody fails on the first read.
type badBody struct{}

func (badBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (badBody) Close() error             { return nil }

// Rule 9: a body that cannot be read is the one error this side answers itself.
func TestUnreadableBodyIs400(t *testing.T) {
	h, _ := setup(t, "k", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("reached upstream") }))
	r := httptest.NewRequest("POST", "/v1/messages", nil)
	r.Body = badBody{}
	r.ContentLength = 5
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 400 || w.Body.String() != bodyError {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

// Only POST on /v1/messages is rewritten: another route keeps its body.
func TestOnlyTheMessagesRouteIsRewritten(t *testing.T) {
	for _, tc := range []struct{ method, path string }{
		{"POST", "/v1/complete"},
		{"GET", "/v1/messages"},
	} {
		var mu sync.Mutex
		var got []byte
		h, _ := setup(t, "k", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			got = b
			mu.Unlock()
		}))
		in := bodyOf(seeingModel, userMsg(toolResult("toolu_1", testImage)))
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tc.method, tc.path, strings.NewReader(in)))
		mu.Lock()
		same := string(got) == in
		mu.Unlock()
		if !same {
			t.Errorf("%s %s: body rewritten", tc.method, tc.path)
		}
	}
}

// The measurement is the only source of sees: the ids these tests treat as
// seeing must be in it, and a blind or unmeasured one must not.
func TestSeesMatchesTheMeasurement(t *testing.T) {
	if !sees[seeingModel] {
		t.Errorf("%s was measured reading the word, and is not in sees", seeingModel)
	}
	if sees[blindModel] || sees[unknownModel] {
		t.Errorf("sees holds a blind or unmeasured model: %v", sees)
	}
}
