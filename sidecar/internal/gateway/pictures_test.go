package gateway

import (
	"bytes"
	"context"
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

// moved is the rewrite the handler does, and the body itself when it needs none.
func moved(t *testing.T, in string) []byte {
	t.Helper()
	out, _ := rewrite([]byte(in), false)
	if out == nil {
		return []byte(in)
	}
	return out
}

// manyPictures is one assistant turn whose tool calls each returned a picture:
// a single run of user messages holding n pictures in n tool_results.
func manyPictures(n int) string {
	msgs := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		msgs = append(msgs, userMsg(toolResult("toolu_"+strconv.Itoa(i), testImage)))
	}
	return bodyOf(seeingModel, msgs...)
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

// A picture inside a tool_result moves after the tool results, and its place in
// the tool_result says where it went.
func TestMovesThePictureOutOfTheToolResult(t *testing.T) {
	in := bodyOf(seeingModel, userMsg(toolResult("toolu_1", text("shot")+","+testImage)))
	got := moved(t, in)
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
// each naming its own tool call — and the text that followed the tool results
// stays behind them.
func TestBothPicturesComeAfterEveryToolResult(t *testing.T) {
	in := bodyOf(seeingModel, userMsg(toolResult("toolu_1", testImage), toolResult("toolu_2", testImage), text("after")))
	blocks := parts(t, moved(t, in), 0)
	var kinds []string
	for _, b := range blocks {
		kinds = append(kinds, kind(t, b))
	}
	want := []string{"tool_result", "tool_result", "text", "image", "text", "image", "text"}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("blocks %v", kinds)
	}
	if got, want := textOf(t, blocks[2]), "[picture 1, returned by tool call toolu_1]"; got != want {
		t.Errorf("first tail %q, want %q", got, want)
	}
	if got, want := textOf(t, blocks[4]), "[picture 2, returned by tool call toolu_2]"; got != want {
		t.Errorf("second tail %q, want %q", got, want)
	}
	if string(blocks[3]) != testImage || string(blocks[5]) != testImage {
		t.Errorf("pictures changed: %s", blocks)
	}
	if got := textOf(t, blocks[6]); got != "after" {
		t.Errorf("the reader's own words moved: %q", got)
	}
}

// Two user messages in a row: the picture goes to the second, the last of the
// run that holds a tool_result.
func TestPictureGoesToTheEndOfTheRun(t *testing.T) {
	in := bodyOf(seeingModel, userMsg(toolResult("toolu_1", testImage)), userMsg(toolResult("toolu_2", text("ok"))))
	got := moved(t, in)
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
	first := moved(t, bodyOf(seeingModel, run...))
	if !bytes.Equal(first, moved(t, bodyOf(seeingModel, run...))) {
		t.Fatal("the same body gave two answers")
	}
	for _, added := range []string{userMsg(text("hi")), `{"role":"user","content":"hi"}`} {
		grown := moved(t, bodyOf(seeingModel, append(append([]string{}, run...), added)...))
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
		got := moved(t, in)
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
		if got := moved(t, tc.in); !bytes.Equal(got, []byte(tc.in)) {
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
	got := string(moved(t, in))
	for _, want := range []string{"9007199254740993", `"a":"<b>&"`, `"z":9007199254740993`} {
		if !strings.Contains(got, want) {
			t.Errorf("rewritten body lost %s: %s", want, got)
		}
	}
}

// A refused picture is retried once, without the pictures, and never again.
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
		if bytes.Contains([]byte(second), []byte(`"type":"image"`)) || !strings.Contains(second, refusedText) {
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

// A model that cannot be given a picture never gets a second try: the first
// body is already the body the retry would send.
func TestBlindModelIsNotRetried(t *testing.T) {
	var mu sync.Mutex
	var calls int
	h, _ := setup(t, "k", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(502)
	}))
	in := bodyOf(blindModel, userMsg(toolResult("toolu_1", testImage)))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(in)))
	mu.Lock()
	defer mu.Unlock()
	if w.Code != 502 {
		t.Errorf("client got %d", w.Code)
	}
	if calls != 1 {
		t.Errorf("a blind model was asked %d times, want 1", calls)
	}
}

// refusing is a transport that refuses every request and remembers the bodies
// it was handed.
type refusing struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (r *refusing) RoundTrip(req *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.bodies = append(r.bodies, b)
	r.mu.Unlock()
	return &http.Response{StatusCode: 502, Body: io.NopCloser(strings.NewReader("no")), Header: make(http.Header)}, nil
}

// A gateway that refuses every body with a picture in it is asked exactly
// twice, and the second body holds none. The retry must go to the base
// transport: were it to go through the retry itself, this test would never end.
func TestAlwaysRefusingGatewayIsCalledTwice(t *testing.T) {
	in := bodyOf(seeingModel, userMsg(toolResult("toolu_1", testImage)))
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(in))
	req = req.WithContext(context.WithValue(req.Context(), retryKey{}, retryBody{original: []byte(in), pics: 1}))
	base := &refusing{}
	res, err := (&pictureRetry{base: base}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	base.mu.Lock()
	defer base.mu.Unlock()
	if len(base.bodies) != 2 {
		t.Fatalf("%d calls, want 2", len(base.bodies))
	}
	if !bytes.Contains(base.bodies[0], []byte(`"type":"image"`)) {
		t.Errorf("first body had no picture: %s", base.bodies[0])
	}
	if bytes.Contains(base.bodies[1], []byte(`"type":"image"`)) || !bytes.Contains(base.bodies[1], []byte(refusedText)) {
		t.Errorf("second body: %s", base.bodies[1])
	}
}

// The cap is the measured number of pictures the model takes: at it nothing is
// dropped, one over and the oldest go.
func TestDropsTheOldestPicturesAtTheCap(t *testing.T) {
	limit := sees[seeingModel]
	if limit < 2 {
		t.Fatalf("the measured cap is %d", limit)
	}
	atCap := moved(t, manyPictures(limit))
	if strings.Contains(string(atCap), olderText) {
		t.Errorf("a picture was dropped at %d, the measured cap: %s", limit, atCap)
	}
	if n := strings.Count(string(atCap), `"type":"image"`); n != limit {
		t.Errorf("%d pictures sent at the cap, want %d", n, limit)
	}
	over := moved(t, manyPictures(limit+1))
	step := limit / 2
	if n := strings.Count(string(over), `"type":"image"`); n != limit+1-step {
		t.Errorf("%d pictures sent one over the cap, want %d", n, limit+1-step)
	}
	first := innerBlocks(t, parts(t, over, 0)[0])
	if len(first) != 1 || textOf(t, first[0]) != olderText {
		t.Errorf("the oldest picture was not dropped: %s", first)
	}
	kept := parts(t, over, limit)
	if got, want := textOf(t, kept[1]), "[picture "+strconv.Itoa(step+1)+", returned by tool call toolu_"+strconv.Itoa(step+1)+"]"; got != want {
		t.Errorf("the first kept picture %q, want %q", got, want)
	}
	if string(kept[2]) != testImage {
		t.Errorf("the picture changed: %s", kept[2])
	}
}

// The drop count moves in steps of S, so a history that grows keeps the same
// start for S pictures and the prompt cache lives.
func TestTheStartOfTheHistoryChangesOnceEveryS(t *testing.T) {
	limit := sees[seeingModel]
	step := limit / 2
	start := func(n int) []json.RawMessage {
		msgs := messages(t, moved(t, manyPictures(n)))
		if len(msgs) < limit {
			t.Fatalf("%d pictures gave %d messages", n, len(msgs))
		}
		return msgs[:limit]
	}
	first := start(limit + 1)
	for n := limit + 2; n <= limit+step; n++ {
		for i, msg := range start(n) {
			if !bytes.Equal(msg, first[i]) {
				t.Fatalf("at %d pictures message %d moved: %s -> %s", n, i, first[i], msg)
			}
		}
	}
	later := start(limit + step + 1)
	same := true
	for i, msg := range later {
		if !bytes.Equal(msg, first[i]) {
			same = false
		}
	}
	if same {
		t.Errorf("the start of the history never moves, so a session keeps dropping pictures one by one")
	}
}

// A picture pasted by a person counts towards the total and is never dropped.
func TestPastedPicturesCountAndStay(t *testing.T) {
	limit := sees[seeingModel]
	msgs := []string{userMsg(testImage)}
	for i := 1; i <= limit; i++ {
		msgs = append(msgs, userMsg(toolResult("toolu_"+strconv.Itoa(i), testImage)))
	}
	got := moved(t, bodyOf(seeingModel, msgs...))
	// One pasted picture and limit pictures in tool_results: one over the cap,
	// so the step's worth of the oldest go.
	if n := strings.Count(string(got), `"type":"image"`); n != 1+limit-limit/2 {
		t.Errorf("%d pictures sent, want %d", n, 1+limit-limit/2)
	}
	if first := parts(t, got, 0); len(first) != 1 || string(first[0]) != testImage {
		t.Errorf("the pasted picture moved: %s", first)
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

// cache_control rides on the tool_result block, which keeps it.
func TestCacheControlStaysOnTheToolResult(t *testing.T) {
	in := bodyOf(seeingModel, userMsg(`{"type":"tool_result","tool_use_id":"toolu_1","cache_control":{"type":"ephemeral"},"content":[`+testImage+`]}`))
	got := moved(t, in)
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
	got := moved(t, in)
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

// A body that cannot be read is the one error this side answers itself.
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

const assistantTurn = `{"role":"assistant","content":[{"type":"text","text":"ok"}]}`

// manyTurns is one picture per turn, an assistant message between them: a
// session that opens one picture per turn grows its history this way, and every
// picture is then a run of its own.
func manyTurns(n int) string {
	msgs := make([]string, 0, 2*n)
	for i := 1; i <= n; i++ {
		if i > 1 {
			msgs = append(msgs, assistantTurn)
		}
		msgs = append(msgs, userMsg(toolResult("toolu_"+strconv.Itoa(i), testImage)))
	}
	return bodyOf(seeingModel, msgs...)
}

// The cap counts the pictures of the whole request, not of one run: a session
// opens its pictures one per turn, and each turn is a run of its own.
func TestTheCapCountsTheWholeRequest(t *testing.T) {
	limit, step := sees[seeingModel], sees[seeingModel]/2
	for _, tc := range []struct{ turns, sent int }{
		{limit, limit},
		{limit + 1, limit + 1 - step},
		{limit + step, limit},
		{limit + step + 1, limit + 1 - step},
	} {
		got := string(moved(t, manyTurns(tc.turns)))
		if n := strings.Count(got, `"type":"image"`); n != tc.sent {
			t.Errorf("%d turns: %d pictures sent, want %d", tc.turns, n, tc.sent)
		}
		if n := strings.Count(got, olderText); n != tc.turns-tc.sent {
			t.Errorf("%d turns: %d dropped, want %d", tc.turns, n, tc.turns-tc.sent)
		}
	}
}

// The drop moves in steps of S, so a request that grows keeps the same start
// for S pictures and the prompt cache lives.
func TestTheWholeRequestKeepsItsStart(t *testing.T) {
	limit, step := sees[seeingModel], sees[seeingModel]/2
	first := messages(t, moved(t, manyTurns(limit+1)))
	for n := limit + 2; n <= limit+step; n++ {
		grown := messages(t, moved(t, manyTurns(n)))
		for i, msg := range first {
			if !bytes.Equal(msg, grown[i]) {
				t.Fatalf("at %d turns message %d moved: %s -> %s", n, i, first[i], msg)
			}
		}
	}
	later := messages(t, moved(t, manyTurns(limit+step+1)))
	same := true
	for i, msg := range first {
		if !bytes.Equal(msg, later[i]) {
			same = false
		}
	}
	if same {
		t.Errorf("the start of the history never moves, so a session keeps dropping pictures one by one")
	}
}

// A picture pasted by a person in an earlier turn counts towards the request's
// total and is never dropped.
func TestPastedPicturesInEarlierTurnsCountAndStay(t *testing.T) {
	limit, step := sees[seeingModel], sees[seeingModel]/2
	msgs := []string{userMsg(testImage), assistantTurn, userMsg(testImage), assistantTurn}
	for i := 1; i <= limit; i++ {
		msgs = append(msgs, userMsg(toolResult("toolu_"+strconv.Itoa(i), testImage)), assistantTurn)
	}
	got := moved(t, bodyOf(seeingModel, msgs...))
	// Two pasted pictures and limit tool pictures: two over the cap, so the
	// step's worth of the oldest tool pictures go and both pasted ones stay.
	if n := strings.Count(string(got), `"type":"image"`); n != 2+limit-step {
		t.Errorf("%d pictures sent, want %d", n, 2+limit-step)
	}
	if first := parts(t, got, 0); len(first) != 1 || string(first[0]) != testImage {
		t.Errorf("the pasted picture moved: %s", first)
	}
}

// An ordinary parallel call returns both its tool results in one message, the
// text first and the picture second: the picture is handled there too, not only
// in the message's first block.
func TestABlindModelIsToldSoInAnyBlock(t *testing.T) {
	in := bodyOf(blindModel, userMsg(toolResult("toolu_1", text("ok")), toolResult("toolu_2", testImage)))
	got := moved(t, in)
	if bytes.Contains(got, []byte(`"type":"image"`)) {
		t.Errorf("a blind model kept the picture: %s", got)
	}
	if inner := innerBlocks(t, parts(t, got, 0)[1]); len(inner) != 1 || textOf(t, inner[0]) != hiddenText {
		t.Errorf("the place kept no sentence: %s", got)
	}
}

// The body sent once the gateway refuses the pictures handles that block too.
func TestTheRetryBodyReplacesAnyBlock(t *testing.T) {
	in := bodyOf(seeingModel, userMsg(toolResult("toolu_1", text("ok")), toolResult("toolu_2", testImage)))
	got, _ := rewrite([]byte(in), true)
	if bytes.Contains(got, []byte(`"type":"image"`)) {
		t.Errorf("the retry body kept the picture: %s", got)
	}
	if inner := innerBlocks(t, parts(t, got, 0)[1]); len(inner) != 1 || textOf(t, inner[0]) != refusedText {
		t.Errorf("the place kept no sentence: %s", got)
	}
}

// A picture in an earlier message of the run is not sent a second time when a
// later message of the run holds the last tool_result.
func TestAPictureIsSentOnce(t *testing.T) {
	in := bodyOf(seeingModel,
		userMsg(toolResult("toolu_1", text("ok")), toolResult("toolu_2", testImage)),
		userMsg(toolResult("toolu_3", text("ok"))))
	got := moved(t, in)
	if n := strings.Count(string(got), `"type":"image"`); n != 1 {
		t.Errorf("%d pictures sent: %s", n, got)
	}
	if inner := innerBlocks(t, parts(t, got, 0)[1]); len(inner) != 1 || textOf(t, inner[0]) != "[picture 1 of this turn: shown below, after the tool results]" {
		t.Errorf("the picture stayed in its tool_result: %s", got)
	}
}

// Every dropped picture has its place replaced, even when it is not the first
// block of its message.
func TestEveryDroppedPictureIsReplaced(t *testing.T) {
	msgs := []string{}
	for i := 0; i < 9; i++ {
		msgs = append(msgs, userMsg(testImage))
	}
	msgs = append(msgs, userMsg(toolResult("toolu_1", text("ok")), toolResult("toolu_2", testImage)))
	got := moved(t, bodyOf(seeingModel, msgs...))
	last := parts(t, got, len(msgs)-1)
	if inner := innerBlocks(t, last[1]); len(inner) != 1 || textOf(t, inner[0]) != olderText {
		t.Errorf("a dropped picture kept its place: %s", last[1])
	}
}
