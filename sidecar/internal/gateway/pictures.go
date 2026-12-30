// Pictures in a tool_result. agentgateway v1.7.0 drops an image that stands
// inside a tool_result when it turns Anthropic Messages into chat completions,
// and keeps one that stands directly in a user message (upstream
// agentgateway/agentgateway#4754, open at v1.7.0 and on main). A worker on a
// gateway model that opens a picture — Read on a PNG, a playwright screenshot —
// therefore sees nothing and reports the page as blank (#651, #652).
//
// So every picture moves out of its tool_result into the same user turn, where
// the gateway keeps it: the tool_result says a picture came back, and the
// pictures follow the last tool result of that turn, the order chat completions
// asks for. A model that cannot be given a picture is told so in the
// tool_result's place instead, never sent one it might refuse.
//
// Delete this file, and the moveBody call in gateway.go, when agentgateway
// keeps the media of a tool's reply and our pin has that version.
package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sync"
)

// sees names the gateway models that can be given a picture, and the most
// pictures one request to that model may hold. Measured 2026-12-30
// (docs/adr/0088, amendment of that date): each id of core/internal/models was
// sent a large PNG of five random capital letters directly in a user message
// and asked for the word.
// deepseek-v4-1-flash and kimi-k2-7-code read it back; zai-org-glm-5,
// z-ai-glm-5-3 and qwen3-coder-480b-a35b-instruct-turbo answer 200 to text and
// 502 to the same request with the picture in it, so they cannot be given one.
// Both of those that read took 10 pictures and refused 11, twice each, and took
// 10 pictures of 270 KB, so the ceiling is a count and not a size; 8 leaves two
// for safety.
//
// A blind id and an id nobody measured are treated the same, because a picture
// sent to a model that cannot see it can be refused on every call — the whole
// history goes again each time.
var sees = map[string]int{
	"deepseek-v4-1-flash": 8,
	"kimi-k2-7-code":      8,
}

// maxRewrite bounds what this file reads at once: the sidecar has 256Mi in some
// pods, and an OOM there drops every connection of the worker. Above it the
// body goes upstream as it is, pictures and all.
const maxRewrite = 10 << 20

// rewriteMu holds one raw body in memory at a time: moveBody takes it around
// the read and the rewrite, and blindBody around the retry's. The proxying
// stays outside it, so an answer still streams.
var rewriteMu sync.Mutex

// The text that takes a picture's place, and the one that names it where it
// lands. The hidden sentence also tells the model what to do instead, because
// "the page is blank" is what a session reported before this file existed.
const (
	shownText   = "[picture %d of this turn: shown below, after the tool results]"
	hiddenText  = "[picture not shown: it cannot be given to this model. Do not describe it or call it blank; check by other means, such as the page's text or measured values.]"
	refusedText = "[picture not shown: the gateway refused it on this call. Do not describe it or call it blank; check by other means, or open it again.]"
	olderText   = "[older picture, not sent again. Open the file or take the picture again if you need it.]"
	tailText    = "[picture %d, returned by tool call %s]"
)

// rewrite returns body with every picture handled and how many pictures it sent
// to the model; out is nil when the body needs no rewrite. blind is the retry's
// body: the same history with every picture replaced, whatever the model could
// have done with it.
//
// A rewritten body keeps every value, though not every byte: only the objects
// on the path are decoded and encoded again. The same history always gives the
// same bytes, because nothing here reads a clock or keeps state.
func rewrite(body []byte, blind bool) (out []byte, shown int) {
	if !mayHoldPicture(body) {
		return nil, 0
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return nil, 0
	}
	var msgs []json.RawMessage
	if json.Unmarshal(top["messages"], &msgs) != nil {
		return nil, 0
	}
	limit, sentence := sees[stringOf(top["model"])], hiddenText
	if blind {
		limit, sentence = 0, refusedText
	}
	changed := false
	for i := 0; i < len(msgs); {
		if fieldOf(msgs[i], "role") != "user" {
			i++
			continue
		}
		j := i
		for j < len(msgs) && fieldOf(msgs[j], "role") == "user" {
			j++
		}
		s, c := moveRun(msgs[i:j], limit, sentence)
		shown += s
		changed = changed || c
		i = j
	}
	if !changed {
		return nil, 0
	}
	raw, err := encode(msgs)
	if err != nil {
		return nil, 0
	}
	top["messages"] = raw
	rewritten, err := encode(top)
	if err != nil {
		return nil, 0
	}
	return append(rewritten, '\n'), shown
}

// blindBody is the body the transport sends when the upstream refuses the one
// with the pictures in it.
func blindBody(body []byte) []byte {
	rewriteMu.Lock()
	defer rewriteMu.Unlock()
	out, _ := rewrite(body, true)
	if out == nil {
		return body
	}
	return out
}

// mayHoldPicture is the cheap way out, before any decoding.
func mayHoldPicture(body []byte) bool {
	return bytes.Contains(body, []byte("tool_result")) && bytes.Contains(body, []byte(`"image"`))
}

// picture is one image block inside a tool_result, where it stood, and the
// number it takes in its run.
type picture struct {
	msg, block, part int
	n                int
	img              json.RawMessage
	toolUseID        string
}

// runMsg is one user message of a run, decoded once: the rewrite asks a block
// and a message for their fields several times, and decoding each of them again
// per question would read the whole body over and over.
type runMsg struct {
	obj    map[string]json.RawMessage
	blocks []json.RawMessage
	bobj   []map[string]json.RawMessage
	inner  [][]json.RawMessage // nil where the block has no content array
	dirty  []bool
}

// moveRun handles the pictures of one run of consecutive user messages. They go
// after the last tool_result block of the last message of the run that holds
// one — not to the end of its content, so the reader's own words stay last and a
// text appended later does not move them — which is what the prompt cache needs:
// a user message added later leaves every earlier message byte for byte.
//
// When the run holds more pictures than the model takes, the oldest are
// replaced instead of moved. How many depends on the total alone, in steps of
// S, so the start of the history changes once every S pictures and not at each
// one. Pasted pictures — ones standing directly in a user message — count in the
// total and are never dropped.
func moveRun(run []json.RawMessage, limit int, sentence string) (shown int, changed bool) {
	ms := make([]*runMsg, len(run))
	var pics []picture
	total, target := 0, -1
	for mi, raw := range run {
		m := decodeMsg(raw)
		if m == nil {
			continue
		}
		ms[mi] = m
		for bi, blk := range m.blocks {
			switch fieldOf(blk, "type") {
			case "tool_result":
				target = mi
				for pi, part := range m.inner[bi] {
					if fieldOf(part, "type") == "image" {
						pics = append(pics, picture{msg: mi, block: bi, part: pi, img: part,
							toolUseID: stringOf(m.bobj[bi]["tool_use_id"])})
					}
				}
			case "image":
				total++
			}
		}
	}
	if len(pics) == 0 {
		return 0, false
	}
	total += len(pics)
	for k := range pics {
		pics[k].n = k + 1
	}
	dropped := 0
	if limit > 0 && total > limit {
		s := limit / 2 // the step the drop count moves in, so the cache survives
		dropped = ((total - limit + s - 1) / s) * s
		if dropped > len(pics) {
			dropped = len(pics)
		}
	}
	var tail []json.RawMessage
	for k, p := range pics {
		m := ms[p.msg]
		m.dirty[p.block] = true
		switch {
		case limit == 0:
			m.inner[p.block][p.part] = textBlock(sentence)
		case k < dropped:
			m.inner[p.block][p.part] = textBlock(olderText)
		default:
			m.inner[p.block][p.part] = textBlock(fmt.Sprintf(shownText, p.n))
			tail = append(tail, textBlock(fmt.Sprintf(tailText, p.n, p.toolUseID)), p.img)
			shown++
		}
	}
	for mi, m := range ms {
		if m == nil {
			continue
		}
		var extra []json.RawMessage
		if mi == target {
			extra = tail
		}
		if !m.changed() && extra == nil {
			continue
		}
		if raw, ok := m.rewritten(extra); ok {
			run[mi] = raw
			changed = true
		}
	}
	return shown, changed
}

func decodeMsg(raw json.RawMessage) *runMsg {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return nil
	}
	var blocks []json.RawMessage
	if json.Unmarshal(obj["content"], &blocks) != nil {
		return nil // a string content holds no block to take out
	}
	m := &runMsg{
		obj:    obj,
		blocks: blocks,
		bobj:   make([]map[string]json.RawMessage, len(blocks)),
		inner:  make([][]json.RawMessage, len(blocks)),
		dirty:  make([]bool, len(blocks)),
	}
	for bi, blk := range blocks {
		if json.Unmarshal(blk, &m.bobj[bi]) != nil {
			continue
		}
		_ = json.Unmarshal(m.bobj[bi]["content"], &m.inner[bi])
	}
	return m
}

func (m *runMsg) changed() bool {
	for _, d := range m.dirty {
		return d
	}
	return false
}

// rewritten is the message with its changed blocks, and extra's blocks right
// after its last tool_result; ok is false when it could not be encoded, which
// leaves the message as it came in.
func (m *runMsg) rewritten(extra []json.RawMessage) (json.RawMessage, bool) {
	blocks := m.blocks
	for bi := range blocks {
		if !m.dirty[bi] {
			continue
		}
		inner, err := encode(m.inner[bi])
		if err != nil {
			return nil, false
		}
		m.bobj[bi]["content"] = inner
		blk, err := encode(m.bobj[bi])
		if err != nil {
			return nil, false
		}
		blocks[bi] = blk
	}
	if extra != nil {
		at := lastToolResult(m) + 1
		blocks = append(append(append([]json.RawMessage{}, blocks[:at]...), extra...), blocks[at:]...)
	}
	content, err := encode(blocks)
	if err != nil {
		return nil, false
	}
	m.obj["content"] = content
	out, err := encode(m.obj)
	if err != nil {
		return nil, false
	}
	return out, true
}

func lastToolResult(m *runMsg) int {
	last := -1
	for bi, blk := range m.blocks {
		if fieldOf(blk, "type") == "tool_result" {
			last = bi
		}
	}
	return last
}

func textBlock(text string) json.RawMessage {
	b, err := encode(map[string]string{"type": "text", "text": text})
	if err != nil {
		return nil
	}
	return b
}

// fieldOf is a JSON object's string field, "" when the object or the field is
// not a string.
func fieldOf(raw json.RawMessage, key string) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	return stringOf(m[key])
}

func stringOf(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// encode writes JSON without HTML escaping, so a text holding < or & comes back
// as it went in, and trims the encoder's newline: a value embedded in a
// rewritten body must not carry one.
func encode(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
