package coderun

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ChildArg is the hidden argument that makes the sidecar binary run one script.
const ChildArg = "coderun-child"

// msg is the one pipe message, JSON on one line, MaxMsg bytes at most.
//
//	parent -> child: init (Src, Funcs, LLM), reply (Text | Err)
//	child -> parent: call (Name, Args), llm (Text = prompt+data, Max), done (Out, Err, Steps)
type msg struct {
	T     string         `json:"t"`
	Src   string         `json:"src,omitempty"`
	Funcs []string       `json:"funcs,omitempty"`
	LLM   bool           `json:"llm,omitempty"`
	Name  string         `json:"name,omitempty"`
	Args  map[string]any `json:"args,omitempty"`
	Text  string         `json:"text,omitempty"`
	Max   int            `json:"max,omitempty"`
	Out   string         `json:"out,omitempty"`
	Err   string         `json:"err,omitempty"`
	Steps uint64         `json:"steps,omitempty"`
}

var errTooBig = errors.New("message too big")

func writeMsg(w io.Writer, m msg) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(b) > MaxMsg {
		return fmt.Errorf("%w: %d bytes, limit %d", errTooBig, len(b), MaxMsg)
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// readMsg reads one line, refusing it as soon as it passes MaxMsg.
func readMsg(r *bufio.Reader, m *msg) error {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > MaxMsg {
			return errTooBig
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return err
		}
		return json.Unmarshal(buf, m)
	}
}
