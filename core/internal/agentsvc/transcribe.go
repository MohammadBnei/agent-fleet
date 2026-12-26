package agentsvc

import (
	"context"
	"errors"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// The owner's microphone from the game. The words come from the console's own Transcribe (one path to ukubi-stt, one
// token, one session-id derivation); this layer only says who may, and how much. A slice is 560 ms of 16 kHz 16-bit
// mono (17,920 bytes); neither the sound nor its words are stored or logged here.
const (
	maxSliceBytes   = 64 << 10           // a slice is 17,920; four times that is slack, not a stream
	maxDictation    = 3 * 60 * 16000 * 2 // three minutes of sound in one dictation
	dictationIdle   = 2 * time.Minute    // a dictation untouched for this long is forgotten (ukubi-stt sweeps at 120 s)
	maxDictations   = 64                 // dictations counted at once
	maxStreamIDSize = 64
)

var (
	errDictationTooLong = errors.New("the dictation is too long: stop and begin again with a new one")
	errTooManyDictating = errors.New("too many dictations at once: try again in a moment")
)

type dictations struct {
	mu   sync.Mutex
	seen map[string]*dictation
}

type dictation struct {
	bytes   int
	last    time.Time
	refused bool // over the length: every slice after it is refused until its last, or its idle end, lets it go
}

// take counts n bytes more of the dictation key. Over maxDictation it refuses, and the key stays refused until its last slice (or
// the idle end) lets it go; first says it is that very refusal, so the caller closes the recogniser once.
func (d *dictations) take(key string, n int, last bool, now time.Time) (first bool, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.seen == nil {
		d.seen = map[string]*dictation{}
	}
	for k, v := range d.seen {
		if now.Sub(v.last) > dictationIdle {
			delete(d.seen, k)
		}
	}
	cur := d.seen[key]
	if cur == nil {
		if len(d.seen) >= maxDictations {
			return false, errTooManyDictating
		}
		cur = &dictation{}
		d.seen[key] = cur
	}
	cur.last = now
	if cur.refused {
		if last {
			delete(d.seen, key)
		}
		return false, errDictationTooLong
	}
	cur.bytes += n
	switch {
	case cur.bytes > maxDictation:
		cur.refused = true
		if last {
			delete(d.seen, key)
		}
		return true, errDictationTooLong
	case last:
		delete(d.seen, key)
	}
	return false, nil
}

// Transcribe is the owner's dictation, one slice at a time (see the proto). Never retried: a slice out of order spoils the rest.
func (s *Server) Transcribe(ctx context.Context, req *connect.Request[agentfleetv1.AgentServiceTranscribeRequest]) (*connect.Response[agentfleetv1.AgentServiceTranscribeResponse], error) {
	if err := ownerOnly(ctx); err != nil {
		return nil, err
	}
	p, _ := FromContext(ctx)
	id := req.Msg.GetStreamId()
	if id == "" || len(id) > maxStreamIDSize {
		return nil, errkeys.Connect(connect.CodeInvalidArgument, errkeys.KeyInternal, errors.New("stream_id is required, and short"))
	}
	n := len(req.Msg.GetAudio())
	if n > maxSliceBytes || n%2 != 0 {
		return nil, errkeys.Connect(connect.CodeInvalidArgument, errkeys.KeyInternal, errors.New("a slice is whole 16-bit samples, and short"))
	}
	first, err := s.dictated.take(p.Member.Sub+":"+id, n, req.Msg.GetLast(), time.Now())
	if err != nil {
		if first && !req.Msg.GetLast() {
			// let the recogniser go: nothing more of this dictation will be passed on
			_, _ = s.dash.Transcribe(ctx, connect.NewRequest(&agentfleetv1.TranscribeRequest{StreamId: id, Last: true}))
		}
		return nil, errkeys.Connect(connect.CodeResourceExhausted, errkeys.KeyInternal, err)
	}
	out, err := s.dash.Transcribe(ctx, connect.NewRequest(&agentfleetv1.TranscribeRequest{Audio: req.Msg.GetAudio(), StreamId: id, Last: req.Msg.GetLast(), Language: req.Msg.GetLanguage()}))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&agentfleetv1.AgentServiceTranscribeResponse{Text: out.Msg.GetText()}), nil
}
