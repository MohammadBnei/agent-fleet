//go:build integration

package dashboard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/provisionerclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/repos"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// slowProvisioner takes its time over every create, as the real one does
// (clone, PVC, Job), and fails the first `fail` creates.
type slowProvisioner struct {
	agentfleetv1.UnimplementedProvisionerServiceServer
	delay time.Duration

	mu                sync.Mutex
	fail              int
	stillRunning      bool // refuse every create as the provisioner does over a live Job
	calls             map[string]int
	resume            map[string]int64 // the last create's resume_from_seq
	inFlight, maxLive int
	overlaps          int // times a create joined one already in flight
}

func (p *slowProvisioner) CreateWorkerPod(_ context.Context, req *agentfleetv1.CreateWorkerPodRequest) (*agentfleetv1.CreateWorkerPodResponse, error) {
	p.mu.Lock()
	p.calls[req.GetSessionId()]++
	p.resume[req.GetSessionId()] = req.GetResumeFromSeq()
	seen := p.overlaps
	p.inFlight++
	p.maxLive = max(p.maxLive, p.inFlight)
	if p.inFlight >= 2 {
		p.overlaps++
	}
	failing, running := p.fail > 0, p.stillRunning
	if failing {
		p.fail--
	}
	p.mu.Unlock()

	// Held until another create overlaps this one or delay runs out: overlap
	// is then a fact of the call order, not of wall-clock, and creates that
	// run one at a time each wait the full delay and never see two. Latched
	// (overlaps), so the first to leave cannot strand the other.
	for deadline := time.Now().Add(p.delay); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		p.mu.Lock()
		joined := p.overlaps > seen
		p.mu.Unlock()
		if joined {
			break
		}
	}

	p.mu.Lock()
	p.inFlight--
	p.mu.Unlock()
	if failing {
		return nil, errors.New("clone failed")
	}
	if running {
		return nil, status.Error(codes.FailedPrecondition, "a worker pod is still running for this session")
	}
	return &agentfleetv1.CreateWorkerPodResponse{PodName: "worker-" + req.GetSessionId()}, nil
}

type raceFixture struct {
	ctx      context.Context
	s        *Server
	prov     *slowProvisioner
	sessions *sessions.Store
	transcr  transcript.Store
}

func newRaceFixture(t *testing.T, delay time.Duration, fail int) raceFixture {
	t.Helper()
	ctx := context.Background()
	pool := dbtest.NewPool(t)
	prov := &slowProvisioner{delay: delay, fail: fail, calls: map[string]int{}, resume: map[string]int64{}}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	agentfleetv1.RegisterProvisionerServiceServer(gs, prov)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	provClient, err := provisionerclient.New(lis.Addr().String(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provClient.Close() })
	if _, err := pool.Exec(ctx, `INSERT INTO repos (name, url) VALUES ('editable-blog', 'https://example.invalid/x.git')`); err != nil {
		t.Fatal(err)
	}
	store := sessions.NewStore(pool)
	transcr := transcript.NewPostgresStore(pool, decisions.OnAppend)
	s := &Server{sessions: store, repos: repos.NewStore(pool), transcr: transcr, e2e: provClient, caps: sessions.Caps{MaxLive: 5}}
	return raceFixture{ctx: ctx, s: s, prov: prov, sessions: store, transcr: transcr}
}

func (f raceFixture) session(t *testing.T) string {
	t.Helper()
	id, err := f.sessions.Create(f.ctx, sessions.CreateParams{TrustSet: "BC", Repo: "editable-blog"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f raceFixture) post(id, text string) error {
	_, err := f.s.PostMessage(f.ctx, connect.NewRequest(&agentfleetv1.PostMessageRequest{SessionId: id, Text: text}))
	return err
}

// humanTexts is the session's human messages in seq order.
func (f raceFixture) humanTexts(t *testing.T, id string) []string {
	t.Helper()
	entries, _, err := f.transcr.ReadSince(f.ctx, id, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if e.From == "human" {
			out = append(out, e.Text)
		}
	}
	return out
}

// Concurrent sends to one cold session: one pod, and the messages land in the
// order the sends arrived. Before the send lock, the second send read the
// first one's PROVISIONING reservation as a live pod and appended while the
// first was still inside CreateWorkerPod — ahead of the first message, which
// then sat in a pod's context out of order.
func TestPostMessage_ConcurrentSendsToAColdSessionWarmOnceInOrder(t *testing.T) {
	f := newRaceFixture(t, 300*time.Millisecond, 0)
	id := f.session(t)

	const n = 5
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			if err := f.post(id, fmt.Sprintf("m%d", i)); err != nil {
				t.Errorf("post m%d: %v", i, err)
			}
		})
		// Arrival order is the order each send reached the lock.
		waitFor(t, func() bool { return f.s.sends.waiting(id) == i+1 })
		time.Sleep(50 * time.Millisecond) // counted before it parks: let it park
	}
	wg.Wait()

	if got := f.prov.count(id); got != 1 {
		t.Errorf("%d CreateWorkerPod calls for one session, want 1", got)
	}
	got := f.humanTexts(t, id)
	want := []string{"m0", "m1", "m2", "m3", "m4"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("transcript order %v, want call order %v", got, want)
	}
}

// Two sessions never wait on each other's provisioner.
func TestPostMessage_TwoSessionsWarmInParallel(t *testing.T) {
	// A ceiling, not a duration: each create returns as soon as the other is
	// in flight, so the overlap never races the clock. Serialised creates
	// wait it out twice and fail with peak 1.
	f := newRaceFixture(t, 5*time.Second, 0)
	a, b := f.session(t), f.session(t)

	var wg sync.WaitGroup
	for _, id := range []string{a, b} {
		wg.Go(func() {
			if err := f.post(id, "hello"); err != nil {
				t.Errorf("post %s: %v", id, err)
			}
		})
	}
	wg.Wait()

	// The overlap is the proof (slowProvisioner holds each create for the
	// other). A wall-clock bound was flaky on a loaded runner (1.04s against 2×500ms).
	if f.prov.peak() != 2 {
		t.Errorf("at most %d creates in flight at once, want 2: one session's warm blocked the other's", f.prov.peak())
	}
}

// A create the provisioner refused undoes its own reservation, so a send
// behind it — queued while it ran, or arriving after it released — warms
// again instead of appending onto a PROVISIONING row with no pod, and its
// message is at or above the new pod's cursor.
func TestPostMessage_ASendBehindARefusedCreateWarmsAgain(t *testing.T) {
	for _, queued := range []bool{true, false} {
		t.Run(fmt.Sprintf("queued=%v", queued), func(t *testing.T) {
			f := newRaceFixture(t, 300*time.Millisecond, 1)
			id := f.session(t)

			first := make(chan error, 1)
			go func() { first <- f.post(id, "first") }()
			waitFor(t, func() bool { return f.s.sends.waiting(id) == 1 })
			if !queued {
				if err := <-first; err == nil {
					t.Fatal("the first send succeeded over a refused create")
				}
			}
			res, err := f.s.PostMessage(f.ctx, connect.NewRequest(&agentfleetv1.PostMessageRequest{SessionId: id, Text: "second"}))
			if err != nil {
				t.Fatalf("the second send's own warm failed: %v", err)
			}
			if queued {
				if err := <-first; err == nil {
					t.Fatal("the first send succeeded over a refused create")
				}
			}
			if got := f.prov.count(id); got != 2 {
				t.Errorf("%d CreateWorkerPod calls, want 2: the second send appended without warming", got)
			}
			if cursor := f.prov.resumeOf(id); res.Msg.GetSeq() < cursor {
				t.Errorf("second message at seq %d, below the new pod's cursor %d: never delivered", res.Msg.GetSeq(), cursor)
			}
			if got := f.humanTexts(t, id); fmt.Sprint(got) != "[second]" {
				t.Errorf("human messages %v, want [second]", got)
			}
		})
	}
}

// A send whose caller gave up mid-create is ambiguous: the Job may exist and
// its pod may be booting. Its reservation stands, so the next send does not
// reserve again (which would rotate the lease out from under that pod) and
// appends for the pod to read.
func TestPostMessage_ASendBehindAnAmbiguousCreateKeepsTheReservation(t *testing.T) {
	f := newRaceFixture(t, 300*time.Millisecond, 0)
	id := f.session(t)

	ctx, cancel := context.WithCancel(f.ctx)
	first := make(chan error, 1)
	go func() {
		_, err := f.s.PostMessage(ctx, connect.NewRequest(&agentfleetv1.PostMessageRequest{SessionId: id, Text: "first"}))
		first <- err
	}()
	waitFor(t, func() bool { return f.prov.count(id) == 1 })
	cancel()
	if err := <-first; err == nil {
		t.Fatal("a cancelled send succeeded")
	}
	before, err := f.sessions.Get(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	res, err := f.s.PostMessage(f.ctx, connect.NewRequest(&agentfleetv1.PostMessageRequest{SessionId: id, Text: "second"}))
	if err != nil {
		t.Fatalf("second send: %v", err)
	}
	after, err := f.sessions.Get(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.prov.count(id); got != 1 {
		t.Errorf("%d CreateWorkerPod calls, want 1: the second send warmed over a pod that may be booting", got)
	}
	if after.LeaseID != before.LeaseID || before.LeaseID == "" {
		t.Errorf("lease %q became %q: the booting pod's lease was rotated", before.LeaseID, after.LeaseID)
	}
	if !sessions.IsPodPhaseLive(after.PodPhase) {
		t.Errorf("phase %v, want the reservation still live", after.PodPhase)
	}
	if cursor := f.prov.resumeOf(id); res.Msg.GetSeq() < cursor {
		t.Errorf("second message at seq %d, below the booting pod's cursor %d", res.Msg.GetSeq(), cursor)
	}
	if got := f.humanTexts(t, id); fmt.Sprint(got) != "[second]" {
		t.Errorf("human messages %v, want [second]", got)
	}
}

func (p *slowProvisioner) resumeOf(id string) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resume[id]
}

func (p *slowProvisioner) count(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[id]
}

func (p *slowProvisioner) peak() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.maxLive
}

// A create refused because a pod is still running (the phase read was stale)
// hands that pod its own lease back, and the append goes to it.
func TestPostMessage_AStillRunningRefusalKeepsTheRunningPodsLease(t *testing.T) {
	f := newRaceFixture(t, 10*time.Millisecond, 0)
	id := f.session(t)
	if err := f.post(id, "first"); err != nil {
		t.Fatal(err)
	}
	running, err := f.sessions.Get(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	// Reconcile has not caught up: the row reads the pod gone while it runs.
	if err := f.sessions.SetPodPhase(f.ctx, id, "POD_PHASE_SUCCEEDED", ""); err != nil {
		t.Fatal(err)
	}
	f.prov.mu.Lock()
	f.prov.stillRunning = true
	f.prov.mu.Unlock()

	if err := f.post(id, "second"); err != nil {
		t.Fatalf("send to a session whose pod is still running: %v", err)
	}
	after, err := f.sessions.Get(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if after.LeaseID != running.LeaseID || running.LeaseID == "" {
		t.Errorf("lease %q became %q: the running pod was cut off", running.LeaseID, after.LeaseID)
	}
	if !sessions.IsPodPhaseLive(after.PodPhase) {
		t.Errorf("phase %v, want live", after.PodPhase)
	}
	if got := f.humanTexts(t, id); fmt.Sprint(got) != "[first second]" {
		t.Errorf("human messages %v, want [first second]", got)
	}
}
