// Package dispatch is core's consumer of the event bridge (docs/adr/0071 §3-6
// as amended by docs/adr/0078 §5): one subscription, read one event at a
// time, each handled synchronously and acked, or nacked so the bridge retries
// and in the end dead-letters it. Core holds no queue (docs/adr/0048 §2).
//
// An event goes to the definitions whose owns or subscribes match it and that
// the bridge client may open, through AgentService.Open as that client. Only
// an explicit address wakes one (docs/adr/0082 §1-2); the fleet bot's own
// forge events are dropped. An alert waits as a proposal the owner
// opens as a session (alertProposal); none starts a session itself.
package dispatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MohammadBnei/agent-fleet/core/internal/agentsvc"
	"github.com/MohammadBnei/agent-fleet/core/internal/bridgeclient"
	"github.com/MohammadBnei/agent-fleet/core/internal/decisions"
	"github.com/MohammadBnei/agent-fleet/core/internal/definitions"
	"github.com/MohammadBnei/agent-fleet/core/internal/events"
	"github.com/MohammadBnei/agent-fleet/core/internal/forge"
	"github.com/MohammadBnei/agent-fleet/core/internal/metrics"
	"github.com/MohammadBnei/agent-fleet/core/internal/proposals"
	"github.com/MohammadBnei/agent-fleet/core/internal/roles"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
	bridgev1 "github.com/MohammadBnei/ukubi-bridge/proto/gen/go/bridge/v1"
)

const (
	// Client is the AgentClient the dispatcher opens threads as
	// (definitions/clients/bridge.yaml): in-process, no tokenRef.
	Client = "bridge"
	// Subscription is core's subscription name on the bridge.
	Subscription = "bridge-core/dispatch"

	typeAlertFiring   = "dev.bnei.alert.firing"
	typeAlertResolved = "dev.bnei.alert.resolved"
	typePRClosed      = forge.Type + "pull_request.closed"
	typeRun           = forge.Type + "action_run."
)

// flagUncontracted is the bridge's CloudEvent flag for a type missing from its contract.
const flagUncontracted = "uncontracted"

// Types core subscribes to. Never a reserved type (infra-bootstrap ADR-0066
// §3): the bridge refuses one, and TestTypesAvoidReserved checks it here.
var Types = []string{forge.Type, "dev.bnei.alert.", "dev.bnei.agent."}

// Tunables; tests shrink them.
var (
	HandleTimeout = 2 * time.Minute
	BackoffMin    = 30 * time.Second
	BackoffMax    = 5 * time.Minute
	// HealthyAfter: a stream that lasted this long resets the backoff, and
	// its end (the token's expiry, most often) reconnects at once.
	HealthyAfter = 30 * time.Second
	// KeepDecisions outlives the bridge's 30-day retention, after which no
	// redelivery can need a decision.
	KeepDecisions = 31 * 24 * time.Hour
	// NotReadyPoll is how often an unsynced registry is checked again.
	NotReadyPoll = 10 * time.Second
	// CallTimeout bounds each unary bridge call and query outside Handle.
	CallTimeout = 30 * time.Second
	// MaxAgentWakes bounds the wakes PublishEvent causes per thread and
	// definition within AgentWakeWindow (docs/adr/0071 §6).
	MaxAgentWakes   = 3
	AgentWakeWindow = 24 * time.Hour
	// BusyRetry spaces retries of an Open or CloseThread answering Aborted
	// (another Open holds the thread, or every slot is taken).
	BusyRetry = 2 * time.Second
)

// Bridge is bridgeclient.Client; tests fake it.
type Bridge interface {
	Subscribe(ctx context.Context, r *bridgev1.SubscribeRequest) (bridgeclient.Stream, error)
	Ack(ctx context.Context, subscription string, seq int64) error
	Nack(ctx context.Context, subscription string, seq int64, reason string) error
	ConfirmGap(ctx context.Context, subscription string, version int64) error
}

// Agents is agentsvc.Server.
type Agents interface {
	AsClient(ctx context.Context, client string) (context.Context, error)
	Open(ctx context.Context, req *connect.Request[agentfleetv1.OpenRequest]) (*connect.Response[agentfleetv1.OpenResponse], error)
	CloseThread(ctx context.Context, req *connect.Request[agentfleetv1.CloseThreadRequest]) (*connect.Response[agentfleetv1.CloseThreadResponse], error)
	OpenAsAdmin(ctx context.Context, client, adminSub, wakeSet string, m *agentfleetv1.OpenRequest) (*agentfleetv1.OpenResponse, error)
	WaitForResult(ctx context.Context, req *connect.Request[agentfleetv1.WaitForResultRequest]) (*connect.Response[agentfleetv1.WaitForResultResponse], error)
}

// Definitions is definitions.Registry.
type Definitions interface {
	List() ([]definitions.Head, []string)
	MayOpen(client, definition string) (definitions.Head, bool)
	Clients() []definitions.Client
}

// Proposals is proposals.Store.
type Proposals interface {
	Create(ctx context.Context, repo, source, dedupKey, title, body, payloadJSON string) (string, bool, error)
	CreateEvent(ctx context.Context, repo, dedupKey, title, body, payloadJSON string, ev proposals.Event) (string, bool, error)
	FoldEvent(ctx context.Context, repo, dedupKey, marker, text string, trusted bool) (bool, error)
	DismissUnopened(ctx context.Context, repo, dedupKey string) (bool, error)
}

type Dispatcher struct {
	pool   *pgxpool.Pool
	bridge Bridge
	agents Agents
	defs   Definitions
	props  Proposals
	// cards drafts the "close threads" card into tr; nil closes a fleet
	// close's threads as before (SetCards).
	cards *decisions.Store
	tr    transcript.Store
	// warm provisions a character's pod before an append and holds its send lock until release (SetCharacters);
	// source is the bridge client source core's own publishes carry. Both unset: no hand-off reaches a character.
	warm   func(ctx context.Context, sessionID string) (podName string, release func(), err error)
	source string

	lastNote string // the last "not configured" reason logged
}

func New(pool *pgxpool.Pool, bridge Bridge, agents Agents, defs Definitions, props Proposals) *Dispatcher {
	return &Dispatcher{pool: pool, bridge: bridge, agents: agents, defs: defs, props: props}
}

// SetCards turns the fleet bot's close of a PR it did not merge into the
// default branch into a card for the owner (closeCard) instead of a close.
func (d *Dispatcher) SetCards(c *decisions.Store, tr transcript.Store) { d.cards, d.tr = c, tr }

// SetCharacters wires the T1 hand-off to standing characters: warm is the shared warm path
// (dashboard.WarmForAppend), source the bridge source of core's own publishes ("client/" + the client name).
func (d *Dispatcher) SetCharacters(warm func(context.Context, string) (string, func(), error), source string) {
	d.warm, d.source = warm, source
}

// Run holds the subscription until ctx ends. Not being configured (no
// password file) is one Info line per reason and a retry every BackoffMax; a
// failed stream is a WARN with backoff, never an error loop.
func (d *Dispatcher) Run(ctx context.Context) {
	go d.prune(ctx)
	backoff := time.Duration(0)
	for ctx.Err() == nil {
		start := time.Now()
		err := d.stream(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, bridgeclient.ErrNotConfigured), errors.Is(err, errNotReady):
			if note := err.Error(); note != d.lastNote {
				slog.Info("dispatch: no bridge subscription", "reason", note)
				d.lastNote = note
			}
			backoff = BackoffMax
			if errors.Is(err, errNotReady) {
				backoff = NotReadyPoll
			}
		case time.Since(start) >= HealthyAfter:
			d.lastNote = ""
			backoff = 0
			if connect.CodeOf(err) != connect.CodeUnauthenticated {
				slog.Warn("dispatch: bridge stream ended, reconnecting", "error", err)
			}
		default:
			d.lastNote = ""
			backoff = min(max(2*backoff, BackoffMin), BackoffMax)
			slog.Warn("dispatch: bridge stream failed, backing off", "retryIn", backoff, "error", err)
		}
		if backoff > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
		}
	}
}

// errNotReady: the registry has not synced (or is stale), or no client
// bridge is registered. Routing would find no owner and ack every event
// unhandled, so nothing is read until it is ready.
var errNotReady = errors.New("the definitions registry has no bridge client yet")

func (d *Dispatcher) ready() bool {
	return slices.ContainsFunc(d.defs.Clients(), func(c definitions.Client) bool { return c.Name == Client })
}

// stream is one Subscribe call, read to its end.
func (d *Dispatcher) stream(ctx context.Context) error {
	if !d.ready() {
		return errNotReady
	}
	st, err := d.bridge.Subscribe(ctx, &bridgev1.SubscribeRequest{Name: Subscription, Types: Types})
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	for st.Receive() {
		m := st.Msg()
		if g := m.GetGap(); g != nil {
			d.gap(ctx, g)
			continue
		}
		e := m.GetEvent()
		if e == nil {
			continue
		}
		if !d.ready() {
			return errNotReady // unsettled: redelivered on the next stream
		}
		if slices.Contains(e.GetFlags(), flagUncontracted) {
			// The bridge has no contract for this type: core must not act on it.
			// Acked, not nacked: a retry cannot make it contracted.
			slog.Warn("dispatch: uncontracted event dropped", "type", e.GetType(), "source", e.GetSource(), "seq", e.GetSeq())
			metrics.UncontractedDropped.WithLabelValues(e.GetType()).Inc()
			sctx, cancel := context.WithTimeout(ctx, CallTimeout)
			err = d.bridge.Ack(sctx, Subscription, e.GetSeq())
			cancel()
			if err != nil {
				return fmt.Errorf("settle seq %d: %w", e.GetSeq(), err)
			}
			continue
		}
		hctx, cancel := context.WithTimeout(ctx, HandleTimeout)
		herr := d.Handle(hctx, e)
		cancel()
		if errors.Is(herr, errBusy) {
			// Contention is not a failure: a Nack would dead-letter the event
			// after the bridge's few quick retries. Left unsettled, it is
			// redelivered on the next stream (the bridge counts no drops).
			return herr
		}
		sctx, cancel := context.WithTimeout(ctx, CallTimeout)
		if herr != nil {
			slog.Warn("dispatch: event not handled, nacking", "seq", e.GetSeq(), "type", e.GetType(), "subject", e.GetSubject(), "error", herr)
			err = d.bridge.Nack(sctx, Subscription, e.GetSeq(), truncate(herr.Error(), 500))
		} else {
			err = d.bridge.Ack(sctx, Subscription, e.GetSeq())
		}
		cancel()
		if err != nil {
			// Unsettled, the event is redelivered on the next stream, and
			// the stored decisions make that a no-op where it was handled.
			return fmt.Errorf("settle seq %d: %w", e.GetSeq(), err)
		}
	}
	return st.Err()
}

// gap: retention deleted events this subscription never acked, so core missed
// them (it was down for 30 days). Core has no GitHub client to resync from,
// so it names what may be stale and confirms (docs/adr/0078 §5): a thread
// whose closing event was lost stays open until someone closes it.
func (d *Dispatcher) gap(ctx context.Context, g *bridgev1.Gap) {
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	var open int
	if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM sessions WHERE invoker = $1 AND archived_at IS NULL`, Client).Scan(&open); err != nil {
		slog.Warn("dispatch: count event threads after a gap", "error", err)
	}
	slog.Warn("dispatch: the bridge deleted events core never handled; open event threads may be stale",
		"fromSeq", g.GetFromSeq(), "toSeq", g.GetToSeq(), "openThreads", open)
	if err := d.bridge.ConfirmGap(ctx, Subscription, g.GetVersion()); err != nil {
		// Sent again on the next stream, which confirms it then.
		slog.Warn("dispatch: confirm gap", "version", g.GetVersion(), "error", err)
	}
}

func (d *Dispatcher) prune(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if _, err := d.pool.Exec(ctx, `DELETE FROM dispatch_decisions WHERE decided_at < now() - $1::interval`, KeepDecisions.String()); err != nil && ctx.Err() == nil {
			slog.Warn("dispatch: prune decisions", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Handle is one event. nil means ack: handled, or nothing to do. An error
// means nack: the bridge retries it and, after its attempts, dead-letters it
// where the operator sees it.
func (d *Dispatcher) Handle(ctx context.Context, e *bridgev1.CloudEvent) error {
	switch e.GetType() {
	case typeAlertFiring, typeAlertResolved:
		return d.alert(ctx, e)
	}
	if strings.HasPrefix(e.GetType(), "dev.bnei.alert.") {
		return nil
	}
	if selfEcho(e) {
		slog.Debug("dispatch: the fleet bot's own event, dropped", "type", e.GetType(), "subject", e.GetSubject())
		return nil
	}
	if repo, n, ok := forge.PROf(e.GetSubject()); ok && d.cards != nil && e.GetType() == typePRClosed && botEvent(e) &&
		!e.GetReplayed() && !mergedIntoDefault(e) {
		return d.closeCard(ctx, e, repo, n)
	}
	// A character-side failure must not block resident delivery: collect it, deliver, join.
	var errs []error
	if err := d.characters(ctx, e); err != nil {
		errs = append(errs, err)
	}
	if e.GetType() == typePRClosed && !e.GetReplayed() {
		if err := d.dismissRoleProposals(ctx, e); err != nil {
			errs = append(errs, err)
		}
	}
	heads := d.route(e)
	var targets []target
	for _, h := range heads {
		targets = append(targets, target{head: h, names: names(h, e.GetSubject()), labels: names(h, e.GetSubject())})
	}
	rts, err := d.roleTargets(ctx, e, heads)
	if err != nil {
		errs = append(errs, err)
	}
	targets = append(targets, rts...)
	if len(targets) == 0 {
		slog.Debug("dispatch: no definition owns or subscribes to this event", "type", e.GetType(), "subject", e.GetSubject())
		return errors.Join(errs...)
	}
	for _, t := range targets {
		if err := d.deliver(ctx, e, t); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t.key(), err))
		}
	}
	return errors.Join(errs...)
}

// target is what an event is delivered to: a definition, or a role on the event's repo (docs/adr/0091 step 6a). Its
// key names it in dispatch_decisions, proposals and hand-offs: the definition's name, or role@repo, which nameRe
// forbids in a definition name, so no key collides.
type target struct {
	head          definitions.Head // a definition target
	role, repo    string           // a role target; repo is the repos name
	names, labels []string         // what addresses it by @mention, and by label
}

func (t target) key() string {
	if t.role != "" {
		return t.role + "@" + t.repo
	}
	return t.head.Name
}

// proposalRepo is the repo a proposal for t is filed under.
func (t target) proposalRepo() string {
	if t.role != "" {
		return t.repo
	}
	return t.head.Effective.Workspace.Repo
}

// syncedRepo is the repos name of a forge repo core has synced (not gone), "" when it has not: a foreign repo (T3)
// never wakes, the App being public (docs/adr/0075 §3-4).
func (d *Dispatcher) syncedRepo(ctx context.Context, full string) (string, error) {
	var name string
	err := d.pool.QueryRow(ctx, `SELECT name FROM repos WHERE lower(full_name) = lower($1) AND gone_since IS NULL`, full).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return name, err
}

// roleNames are what addresses a role: @dev, @reviewer, @ops, by mention only (dev and ops are common label names).
// The reviewer is also addressed as @agent-reviewer, by mention and label, for one release, unless a definition still
// routes that alias on this event (alias false): one address must not wake both.
func roleNames(role string, alias bool) (mentions, labels []string) {
	mentions = []string{role}
	if role == roles.Reviewer && alias {
		mentions, labels = append(mentions, reviewerAlias), []string{reviewerAlias}
	}
	return mentions, labels
}

// roleTargets are the roles e reaches on a repo core has synced: the roles it addresses (an owner's @mention, or a
// hand-off that @mentions one), and every role with an open bridge thread on its subject, which takes it as context.
// Nothing else is a target: no address and
// no thread is skipped, never a session.
func (d *Dispatcher) roleTargets(ctx context.Context, e *bridgev1.CloudEvent, heads []definitions.Head) ([]target, error) {
	full, _ := forge.RepoOf(e.GetSubject())
	if full == "" || e.GetReplayed() && e.GetType() != typePRClosed {
		return nil, nil
	}
	repo, err := d.syncedRepo(ctx, full)
	if err != nil || repo == "" {
		return nil, err
	}
	alias := !slices.ContainsFunc(heads, func(h definitions.Head) bool { return slices.Contains(names(h, e.GetSubject()), reviewerAlias) })
	open := map[string]bool{}
	rows, err := d.pool.Query(ctx, `SELECT role FROM sessions WHERE invoker = $1 AND definition_name IS NULL AND role IS NOT NULL
		AND repo = $2 AND lower(thread_key) = lower($3) AND archived_at IS NULL`, Client, repo, e.GetSubject())
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			rows.Close()
			return nil, err
		}
		open[r] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []target
	for _, r := range roles.Addressable {
		t := target{role: r, repo: repo}
		t.names, t.labels = roleNames(r, alias)
		if open[r] || d.addressed(e, t) {
			out = append(out, t)
		}
	}
	return out, nil
}

// addressed: e's own text addresses t (a human's forge event), or a hand-off @mentions it, from an actor the bridge
// client may claim: anyone else's address is no address (gate would refuse it), so it opens nothing and stores nothing.
func (d *Dispatcher) addressed(e *bridgev1.CloudEvent, t target) bool {
	switch {
	case !d.mayClaim(e.GetActorLogin()):
		return false
	case e.GetActor() == "human" && forge.FromForge(e.GetSource()):
		return addressesBy(e, t.names, t.labels)
	case e.GetActor() == "agent" && strings.HasPrefix(e.GetActorLogin(), "agent:"):
		return handsOffBy(e, t.key(), t.names)
	}
	return false
}

// alert: an alert waits as a proposal the owner opens as a session, or dismisses (alertProposal); Alertmanager has
// already posted it to Discord. No alert starts a session (docs/adr/0091 S2), and it never opens a thread (it is
// machine), so no definition sees it.
func (d *Dispatcher) alert(ctx context.Context, e *bridgev1.CloudEvent) error {
	if e.GetReplayed() {
		return nil
	}
	return d.alertProposal(ctx, e)
}

// route is every definition that owns or subscribes to e and that the bridge
// client may open (two-sided: the client lists it, it lists the client), and
// whose lifecycle Open's only shape fits.
func (d *Dispatcher) route(e *bridgev1.CloudEvent) []definitions.Head {
	heads, _ := d.defs.List()
	var out []definitions.Head
	for _, h := range heads {
		if h.SHA == "" {
			// Invalid at HEAD: no spec says whether it owns this event, and
			// nacking would dead-letter every event until it is fixed.
			if d.lists(h.Name) {
				slog.Warn("dispatch: a definition the bridge opens is invalid at HEAD; it receives no events", "definition", h.Name, "type", e.GetType(), "subject", e.GetSubject())
			}
			continue
		}
		if !owns(h.Effective.Owns, e) && !subscribes(h.Effective.Subscribes, e) {
			continue
		}
		cur, ok := d.defs.MayOpen(Client, h.Name)
		if !ok || !allows(cur.Effective.Lifecycle, "resident") {
			continue
		}
		out = append(out, cur)
	}
	return out
}

func (d *Dispatcher) lists(def string) bool {
	for _, c := range d.defs.Clients() {
		if c.Name == Client {
			return slices.Contains(c.Spec.Definitions, def)
		}
	}
	return false
}

func allows(l *definitions.AllowList, v string) bool { return l == nil || slices.Contains(l.Allow, v) }

// owns: every list the definition fills must match (repos, subject globs,
// type prefixes), and at least one is filled. No event names a component
// yet, so an owns listing components matches nothing.
func owns(o *definitions.Owns, e *bridgev1.CloudEvent) bool {
	if o == nil || len(o.Components) > 0 || (len(o.Repos) == 0 && len(o.Subjects) == 0 && len(o.Types) == 0) {
		return false
	}
	if len(o.Repos) > 0 {
		full, name := forge.RepoOf(e.GetSubject())
		if name == "" || !slices.ContainsFunc(o.Repos, func(r string) bool { return strings.EqualFold(r, name) || strings.EqualFold(r, full) }) {
			return false
		}
	}
	return events.SubjectMatches(o.Subjects, e.GetSubject()) && events.TypeMatches(o.Types, e.GetType())
}

// subscribes is the bridge's own filter; the loader requires its types.
func subscribes(s *definitions.Subscribes, e *bridgev1.CloudEvent) bool {
	return s != nil && len(s.Types) > 0 && events.TypeMatches(s.Types, e.GetType()) && events.SubjectMatches(s.Subjects, e.GetSubject())
}

// botEvent: a fleet bot's own forge event. The bridge tags its logins
// (BRIDGE_FORGEJO_AGENT_LOGINS: ukubi-fleet, ukubi-review) actor=agent; a
// PublishEvent hop is actor=agent too, but never from a forge source.
func botEvent(e *bridgev1.CloudEvent) bool {
	return e.GetActor() == "agent" && forge.FromForge(e.GetSource())
}

// selfEcho: a fleet bot's own forge event, never delivered (docs/adr/0082 §1):
// no self-echo, no synchronize or reopened of its own. Its close still closes
// the thread, which delivers nothing: a fleet merge closes them (§10). Any
// other close by the fleet asks the owner first. A run's result is CI's
// verdict, not the bot's action: a run an agent's push triggered names the
// bot as trigger_user, and still routes (as context; nothing it carries wakes).
func selfEcho(e *bridgev1.CloudEvent) bool {
	return botEvent(e) && e.GetType() != typePRClosed && !strings.HasPrefix(e.GetType(), typeRun)
}

// reviewerAlias addresses every per-repo reviewer, agent-reviewer-<x>, on
// its own repo: the GitHub repo its credentials name (docs/adr/0082 slice 5).
const reviewerAlias = "agent-reviewer"

// names are what address h on subject: its name, and the reviewer alias
// when h is that repo's reviewer.
func names(h definitions.Head, subject string) []string {
	out := []string{h.Name}
	if strings.HasPrefix(h.Name, reviewerAlias+"-") && h.Effective != nil {
		if full, _ := forge.RepoOf(subject); full != "" && strings.EqualFold(definitions.GitHubRepo(h.Effective.Credentials), full) {
			out = append(out, reviewerAlias)
		}
	}
	return out
}

func mentionsAny(text string, names []string) bool {
	return slices.ContainsFunc(names, func(n string) bool { return mentions(text, n) })
}

// handsOff: a PublishEvent hand-off targets h. Its text (Publish's "text")
// @mentions one of h's names, and h did not publish it: an agent never wakes
// itself, and an untargeted hand-off is context.
func handsOff(e *bridgev1.CloudEvent, h definitions.Head) bool {
	return handsOffBy(e, h.Name, names(h, e.GetSubject()))
}

// handsOffBy is handsOff for a target's key (a definition's name, or role@repo, the string a role session publishes
// under) and names.
func handsOffBy(e *bridgev1.CloudEvent, key string, names []string) bool {
	var p struct {
		Text string `json:"text"`
	}
	return e.GetActorLogin() != "agent:"+key && json.Unmarshal(e.GetData(), &p) == nil && mentionsAny(p.Text, names)
}

// addresses: the event's own text addresses one of names. A label naming it,
// set by the event's actor (the sender), or @name in what the actor wrote:
// a comment, a review, or the body of the PR or issue they opened. Not the
// issue's or PR's body under a comment, which its author wrote. Forgejo
// payloads: a review's text is review.content, and a label change is
// label_updated, for an add or a removal, with no "label" (Forgejo's
// IssueChangeLabels notifier never sets it): the PR's or issue's labels after
// the change are what the sender set. Checked against Forgejo v15.0.12:
// services/webhook/notifier.go:539-553 builds both payloads without Label, and
// every label write reloads issue.Labels before it notifies
// (models/issues/issue_label.go:117,165,208,507), which convert.ToAPIIssue
// then sends (services/convert/issue.go:66-69).
func addresses(e *bridgev1.CloudEvent, names []string) bool { return addressesBy(e, names, names) }

// addressesBy is addresses with the label names apart from the mention names (a role is addressed by mention only).
func addressesBy(e *bridgev1.CloudEvent, names, labels []string) bool {
	type labelled struct {
		Body   string
		Labels []struct{ Name string }
	}
	var p struct {
		Sender struct {
			Login string `json:"login"`
		} `json:"sender"`
		PullRequest *labelled                 `json:"pull_request"`
		Issue       *labelled                 `json:"issue"`
		Comment     *struct{ Body string }    `json:"comment"`
		Review      *struct{ Content string } `json:"review"`
	}
	if json.Unmarshal(e.GetData(), &p) != nil {
		return false
	}
	kind, action, _ := strings.Cut(strings.TrimPrefix(e.GetType(), forge.Type), ".")
	var body *string
	switch {
	case action == "label_updated":
		on := p.Issue
		if kind == "pull_request" {
			on = p.PullRequest
		}
		// ponytail: the payload does not say which label changed, so any label change while the definition's
		// label is on addresses it again. A removal of it never does. Bounded: the sender is the actor actors.allow
		// admits, and one event is one wake.
		return on != nil && p.Sender.Login == e.GetActorLogin() && slices.ContainsFunc(on.Labels, func(l struct{ Name string }) bool {
			return slices.ContainsFunc(labels, func(n string) bool { return strings.EqualFold(l.Name, n) })
		})
	case kind == "issue_comment" && p.Comment != nil:
		body = &p.Comment.Body
	case kind == "pull_request_review" && p.Review != nil:
		body = &p.Review.Content
	case kind == "pull_request" && action == "opened" && p.PullRequest != nil:
		body = &p.PullRequest.Body
	case kind == "issues" && action == "opened" && p.Issue != nil:
		body = &p.Issue.Body
	}
	return body != nil && mentionsAny(*body, names)
}

// mentions: @def in markdown, outside > quote lines, fenced and indented
// code blocks and inline code spans.
// ponytail: line-based, not a CommonMark parser. Where it errs, it errs
// toward no wake: a 4-space indented list continuation counts as code.
func mentions(text, def string) bool {
	fence := ""
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimRight(l, "\r")
		t := strings.TrimLeft(l, " ")
		if fence != "" {
			if strings.HasPrefix(t, fence) && strings.Trim(t, fence[:1]+" \t") == "" {
				fence = ""
			}
			continue
		}
		if run := fenceRun(t); run != "" {
			fence = run
			continue
		}
		if strings.HasPrefix(t, ">") || len(l)-len(t) >= 4 || strings.HasPrefix(t, "\t") {
			continue
		}
		if mentionIn(stripCodeSpans(l), def) {
			return true
		}
	}
	return false
}

// fenceRun is the opening run of a code fence (``` or ~~~, or longer).
func fenceRun(t string) string {
	for _, c := range []string{"`", "~"} {
		n := len(t) - len(strings.TrimLeft(t, c))
		if n >= 3 {
			return t[:n]
		}
	}
	return ""
}

// stripCodeSpans drops each `code` span: a backtick run up to the next run
// of the same length. An unmatched run is literal.
func stripCodeSpans(l string) string {
	var b strings.Builder
	for {
		i := strings.IndexByte(l, '`')
		if i < 0 {
			return b.String() + l
		}
		n := i + len(l[i:]) - len(strings.TrimLeft(l[i:], "`"))
		run, rest := l[i:n], l[n:]
		end := -1
		for j := 0; j < len(rest); {
			k := strings.IndexByte(rest[j:], '`')
			if k < 0 {
				break
			}
			k += j
			m := k + len(rest[k:]) - len(strings.TrimLeft(rest[k:], "`"))
			if m-k == len(run) {
				end = m
				break
			}
			j = m
		}
		if end < 0 {
			b.WriteString(l[:n])
		} else {
			b.WriteString(l[:i] + " ")
			n += end
		}
		l = l[n:]
	}
}

// mentionIn: "@def" as a whole GitHub mention, case-insensitive: not inside
// a word or address before it (a@def.com), and not a longer name or a team
// (@def-two, @def/team, @def@host) after it.
func mentionIn(l, def string) bool {
	l, at := strings.ToLower(l), "@"+def
	for i := strings.Index(l, at); i >= 0; {
		before := byte(' ')
		if i > 0 {
			before = l[i-1]
		}
		after := byte(' ')
		if j := i + len(at); j < len(l) {
			after = l[j]
		}
		if !nameByte(before) && !strings.ContainsRune("./@`", rune(before)) && !nameByte(after) && after != '/' && after != '@' {
			return true
		}
		next := strings.Index(l[i+1:], at)
		if next < 0 {
			return false
		}
		i += 1 + next
	}
	return false
}

func nameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c >= 0x80
}

type decision struct {
	wake    bool
	outcome *string
}

// decide returns the stored gate decision for (event, definition), computing
// and storing it the first time: a redelivery reuses it, since its inputs
// (the client's actors, whether the thread waits on a person) move on.
func (d *Dispatcher) decide(ctx context.Context, e *bridgev1.CloudEvent, t target) (decision, error) {
	def := t.key()
	var dec decision
	err := d.pool.QueryRow(ctx, `SELECT wake, outcome FROM dispatch_decisions WHERE source = $1 AND event_id = $2 AND definition = $3`,
		e.GetSource(), e.GetId(), def).Scan(&dec.wake, &dec.outcome)
	if err == nil {
		return dec, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return dec, err
	}
	wake, err := d.gate(ctx, e, t)
	if err != nil {
		return dec, err
	}
	err = d.pool.QueryRow(ctx, `
		INSERT INTO dispatch_decisions (source, event_id, definition, wake, thread, hops, by_agent)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (source, event_id, definition) DO UPDATE SET source = dispatch_decisions.source
		RETURNING wake, outcome`, e.GetSource(), e.GetId(), def, wake,
		e.GetSubject(), e.GetHops(), e.GetActor() == "agent").Scan(&dec.wake, &dec.outcome)
	return dec, err
}

// gate is docs/adr/0082 §1-2: only an explicit address wakes, never a
// replay, and never a thread that waits on a person, whose follow-ups are
// context. owns and subscribes only route: what they match without an
// address is context. An address is a fleet hand-off through PublishEvent
// (T1) whose text @mentions the definition, or T0's (a forge login in the bridge client's actors.allow) label
// naming the definition or @mention of it, in one of our repos. Only a live
// pod waits: an unanswered request left by a pod that is gone is closed as
// stale at the next warm (ReserveSlot), so it blocks nothing.
func (d *Dispatcher) gate(ctx context.Context, e *bridgev1.CloudEvent, t target) (bool, error) {
	def := t.key()
	if e.GetReplayed() || !d.mayClaim(e.GetActorLogin()) {
		return false, nil
	}
	switch {
	case e.GetActor() == "agent" && strings.HasPrefix(e.GetActorLogin(), "agent:"):
		if !e.GetActorTrusted() {
			return false, nil // Publish found no bridge event behind the session: a hand-off wakes only with a cause
		}
		if !handsOffBy(e, def, t.names) {
			return false, nil // untargeted, or its own: context
		}
		// ADR-0091 §4: a hand-off wakes only when its publisher's stored set lacks A, for every session.
		if ok, err := d.publisherLacksA(ctx, e); err != nil || !ok {
			return false, err
		}
		// PublishEvent's hops end at a GitHub round-trip (an agent's push
		// comes back as a fresh event), so its wakes are capped per thread.
		var n int
		if err := d.pool.QueryRow(ctx, `
			SELECT count(*) FROM dispatch_decisions
			 WHERE definition = $1 AND thread = $2 AND by_agent AND wake AND decided_at > now() - $3::interval`,
			def, e.GetSubject(), AgentWakeWindow.String()).Scan(&n); err != nil {
			return false, err
		}
		if n >= MaxAgentWakes {
			slog.Warn("dispatch: agent hand-offs reached their cap on this thread, delivering as context", "definition", def, "subject", e.GetSubject(), "wakes", n)
			return false, nil
		}
	case e.GetActor() == "human" && forge.FromForge(e.GetSource()) && addressesBy(e, t.names, t.labels):
		// Neither of the bridge's trust facts is asked: T0 addressing a stranger's
		// or a fork's PR wakes too (docs/adr/0082 §2), with only T0's bytes.
		// A foreign repo (T3) never wakes: the App is public, so anyone may
		// install it; ours are the repos core syncs (docs/adr/0075 §3-4).
		full, _ := forge.RepoOf(e.GetSubject())
		var ours bool
		if err := d.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repos WHERE lower(full_name) = lower($1) AND gone_since IS NULL)`,
			full).Scan(&ours); err != nil || !ours {
			return false, err
		}
	default:
		return false, nil
	}
	var blocked bool
	err := d.pool.QueryRow(ctx, `
		SELECT EXISTS (
		  SELECT 1 FROM sessions s JOIN transcript q ON q.session_id = s.id
		   WHERE s.invoker = $1 AND (s.definition_name = $2 OR (s.role = $5 AND s.repo = $6)) AND s.thread_key = $3 AND s.archived_at IS NULL
		     AND s.pod_phase = ANY($4)
		     AND q.type IN ('question', 'permission_request')
		     AND NOT EXISTS (SELECT 1 FROM transcript r WHERE r.session_id = q.session_id AND r.reply_to_seq = q.seq))`,
		Client, t.head.Name, e.GetSubject(), sessions.LivePhases(), t.role, t.repo).Scan(&blocked)
	return !blocked, err
}

func (d *Dispatcher) mayClaim(login string) bool {
	for _, c := range d.defs.Clients() {
		if c.Name == Client {
			return login != "" && slices.Contains(c.Spec.Actors.Allow, login)
		}
	}
	return false
}

func (d *Dispatcher) finish(ctx context.Context, e *bridgev1.CloudEvent, def, outcome string) error {
	_, err := d.pool.Exec(ctx, `UPDATE dispatch_decisions SET outcome = $4 WHERE source = $1 AND event_id = $2 AND definition = $3`,
		e.GetSource(), e.GetId(), def, outcome)
	return err
}

// deliver is one event to one definition.
func (d *Dispatcher) deliver(ctx context.Context, e *bridgev1.CloudEvent, t target) error {
	dec, err := d.decide(ctx, e, t)
	if err != nil {
		return err
	}
	if dec.outcome != nil {
		return nil // handled by an earlier delivery
	}
	actx, err := d.agents.AsClient(ctx, Client)
	if err != nil {
		return err
	}
	if e.GetType() == typePRClosed && !e.GetReplayed() {
		return d.close(ctx, actx, e, t)
	}
	msg := Render(e, dec.wake)
	req := &agentfleetv1.OpenRequest{
		Definition: t.head.Name, Role: t.role, Repo: t.repo, ThreadKey: e.GetSubject(), Message: msg,
		Wake:      dec.wake,
		Lifecycle: "resident", Visibility: "shared",
		IdempotencyKey: e.GetSource() + ":" + e.GetId() + ":" + t.key(),
		Actor:          e.GetActorLogin(), CausationId: Causation(e),
	}
	err = retryBusy(ctx, func() error {
		_, err := d.agents.Open(actx, connect.NewRequest(req))
		return err
	})
	switch {
	case err == nil:
		return d.finish(ctx, e, t.key(), "delivered")
	case errors.Is(err, agentsvc.ErrNeedsWake) && strings.HasPrefix(e.GetType(), forge.Type):
		// No open thread and no address: forge chatter nobody asked an
		// agent about, from T0 or anyone. Never a thread, never a proposal
		// (docs/adr/0082 §1); a hand-off keeps its proposal below.
		return d.finish(ctx, e, t.key(), "skipped")
	case errors.Is(err, agentsvc.ErrNeedsWake), connect.CodeOf(err) == connect.CodeResourceExhausted,
		connect.CodeOf(err) == connect.CodePermissionDenied:
		// No thread and not waking, or no slot: a person decides. (A stored
		// wake whose actor left actors.allow no longer errors: on a new thread
		// it runs AB; on an existing BC thread the lower-set rule refuses it.) Acked either way,
		// since the bridge delivers head-of-line.
		if err := d.propose(ctx, e, t, msg); err != nil {
			return err
		}
		return d.finish(ctx, e, t.key(), "proposal")
	case t.role != "" && dec.wake && (connect.CodeOf(err) == connect.CodeInvalidArgument || connect.CodeOf(err) == connect.CodeFailedPrecondition || connect.CodeOf(err) == connect.CodeNotFound):
		// A waking role Open core refuses for good (a repo not startable, a role it dropped): a retry cannot change it,
		// and a nack would dead-letter the event. A context append refused is a nack, as for a definition.
		slog.Warn("dispatch: a role open was refused, event skipped", "role", t.key(), "subject", e.GetSubject(), "error", err)
		return d.finish(ctx, e, t.key(), "skipped")
	default:
		return err
	}
}

// close ends the PR's thread, and retires a proposal for it nobody opened.
func (d *Dispatcher) close(ctx, actx context.Context, e *bridgev1.CloudEvent, t target) error {
	err := retryBusy(ctx, func() error {
		_, err := d.agents.CloseThread(actx, connect.NewRequest(&agentfleetv1.CloseThreadRequest{
			Definition: t.head.Name, Role: t.role, Repo: t.repo, ThreadKey: e.GetSubject()}))
		return err
	})
	if err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		return err
	}
	if _, err := d.props.DismissUnopened(ctx, t.proposalRepo(), proposalKey(t.key(), e.GetSubject())); err != nil {
		return err
	}
	return d.finish(ctx, e, t.key(), "closed")
}

// closeCard is docs/adr/0082 §10's "close threads" card: the fleet closed a
// PR without merging it into the default branch, so its threads stay open
// and the owner decides, in the oldest open thread on it. No thread, no
// card. A proposal for it nobody opened is retired as a close retires it.
// The transcript key makes a redelivery draft nothing new.
func (d *Dispatcher) closeCard(ctx context.Context, e *bridgev1.CloudEvent, repo string, n int64) error {
	var writer string
	err := d.pool.QueryRow(ctx, `
		SELECT id::text FROM sessions
		 WHERE invoker = $1 AND lower(thread_key) = lower($2) AND archived_at IS NULL
		 ORDER BY created_at, id LIMIT 1`, Client, e.GetSubject()).Scan(&writer)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if writer != "" {
		if _, err := d.cards.Draft(ctx, d.tr, decisions.Draft{
			SessionID: writer, From: "system", IdempotencyKey: "card:" + Causation(e),
			Ask:     fmt.Sprintf("The fleet closed %s#%d without merging it into the default branch. Close its threads?", repo, n),
			Subject: &agentfleetv1.CardSubject{Repo: repo, Kind: "pr", Number: n},
			Options: []*agentfleetv1.CardOption{
				{Label: "Close the threads", Effect: &agentfleetv1.CardEffect{Verb: "close_threads"}, Reversible: "no"},
				{Label: "Keep them open", Effect: &agentfleetv1.CardEffect{Verb: "handoff"}, Reversible: "yes"},
			},
		}); err != nil {
			return err
		}
	}
	for _, h := range d.route(e) {
		if _, err := d.props.DismissUnopened(ctx, h.Effective.Workspace.Repo, proposalKey(h.Name, e.GetSubject())); err != nil {
			return err
		}
	}
	return d.dismissRoleProposals(ctx, e)
}

// dismissRoleProposals retires the unopened proposals of every role on e's subject, as close does for a definition's
// (a role with no open thread is no target, so close never reaches it).
func (d *Dispatcher) dismissRoleProposals(ctx context.Context, e *bridgev1.CloudEvent) error {
	full, _ := forge.RepoOf(e.GetSubject())
	name, err := d.syncedRepo(ctx, full)
	if err != nil || name == "" {
		return err
	}
	for _, r := range roles.Addressable {
		if _, err := d.props.DismissUnopened(ctx, name, proposalKey(r+"@"+name, e.GetSubject())); err != nil {
			return err
		}
	}
	return nil
}

// mergedIntoDefault: the closed PR was merged into its repository's default
// branch. A field the payload lacks counts as not merged, the side that asks
// the owner.
func mergedIntoDefault(e *bridgev1.CloudEvent) bool {
	var p struct {
		PullRequest struct {
			Merged bool `json:"merged"`
			Base   struct {
				Ref string `json:"ref"`
			} `json:"base"`
		} `json:"pull_request"`
		Repository struct {
			DefaultBranch string `json:"default_branch"`
		} `json:"repository"`
	}
	if json.Unmarshal(e.GetData(), &p) != nil {
		return false
	}
	return p.PullRequest.Merged && p.PullRequest.Base.Ref != "" && p.PullRequest.Base.Ref == p.Repository.DefaultBranch
}

func proposalKey(def, thread string) string { return "event:" + def + ":" + thread }

// errBusy: Open or CloseThread kept answering Aborted (the thread's lock is
// held, say by an admin's open warming a pod, or every Open slot is taken)
// until Handle's deadline. The event is left unsettled, never nacked.
var errBusy = errors.New("the thread stayed busy")

// retryBusy calls f again while it answers Aborted, every BusyRetry, until
// ctx ends.
func retryBusy(ctx context.Context, f func() error) error {
	for {
		err := f()
		if connect.CodeOf(err) != connect.CodeAborted {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %v", errBusy, err)
		case <-time.After(BusyRetry):
		}
	}
}

// propose files the event as a proposal for the definition's thread, one per
// thread while it stands: a later event folds into it, so nothing is lost
// while it waits, and opening it delivers them all.
func (d *Dispatcher) propose(ctx context.Context, e *bridgev1.CloudEvent, t target, text string) error {
	repo, key := t.proposalRepo(), proposalKey(t.key(), e.GetSubject())
	title := truncate(fmt.Sprintf("%s: %s on %s", t.key(), oneLine(strings.TrimPrefix(e.GetType(), "dev.bnei.")), oneLine(e.GetSubject())), 100)
	payload, _ := json.Marshal(map[string]any{
		"seq": e.GetSeq(), "source": e.GetSource(), "id": e.GetId(), "type": e.GetType(), "subject": e.GetSubject(),
		"actor": e.GetActor(), "actor_login": e.GetActorLogin(), "actor_trusted": e.GetActorTrusted(), "thread_owned": e.GetThreadOwned(),
	})
	_, created, err := d.props.CreateEvent(ctx, repo, key, title, text, string(payload), proposals.Event{
		Definition: t.key(), ThreadKey: e.GetSubject(), CausationID: Causation(e),
	})
	if err != nil || created {
		return err
	}
	folded, err := d.props.FoldEvent(ctx, repo, key, marker(e), text, e.GetActorTrusted() && e.GetActor() != "agent")
	if err != nil {
		return err
	}
	if !folded {
		// A proposal stands for this thread but was opened, into a session
		// that is still live and yet refused this event: retry.
		return fmt.Errorf("a proposal for %s stands and cannot take this event", e.GetSubject())
	}
	return nil
}

// Causation is the event's identity as a session's causation_id: its id is
// unique only per source.
func Causation(e *bridgev1.CloudEvent) string { return e.GetSource() + ":" + e.GetId() }

func marker(e *bridgev1.CloudEvent) string { return "[bridge event " + oneLine(Causation(e)) + "]" }

// maxQuoted bounds what Render quotes from an event's own text; maxMessage
// keeps an opened proposal's body under Open's 64 KiB.
const (
	maxQuoted  = 16 << 10
	maxMessage = 63 << 10
)

// Render is the message an event delivers: its envelope, then what a person
// wrote in it (a PR's or issue's title and body, a comment, a review), never
// the whole webhook payload. A waking message on an unowned subject (a
// stranger's or a fork's) leaves out the subject's own title, which its
// author wrote: it holds the addresser's bytes plus references (the url),
// and the agent reads the rest as context (docs/adr/0082 §2). Deterministic
// for one stored decision, since it is part of Open's request identity.
func Render(e *bridgev1.CloudEvent, wake bool) string {
	var b strings.Builder
	trust := "trusted"
	if !e.GetActorTrusted() {
		trust = "untrusted"
	}
	fmt.Fprintf(&b, "%s\ntype: %s\nsubject: %s\nactor: %s (%s, %s)\n", marker(e), oneLine(e.GetType()), oneLine(e.GetSubject()),
		oneLine(e.GetActorLogin()), oneLine(e.GetActor()), trust)
	line := func(label, v string) { fmt.Fprintf(&b, "%s: %s\n", label, oneLine(truncate(v, 500))) }
	if strings.HasPrefix(e.GetType(), "dev.bnei.agent.") {
		var ag struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(e.GetData(), &ag) == nil && ag.Text != "" {
			b.WriteString("\ntext:\n" + quoted(ag.Text) + "\n")
			return b.String()
		}
	}
	if !strings.HasPrefix(e.GetType(), forge.Type) {
		if len(e.GetData()) > 0 {
			b.WriteString("\ndata:\n" + quoted(string(e.GetData())) + "\n")
		}
		return b.String()
	}
	type subject struct {
		Title   string `json:"title"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
		Labels  []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	var gh struct {
		PullRequest *subject `json:"pull_request"`
		Issue       *subject `json:"issue"`
		Comment     *struct {
			Body    string `json:"body"`
			HTMLURL string `json:"html_url"`
		} `json:"comment"`
		Review *struct {
			Body string `json:"content"`
		} `json:"review"`
		Run *struct {
			Title   string `json:"title"`
			Status  string `json:"status"`
			HTMLURL string `json:"html_url"`
		} `json:"run"`
	}
	_ = json.Unmarshal(e.GetData(), &gh)
	quote := func(label, s string) {
		if s != "" {
			b.WriteString("\n" + label + ":\n" + quoted(s) + "\n")
		}
	}
	// The kind, not what the payload happens to carry: a comment's payload
	// holds its issue, a review's its PR.
	kind, action, _ := strings.Cut(strings.TrimPrefix(e.GetType(), forge.Type), ".")
	// The subject's title is its author's: in a waking message only when the
	// thread is ours (thread_owned), or on opened, where the author is the
	// actor (docs/adr/0082 §2, §12).
	subjectText := !wake || e.GetThreadOwned() || action == "opened"
	// A label change carries the labels after it, not the one that changed (addresses).
	label := func(s *subject) {
		if action == "label_updated" {
			var ns []string
			for _, l := range s.Labels {
				ns = append(ns, l.Name)
			}
			line("labels", strings.Join(ns, ", "))
		}
	}
	switch {
	case kind == "issue_comment" && gh.Comment != nil:
		if gh.Issue != nil && subjectText {
			line("on", gh.Issue.Title)
		}
		line("url", gh.Comment.HTMLURL)
		quote("comment", gh.Comment.Body)
	case kind == "pull_request_review" && gh.Review != nil:
		if gh.PullRequest != nil {
			if subjectText {
				line("on", gh.PullRequest.Title)
			}
			line("url", gh.PullRequest.HTMLURL) // a Forgejo review carries no url of its own
		}
		line("state", action)
		quote("review", gh.Review.Body)
	case kind == "pull_request" && gh.PullRequest != nil:
		if subjectText {
			line("title", gh.PullRequest.Title)
		}
		line("url", gh.PullRequest.HTMLURL)
		label(gh.PullRequest)
		if action == "opened" {
			quote("description", gh.PullRequest.Body)
		}
	case kind == "issues" && gh.Issue != nil:
		if subjectText {
			line("title", gh.Issue.Title)
		}
		line("url", gh.Issue.HTMLURL)
		label(gh.Issue)
		if action == "opened" {
			quote("description", gh.Issue.Body)
		}
	case kind == "action_run" && gh.Run != nil:
		if subjectText {
			line("title", gh.Run.Title)
		}
		line("url", gh.Run.HTMLURL)
		line("status", gh.Run.Status)
	}
	return b.String()
}

// oneLine keeps an envelope field on its line: no field, wherever it came
// from, can start a line of its own that passes for the envelope, or reorder
// or hide part of one with bidi or zero-width characters.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r < 0x20 || r == 0x7f || r == '\u2028' || r == '\u2029' || r == '\u0085':
			return ' '
		case r == '\u061c' || r == '\u200e' || r == '\u200f' || (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069'),
			(r >= '\u200b' && r <= '\u200d') || r == '\u2060' || r == '\ufeff':
			return -1
		}
		return r
	}, truncate(s, 512))
}

// quoted is text someone wrote, bounded and indented: no line of it can pass
// for the envelope (a planted "[bridge event …]" or "actor: … trusted").
func quoted(s string) string {
	return "> " + strings.ReplaceAll(truncate(s, maxQuoted), "\n", "\n> ")
}

// truncate also makes s storable: Postgres text takes no NUL and only valid
// UTF-8, and a comment can decode to either, or be cut inside a rune.
func truncate(s string, n int) string {
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "\uFFFD")
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…[truncated]"
}

// proposalWakeSet is the set an opened proposal wakes with (ADR-0091 §4): BC only when the filed event's actor was
// trusted and not an agent; anything else, or a payload that does not say, AB. The admin's click is the gate, not trust.
func proposalWakeSet(payload string) string {
	var pl struct {
		Actor        string `json:"actor"`
		ActorLogin   string `json:"actor_login"`
		ActorTrusted bool   `json:"actor_trusted"`
	}
	if json.Unmarshal([]byte(payload), &pl) != nil || !pl.ActorTrusted ||
		pl.Actor == "agent" || strings.HasPrefix(pl.Actor, "agent:") || strings.HasPrefix(pl.ActorLogin, "agent:") {
		return sessions.TrustSetFor(sessions.TierUntrusted)
	}
	return sessions.TrustFor(sessions.TierFleet)
}

// OpenProposal opens an event proposal as the admin who clicked it
// (docs/adr/0078 §5): the definition's thread, through the bridge client's
// Open, waking, with the proposal's causation. The key carries the
// body's hash and the admin, both part of the request: a retry after more
// events folded in, or another admin's click after a failed attempt, is a new
// request rather than a refused one. The dashboard marks the proposal opened
// only while its body is the one delivered (proposals.OpenIfBody).
func OpenProposal(ctx context.Context, agents Agents, p *proposals.Proposal, adminSub string) (string, error) {
	if p.Event == nil {
		return "", errors.New("not an event proposal")
	}
	sum := sha256.Sum256([]byte(p.Body + "\x00" + adminSub))
	req := &agentfleetv1.OpenRequest{
		Definition: p.Event.Definition, ThreadKey: p.Event.ThreadKey, Message: truncate(p.Body, maxMessage),
		Lifecycle: "resident", Visibility: "shared",
		IdempotencyKey: "proposal:" + p.ID + ":" + hex.EncodeToString(sum[:8]), CausationId: p.Event.CausationID,
	}
	// role@repo: a role proposal opens a role thread (a definition's name never holds an @).
	if role, repo, ok := strings.Cut(p.Event.Definition, "@"); ok {
		req.Definition, req.Role, req.Repo = "", role, repo
	}
	res, err := agents.OpenAsAdmin(ctx, Client, adminSub, proposalWakeSet(p.Payload), req)
	if err != nil {
		return "", err
	}
	return res.GetThreadId(), nil
}

// characters appends e to each started standing character that owns or subscribes to it, only when e is T1
// (docs/adr/0084 §5, docs/adr/0086 §2): a trusted PublishEvent hand-off that names the character, from a session
// whose stored set lacks A. Anything else never reaches a character: an untrusted type, a human or GitHub event, an
// unaddressed or unverified publish. The loader's refusal of untrusted subscriptions is not the check.
//
// ponytail: the entry carries no causation, so the character's own publish about it is unvouched (untrusted
// downstream) until a later slice records one.
func (d *Dispatcher) characters(ctx context.Context, e *bridgev1.CloudEvent) error {
	if d.tr == nil || d.warm == nil {
		return nil
	}
	heads, _ := d.defs.List()
	var errs []error
	for _, h := range heads {
		if h.SHA == "" || h.Effective == nil || h.Effective.Lifecycle == nil || !slices.Contains(h.Effective.Lifecycle.Allow, sessions.Standing) ||
			(!owns(h.Effective.Owns, e) && !subscribes(h.Effective.Subscribes, e)) {
			continue
		}
		ok, err := d.t1(ctx, e, h)
		if err == nil && ok {
			var id string
			err = d.pool.QueryRow(ctx, `SELECT id::text FROM sessions WHERE lifecycle = 'standing' AND definition_name = $1
				AND stopped_at IS NULL AND archived_at IS NULL`, h.Name).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				continue // not started: nothing to deliver to
			}
			if err == nil {
				err = d.appendWarm(ctx, id, e)
			}
		} else if err == nil {
			slog.Debug("dispatch: not T1, never delivered to a character", "definition", h.Name, "type", e.GetType())
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", h.Name, err))
		}
	}
	// A characters row owns and subscribes to nothing: it is reached only by a hand-off that @mentions it, by the
	// same T1 rule (docs/adr/0091 step 6b-2).
	rows, err := d.pool.Query(ctx, `SELECT id::text, character FROM sessions WHERE lifecycle = 'standing' AND character IS NOT NULL
		AND stopped_at IS NULL AND archived_at IS NULL`)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	type charRow struct{ id, name string }
	var started []charRow
	for rows.Next() {
		var r charRow
		if err := rows.Scan(&r.id, &r.name); err != nil {
			rows.Close()
			return errors.Join(append(errs, err)...)
		}
		started = append(started, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, r := range started {
		if !handsOffBy(e, r.name, []string{r.name}) {
			continue
		}
		ok, err := d.t1By(ctx, e)
		if err == nil && ok {
			err = d.appendWarm(ctx, r.id, e)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.name, err))
		}
	}
	return errors.Join(errs...)
}

// appendWarm warms the character BEFORE appending and holds the release until the append lands: a pod's resume
// cursor is MAX(seq)+1, so an entry appended to a cold character would sit below it and never be read. A failed
// warm is an error (nack), never a silent drop.
func (d *Dispatcher) appendWarm(ctx context.Context, id string, e *bridgev1.CloudEvent) error {
	_, release, err := d.warm(ctx, id)
	defer release()
	if err != nil {
		return fmt.Errorf("warm character: %w", err)
	}
	_, err = d.tr.Append(ctx, id, "session", Render(e, true), "discussion", "event:"+Causation(e))
	return err
}

// t1: e is a hand-off from a session whose stored trust set lacks A.
func (d *Dispatcher) t1(ctx context.Context, e *bridgev1.CloudEvent, h definitions.Head) (bool, error) {
	if !handsOff(e, h) {
		return false, nil
	}
	return d.t1By(ctx, e)
}

// t1By is t1 without the target's own hand-off check, which the caller has made.
func (d *Dispatcher) t1By(ctx context.Context, e *bridgev1.CloudEvent) (bool, error) {
	// Alerts never get here: Handle files them before any delivery.
	if e.GetReplayed() || e.GetSource() != d.source || e.GetActor() != "agent" || !strings.HasPrefix(e.GetActorLogin(), "agent:") || !e.GetActorTrusted() {
		return false, nil
	}
	return d.publisherLacksA(ctx, e)
}

// publisherLacksA: e was published by a session whose stored set lacks A (ADR-0091 §4), the one rule behind both a
// hand-off's wake (gate) and a standing character's delivery (t1).
func (d *Dispatcher) publisherLacksA(ctx context.Context, e *bridgev1.CloudEvent) (bool, error) {
	var set string
	err := d.pool.QueryRow(ctx, `SELECT s.trust_set FROM published_events p JOIN sessions s ON s.id = p.session_id
		WHERE p.event_id = $1`, e.GetId()).Scan(&set)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // no known publisher: nothing vouches for it
	}
	return err == nil && !sessions.HoldsTrust(set, "A"), err
}
