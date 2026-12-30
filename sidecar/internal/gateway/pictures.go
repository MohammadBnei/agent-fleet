// Pictures in a tool_result. agentgateway v1.7.0 drops an image that stands
// inside a tool_result when it turns Anthropic Messages into chat completions,
// and keeps one that stands directly in a user message (upstream
// agentgateway/agentgateway#4754, open at v1.7.0 and on main). A worker on a
// gateway model that opens a picture — Read on a PNG, a playwright screenshot —
// therefore sees nothing and reports the page as blank (#651, #652).
//
// So every picture moves out of its tool_result into the same user turn, where
// the gateway keeps it: the tool_result says a picture came back, and the
// pictures follow every tool result of that turn, the order chat completions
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

// sees names the gateway models that can be given a picture. Measured
// 2026-12-30 through this pod's relay (docs/adr/0088, amendment of that date):
// each id of core/internal/models was sent a large PNG of five random capital
// letters directly in a user message and asked for the word.
// deepseek-v4-1-flash and kimi-k2-7-code read it back; zai-org-glm-5,
// z-ai-glm-5-3 and qwen3-coder-480b-a35b-instruct-turbo answer 200 to text and
// 502 to the same request with the picture in it, so they cannot be given one.
// A blind id and an id nobody measured are treated the same (rule 3), because a
// picture sent to a model that cannot see it can be refused on every call — the
// whole history goes again each time.
var sees = map[string]bool{
	"deepseek-v4-1-flash": true,
	"kimi-k2-7-code":      true,
}

// maxRewrite bounds what this file reads at once: the sidecar has 256Mi in some
// pods, and an OOM there drops every connection of the worker (rule 11).
const maxRewrite = 10 << 20

// rewriteMu holds one rewrite in memory at a time. It is not around the
// proxying: an answer still streams (rule 11).
var rewriteMu sync.Mutex

// movePictures returns body with every picture taken out of its tool_result
// blocks — moved to the end of the turn for a model that sees, replaced by a
// sentence for one that cannot. It returns body itself when there is nothing to
// move, and never an error: a body it does not understand goes upstream as it
// is (rule 6).
func movePictures(body []byte) []byte {
	out, _ := moveCounted(body)
	return out
}

// moveCounted is movePictures plus how many pictures it moved, which the retry
// logs and nothing else reads.
func moveCounted(body []byte) ([]byte, int) {
	if !mayHoldPicture(body) {
		return body, 0
	}
	rewriteMu.Lock()
	defer rewriteMu.Unlock()
	return rewrite(body, sees[modelID(body)])
}

// blindPictures is the same body with every picture replaced by rule 3's
// sentence, whatever the model: the one retry of rule 10.
func blindPictures(body []byte) []byte {
	if !mayHoldPicture(body) {
		return body
	}
	rewriteMu.Lock()
	defer rewriteMu.Unlock()
	out, _ := rewrite(body, false)
	return out
}

// mayHoldPicture is the cheap way out, before any decoding (rule 7).
func mayHoldPicture(body []byte) bool {
	return bytes.Contains(body, []byte("tool_result")) && bytes.Contains(body, []byte(`"image"`))
}

// The text that takes a picture's place, and the one that names it where it
// lands. Rule 3's sentence also tells the model what to do instead, because
// "the page is blank" is what a session reported before this file existed.
const (
	shownText  = "[picture %d of this turn: shown below, after the tool results]"
	hiddenText = "[picture not shown: it cannot be given to this model. Do not describe it or call it blank; check by other means, such as the page's text or measured values.]"
	tailText   = "[picture %d, returned by tool call %s]"
)

// picture is one image block inside a tool_result, where it stood, and the
// number it takes in its run.
type picture struct {
	msg, block, part int
	n                int
	img              json.RawMessage
	toolUseID        string
}

// rewrite is movePictures' body: it returns body itself, and 0 pictures, for
// anything it cannot read or has nothing to do with. A rewritten body keeps
// every value, though not every byte: only the objects on the path are decoded
// and encoded again (rule 6).
func rewrite(body []byte, seeing bool) ([]byte, int) {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return body, 0
	}
	var msgs []json.RawMessage
	if json.Unmarshal(top["messages"], &msgs) != nil {
		return body, 0
	}
	moved := 0
	for i := 0; i < len(msgs); {
		if roleOf(msgs[i]) != "user" {
			i++
			continue
		}
		j := i
		for j < len(msgs) && roleOf(msgs[j]) == "user" {
			j++
		}
		moved += moveRun(msgs[i:j], seeing)
		i = j
	}
	if moved == 0 {
		return body, 0
	}
	raw, err := encode(msgs)
	if err != nil {
		return body, 0
	}
	top["messages"] = raw
	out, err := encode(top)
	if err != nil {
		return body, 0
	}
	return append(out, '\n'), moved
}

// moveRun takes the pictures out of one run of consecutive user messages. They
// go to the end of the last message of the run that holds a tool_result — not
// to the last message of the run — so a user message appended later leaves
// every earlier message byte for byte, which the prompt cache depends on
// (rule 5).
func moveRun(run []json.RawMessage, seeing bool) int {
	var pics []picture
	last := -1
	for mi, msg := range run {
		blocks, ok := blocksOf(msg)
		if !ok {
			continue
		}
		for bi, blk := range blocks {
			var b map[string]json.RawMessage
			if json.Unmarshal(blk, &b) != nil || stringOf(b["type"]) != "tool_result" {
				continue
			}
			last = mi
			var inner []json.RawMessage
			if json.Unmarshal(b["content"], &inner) != nil {
				continue // a string content holds no block to take out
			}
			for pi, part := range inner {
				if blockType(part) == "image" {
					pics = append(pics, picture{msg: mi, block: bi, part: pi, img: part, toolUseID: stringOf(b["tool_use_id"])})
				}
			}
		}
	}
	if len(pics) == 0 {
		return 0
	}
	for k := range pics {
		pics[k].n = k + 1
	}
	for mi, msg := range run {
		blocks, ok := blocksOf(msg)
		if !ok {
			continue
		}
		var mine []picture
		for _, p := range pics {
			if p.msg == mi {
				mine = append(mine, p)
			}
		}
		if len(mine) == 0 && (mi != last || !seeing) {
			continue
		}
		for _, p := range mine {
			inner := innerOf(blocks[p.block])
			if seeing {
				inner[p.part] = textBlock(fmt.Sprintf(shownText, p.n))
			} else {
				inner[p.part] = textBlock(hiddenText)
			}
			blocks[p.block] = withContent(blocks[p.block], inner)
		}
		if seeing && mi == last {
			for _, p := range pics {
				blocks = append(blocks, textBlock(fmt.Sprintf(tailText, p.n, p.toolUseID)), p.img)
			}
		}
		run[mi] = withContent(msg, blocks)
	}
	return len(pics)
}

// blocksOf returns a message's content as an array; false when it is a string
// or the message is not an object.
func blocksOf(msg json.RawMessage) ([]json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(msg, &m) != nil {
		return nil, false
	}
	var blocks []json.RawMessage
	if json.Unmarshal(m["content"], &blocks) != nil {
		return nil, false
	}
	return blocks, true
}

// innerOf returns the content array of a block that has one, nil otherwise.
func innerOf(blk json.RawMessage) []json.RawMessage {
	var b map[string]json.RawMessage
	if json.Unmarshal(blk, &b) != nil {
		return nil
	}
	var inner []json.RawMessage
	_ = json.Unmarshal(b["content"], &inner)
	return inner
}

// withContent is a block or a message with its content array replaced; blk
// itself when it cannot be read.
func withContent(blk json.RawMessage, inner []json.RawMessage) json.RawMessage {
	var b map[string]json.RawMessage
	if json.Unmarshal(blk, &b) != nil {
		return blk
	}
	raw, err := encode(inner)
	if err != nil {
		return blk
	}
	b["content"] = raw
	out, err := encode(b)
	if err != nil {
		return blk
	}
	return out
}

func textBlock(text string) json.RawMessage {
	b, err := encode(map[string]string{"type": "text", "text": text})
	if err != nil {
		return nil
	}
	return b
}

func blockType(raw json.RawMessage) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	return stringOf(m["type"])
}

func roleOf(raw json.RawMessage) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	return stringOf(m["role"])
}

func stringOf(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// modelID is the body's model, "" when it does not say: an unknown id is a
// model nobody measured, and is treated as blind.
func modelID(body []byte) string {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return ""
	}
	return stringOf(top["model"])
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
