package agentsvc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/auth"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
	"github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1/agentfleetv1connect"
)

// onlyDictation is the console's Transcribe and nothing else: what the game's microphone is passed on to.
type onlyDictation struct {
	console
	calls []*agentfleetv1.TranscribeRequest
	err   error
}

func (o *onlyDictation) Transcribe(_ context.Context, req *connect.Request[agentfleetv1.TranscribeRequest]) (*connect.Response[agentfleetv1.TranscribeResponse], error) {
	o.calls = append(o.calls, req.Msg)
	if o.err != nil {
		return nil, o.err
	}
	return connect.NewResponse(&agentfleetv1.TranscribeResponse{Text: "hello"}), nil
}

func TestTranscribe_IsTheOwnersAndNotAClients(t *testing.T) {
	proc := agentfleetv1connect.AgentServiceTranscribeProcedure
	if a, ok := table[proc]; !ok || !a.member || a.client {
		t.Errorf("table row %+v, want member only", a)
	}
	if !slices.Contains(surfaceCalls, proc) {
		t.Error("the game (an admin origin) cannot call Transcribe")
	}
	if allowed(proc, Principal{Client: "game"}) {
		t.Error("a registered client may call Transcribe")
	}
}

func TestTranscribe_OwnerOnlyAndBounded(t *testing.T) {
	const game = "https://game.bnei.dev"
	admin := &auth.Identity{Sub: "a", Email: "a@x", Groups: []string{auth.RequiredGroup}}
	member := &auth.Identity{Sub: "m", Email: "m@x", Groups: []string{"shared-notes"}}
	id := admin
	dash := &onlyDictation{}
	srv := &Server{dash: dash}
	path, h := agentfleetv1connect.NewAgentServiceHandler(srv, connect.WithInterceptors(asIdentity{&id},
		MemberInterceptor("https://fleet.bnei.dev", []string{game})))
	mux := http.NewServeMux()
	mux.Handle(path, h)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	c := agentfleetv1connect.NewAgentServiceClient(hs.Client(), hs.URL)
	say := func(origin, stream string, audio []byte, last bool) (*agentfleetv1.AgentServiceTranscribeResponse, error) {
		req := connect.NewRequest(&agentfleetv1.AgentServiceTranscribeRequest{Audio: audio, StreamId: stream, Last: last, Language: "en"})
		if origin != "" {
			req.Header().Set("Origin", origin)
		}
		res, err := c.Transcribe(context.Background(), req)
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	}
	slice := make([]byte, 17920)

	// the owner, from the game: passed on whole, the words come back
	if res, err := say(game, "d1", slice, false); err != nil || res.GetText() != "hello" {
		t.Fatalf("the owner: %v %v", res, err)
	}
	if got := dash.calls; len(got) != 1 || got[0].GetStreamId() != "d1" || len(got[0].GetAudio()) != len(slice) || got[0].GetLanguage() != "en" {
		t.Fatalf("passed on as %v", got)
	}
	// the probe of the page: an empty last slice is a plain yes
	if _, err := say(game, "probe", nil, true); err != nil {
		t.Errorf("the probe: %v", err)
	}
	before := len(dash.calls)

	// refused before anything is passed on
	id = member
	for _, origin := range []string{game, ""} {
		if _, err := say(origin, "d2", slice, false); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("a member from %q: %v", origin, err)
		}
	}
	id = admin
	for name, tc := range map[string]struct {
		origin, stream string
		audio          []byte
		want           connect.Code
	}{
		"an island":       {"https://notes.bnei.dev", "d3", slice, connect.CodePermissionDenied},
		"no stream":       {game, "", slice, connect.CodeInvalidArgument},
		"a long stream":   {game, string(make([]byte, 65)), slice, connect.CodeInvalidArgument},
		"a slice too big": {game, "d4", make([]byte, maxSliceBytes+2), connect.CodeInvalidArgument},
		"half a sample":   {game, "d5", make([]byte, 7), connect.CodeInvalidArgument},
	} {
		if _, err := say(tc.origin, tc.stream, tc.audio, false); connect.CodeOf(err) != tc.want {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if len(dash.calls) != before {
		t.Errorf("%d refused calls reached ukubi-stt", len(dash.calls)-before)
	}

	// a dictation is bounded: three minutes of sound, then it must begin again
	n := maxDictation / len(slice)
	for i := 0; i < n; i++ {
		if _, err := say(game, "long", slice, false); err != nil {
			t.Fatalf("slice %d: %v", i, err)
		}
	}
	if _, err := say(game, "long", slice, false); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Errorf("the dictation went on: %v", err)
	}
	if _, err := say(game, "long", slice, false); err != nil {
		t.Errorf("a new beginning is refused: %v", err)
	}

	// a failure is told plainly, as it came
	dash.err = connect.NewError(connect.CodeUnavailable, context.DeadlineExceeded)
	if _, err := say(game, "d6", slice, false); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("ukubi-stt away: %v", err)
	}
}

func TestDictations_TakeBoundsAndForgets(t *testing.T) {
	var d dictations
	now := time.Unix(1000, 0)
	if err := d.take("k", maxDictation, false, now); err != nil {
		t.Fatal(err)
	}
	if err := d.take("k", 2, false, now); err == nil {
		t.Error("over the length")
	}
	if err := d.take("k", maxDictation, false, now); err != nil {
		t.Errorf("after the refusal it begins again: %v", err)
	}
	if err := d.take("k", 2, false, now.Add(dictationIdle+time.Second)); err != nil {
		t.Errorf("an idle dictation is forgotten: %v", err)
	}
	if err := d.take("k", maxDictation-2, true, now.Add(dictationIdle+time.Second)); err != nil || len(d.seen) != 0 {
		t.Errorf("the last slice forgets it: %v %d", err, len(d.seen))
	}
	for i := 0; i < maxDictations; i++ {
		if err := d.take(string(rune('a'+i)), 2, false, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.take("one more", 2, false, now); err == nil {
		t.Error("too many dictations at once")
	}
}
