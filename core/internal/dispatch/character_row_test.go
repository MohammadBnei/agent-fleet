//go:build integration

package dispatch

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	bridgev1 "github.com/MohammadBnei/ukubi-bridge/proto/gen/go/bridge/v1"
)

// docs/adr/0091 step 6b-2: a characters row has no owns or subscribes, so only a T1 hand-off that @mentions it reaches
// it: from a publisher whose stored set lacks A, and never from one that holds A.
func TestCharacterRowGetsOnlyT1HandOffs(t *testing.T) {
	d, _, _ := setup(t)
	ctx := context.Background()
	d.SetCards(decisions.NewStore(d.pool), transcript.NewPostgresStore(d.pool, decisions.OnAppend))
	d.SetCharacters(func(context.Context, string) (string, func(), error) { return "", func() {}, nil }, "client/bridge-core")
	ss := sessions.NewStore(d.pool)
	char, err := ss.Create(ctx, sessions.CreateParams{Repo: "notes", Owner: "client:standing:ada", Visibility: "private", Lifecycle: sessions.Standing,
		Invoker: "standing:ada", ThreadKey: "main", TrustSet: "BC", StartedBy: "admin", Role: "dev", AgentSpec: []byte("{}"), AgentSpecSHA: "x", Character: "ada"})
	if err != nil {
		t.Fatal(err)
	}
	mk := func(set string) string {
		id, err := ss.Create(ctx, sessions.CreateParams{Repo: "notes", TrustSet: set})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	for ev, sess := range map[string]string{"ok": mk("BC"), "tainted": mk("AB")} {
		if _, err := d.pool.Exec(ctx, `INSERT INTO published_events (session_id, event_id, request_sha) VALUES ($1, $2, 'x')`, sess, ev); err != nil {
			t.Fatal(err)
		}
	}
	hop := func(id, text, login string) *bridgev1.CloudEvent {
		data, _ := json.Marshal(map[string]string{"text": text})
		return &bridgev1.CloudEvent{Seq: 2, Id: id, Source: "client/bridge-core", Type: "dev.bnei.agent.handoff", Subject: "agent/x",
			Actor: "agent", ActorLogin: login, ActorTrusted: true, Data: data}
	}
	n := func() (c int) {
		_ = d.pool.QueryRow(ctx, `SELECT count(*) FROM transcript WHERE session_id = $1`, char).Scan(&c)
		return
	}
	for _, c := range []struct {
		name string
		e    *bridgev1.CloudEvent
		want int
	}{
		{"a publisher holding A", hop("tainted", "@ada hi", "agent:other"), 0},
		{"not addressed", hop("ok", "hi", "agent:other"), 0},
		{"its own publish", hop("ok", "@ada hi", "agent:ada"), 0},
		{"a T1 hand-off", hop("ok", "@ada hi", "agent:other"), 1},
	} {
		if err := d.Handle(ctx, c.e); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := n(); got != c.want {
			t.Fatalf("%s: %d entries, want %d", c.name, got, c.want)
		}
	}
	// Stopped: nothing to deliver to.
	if _, err := d.pool.Exec(ctx, `UPDATE sessions SET stopped_at = now() WHERE id = $1`, char); err != nil {
		t.Fatal(err)
	}
	e := hop("ok", "@ada again", "agent:other")
	e.Id, e.Seq = "ok", 3
	if err := d.Handle(ctx, e); err != nil || n() != 1 {
		t.Fatalf("a stopped row took an entry: %d %v", n(), err)
	}
}

// The voice is woken by the owner's talk path alone: a T1 hand-off that @mentions it starts nothing.
func TestVoiceRowIsNeverWokenByAHandOff(t *testing.T) {
	d, _, _ := setup(t)
	ctx := context.Background()
	d.SetCards(decisions.NewStore(d.pool), transcript.NewPostgresStore(d.pool, decisions.OnAppend))
	d.SetCharacters(func(context.Context, string) (string, func(), error) { return "", func() {}, nil }, "client/bridge-core")
	ss := sessions.NewStore(d.pool)
	mk := func(name, role string) string {
		id, err := ss.Create(ctx, sessions.CreateParams{Repo: "notes", Owner: "client:standing:" + name, Visibility: "private", Lifecycle: sessions.Standing,
			Invoker: "standing:" + name, ThreadKey: "main", TrustSet: "AB", StartedBy: "admin", Role: role, AgentSpec: []byte("{}"), AgentSpecSHA: "x", Character: name})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	voice, dev := mk("land-voice", "voice"), mk("ada", "dev")
	pub, err := ss.Create(ctx, sessions.CreateParams{Repo: "notes", TrustSet: "BC"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(ctx, `INSERT INTO published_events (session_id, event_id, request_sha) VALUES ($1, 'ok', 'x')`, pub); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]string{"text": "@land-voice @ada hi"})
	e := &bridgev1.CloudEvent{Seq: 2, Id: "ok", Source: "client/bridge-core", Type: "dev.bnei.agent.handoff", Subject: "agent/x",
		Actor: "agent", ActorLogin: "agent:other", ActorTrusted: true, Data: data}
	if err := d.Handle(ctx, e); err != nil {
		t.Fatal(err)
	}
	n := func(id string) (c int) {
		_ = d.pool.QueryRow(ctx, `SELECT count(*) FROM transcript WHERE session_id = $1`, id).Scan(&c)
		return
	}
	if n(voice) != 0 || n(dev) != 1 {
		t.Fatalf("voice %d entries (want 0), dev %d (want 1)", n(voice), n(dev))
	}
}
