package decisions

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/MohammadBnei/agent-fleet/core/internal/forge"
	"github.com/MohammadBnei/agent-fleet/core/internal/transcript"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

var (
	// ErrCardBudget: the writer's definition drafted CardBudget cards in the
	// last CardWindow; this one is refused. Core's own cards are exempt.
	ErrCardBudget = errors.New("card budget spent")
	// ErrExpired and ErrStale: the card is past its expiry, or a newer card
	// on the same subject replaced it; for a question, permission or plan,
	// core ended its single-shot run past limits.answerTimeout, or on a moved
	// definition (docs/adr/0070 §6). Nothing was done.
	ErrExpired = errors.New("decision expired")
	ErrStale   = errors.New("decision stale")
	// ErrNotOwner: a reply to a card that a human did not write.
	ErrNotOwner = errors.New("only the owner answers a card")
	// ErrNotDelivered: Answer recorded the owner's answer, and returned its
	// seq alongside this error, but the writer cannot resume to read it
	// (swept, or its definition changed): docs/adr/0082 §5's "not delivered".
	ErrNotDelivered = errors.New("not delivered: the writer cannot resume")
)

// ErrCannotResume marks a warm refusal that no retry or operator can undo:
// the session is swept or archived, or its definition is gone or changed.
// Only that makes a card's hand-off "not delivered"; every other refusal (a
// definition momentarily invalid, a provisioner mid-rollout) leaves the card
// open to answer again.
var ErrCannotResume = errors.New("the session cannot resume")

// CannotResume marks err as ErrCannotResume, keeping its words.
func CannotResume(err error) error { return cannotResume{err} }

type cannotResume struct{ error }

func (c cannotResume) Unwrap() []error { return []error{c.error, ErrCannotResume} }

// NotDelivered is the ErrNotDelivered Answer returns, with the warm's own words
// (swept, definition changed) as Reason, so a caller need not parse them back out.
type NotDelivered struct{ Reason string }

func (e *NotDelivered) Error() string { return ErrNotDelivered.Error() + ": " + e.Reason }
func (e *NotDelivered) Unwrap() error { return ErrNotDelivered }

// Tunables; tests shrink them.
var (
	// CardTTL: an unanswered card turns expired, no action, after this.
	CardTTL = 7 * 24 * time.Hour
	// CardBudget agent cards per definition, or per role@repo for a role session, within CardWindow.
	CardBudget = 10
	CardWindow = 24 * time.Hour
)

// Draft is a card as its writer says it. Draft fills the rest: option ids,
// the subject's url; the hook fills drafted_by (from From), the writer's
// definition and expires_at.
type Draft struct {
	SessionID string
	// "agent" (CoreService.DraftCard) or "system" (core's own cards).
	From           string
	IdempotencyKey string
	Ask            string
	Subject        *agentfleetv1.CardSubject
	Options        []*agentfleetv1.CardOption
	WriteOwn       bool
}

// Draft validates d, appends it as a CARD entry in its session's transcript
// and returns the decision the append made. A retry with the same
// IdempotencyKey returns the first draft's decision. The hook refuses a
// draft over budget (ErrCardBudget); anything that does not fit a card is
// ErrInvalid.
func (s *Store) Draft(ctx context.Context, tr transcript.Store, d Draft) (Record, error) {
	if d.From != "agent" && d.From != "system" {
		return Record{}, fmt.Errorf("%w: a card is drafted by an agent or by core", ErrInvalid)
	}
	// A raise is the owner's call on a plan core filed (docs/adr/0091 §4): no agent drafts one for itself or anyone.
	if d.From == "agent" {
		for _, o := range d.Options {
			if v := o.GetEffect().GetVerb(); v == VerbRaiseTrust || v == VerbRaiseBudget {
				return Record{}, fmt.Errorf("%w: only core files a card with a %s option", ErrInvalid, v)
			}
		}
	}
	c := proto.Clone(&agentfleetv1.Card{Ask: d.Ask, Subject: d.Subject, Options: d.Options, WriteOwn: d.WriteOwn}).(*agentfleetv1.Card)
	if _, err := normalize(c); err != nil {
		return Record{}, err
	}
	text, err := protojson.Marshal(c)
	if err != nil {
		return Record{}, err
	}
	seq, err := tr.Append(ctx, d.SessionID, d.From, string(text), "card", d.IdempotencyKey)
	if err != nil {
		return Record{}, err
	}
	// Append hands back whatever entry already holds the key, so a key
	// reused from a message or a question is refused, not passed off as
	// this card.
	r, err := s.Request(ctx, d.SessionID, seq)
	if errors.Is(err, ErrNotFound) || err == nil && r.Kind != Card {
		return Record{}, fmt.Errorf("%w: idempotency key %q already names another entry", ErrInvalid, d.IdempotencyKey)
	}
	return r, err
}

// ExpireCards turns every open card past its expiry to expired and returns
// how many it turned. An answer is refused past expiry whether or not this
// ran (OnAppend); it is what moves the row for WatchDecisions.
func (s *Store) ExpireCards(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE decisions SET state = 'expired', version = nextval('decisions_version_seq')
		 WHERE kind = 'card' AND state = 'open' AND expires_at <= now()`)
	if err != nil {
		return 0, fmt.Errorf("expire cards: %w", err)
	}
	return tag.RowsAffected(), nil
}

var sessionID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

var groupKey = regexp.MustCompile(`^[0-9a-f]{16}$`)

var repoName = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// normalize checks c against docs/adr/0082 §5's card and fills what core
// owns: the option ids and the subject's url. It clears what the hook sets
// (expires_at, writer_definition, drafted_by) and returns the subject in
// thread-key form, the repo lowercased.
func normalize(c *agentfleetv1.Card) (string, error) {
	bad := func(format string, a ...any) (string, error) {
		return "", fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, a...)...)
	}
	if err := text("ask", c.GetAsk(), maxAsk, true); err != nil {
		return "", err
	}
	sub := c.GetSubject()
	if sub == nil {
		return bad("a card needs a subject")
	}
	var key string
	if sub.GetKind() == "character" {
		// ADR-0084 §9, amendment A6: a character's budget card. The subject is the character's definition name, in
		// name; a card made before that field had it in repo, which is still read. New cards write name only.
		name := sub.GetName()
		if name == "" {
			name = sub.GetRepo()
		}
		if !characterName.MatchString(name) || (sub.GetRepo() != "" && sub.GetRepo() != name) || sub.GetNumber() != 0 || sub.GetGroupKey() != "" {
			return bad("a character subject is its definition name alone")
		}
		sub.Name, sub.Repo = name, ""
		key = "character/" + name
	} else if sub.GetKind() == "session" {
		// ADR-0091 §4: the raise_trust card is its session's own, so no other card on the repo can supersede it.
		// Core files it; the session id is in name, the thread key is session/<id>.
		if !sessionID.MatchString(sub.GetName()) || sub.GetRepo() != "" || sub.GetNumber() != 0 || sub.GetGroupKey() != "" {
			return bad("a session subject is a session id alone")
		}
		key = "session/" + sub.GetName()
	} else if sub.GetKind() == "alert_group" {
		// docs/adr/0086 §4: a responder's alert group has no forge subject. The key is core's, 16 hex.
		if !groupKey.MatchString(sub.GetGroupKey()) || sub.GetRepo() != "" || sub.GetNumber() != 0 || sub.GetName() != "" {
			return bad("an alert_group subject is its group_key alone, 16 lowercase hex")
		}
		key = "alert/" + sub.GetGroupKey()
	} else {
		if sub.GetName() != "" {
			return bad("subject.name is for a character subject only")
		}
		repo := sub.GetRepo()
		owner, name, _ := strings.Cut(repo, "/")
		if !repoName.MatchString(repo) || owner == "." || owner == ".." || name == "." || name == ".." {
			return bad("subject.repo %q is not owner/name", repo)
		}
		n := strconv.FormatInt(sub.GetNumber(), 10)
		key = "forge/" + strings.ToLower(repo)
		switch sub.GetKind() {
		case "pr", "issue", "alert":
			if sub.GetNumber() <= 0 {
				return bad("a %s subject needs its number", sub.GetKind())
			}
			key += "/" + sub.GetKind() + "/" + n
		case "repo":
			if sub.GetNumber() != 0 {
				return bad("a repo subject has no number")
			}
		default:
			return bad(`subject.kind must be "pr", "issue", "alert" or "repo"`)
		}
		sub.Url = map[string]string{
			"pr":    forge.URL + "/" + repo + "/pulls/" + n,
			"issue": forge.URL + "/" + repo + "/issues/" + n,
			"repo":  forge.URL + "/" + repo,
		}[sub.GetKind()]

	}

	opts := c.GetOptions()
	if len(opts) < 2 || len(opts) > 3 {
		return bad("a card has two or three options")
	}
	recommended := 0
	for i, o := range opts {
		if o == nil {
			return bad("option %d is empty", i+1)
		}
		if err := text("option label", o.GetLabel(), 80, false); err != nil {
			return "", err
		}
		switch o.GetReversible() {
		case "yes", "partial", "no":
		default:
			return bad(`option %d: reversible must be "yes", "partial" or "no"`, i+1)
		}
		switch o.GetEffect().GetVerb() {
		case "handoff", "close_threads":
			// Not a core verb: a payload and hash an agent sent are never kept.
			o.GetEffect().Payload, o.GetEffect().PayloadHash = "", ""
			if o.GetEffect().GetVerb() == "handoff" {
				break
			}
			if k := sub.GetKind(); k != "pr" && k != "issue" {
				return bad("option %d: close_threads needs a pr or issue subject", i+1)
			}
			if o.GetReversible() != "no" {
				return bad(`option %d: close_threads is reversible "no"`, i+1)
			}
		case VerbCatalogue, VerbOpenPR, VerbOpenSession, VerbExecutorStep, VerbRaiseBudget, VerbRaiseTrust:
			if err := bindEffect(o.GetEffect()); err != nil {
				return "", err
			}
		default:
			return bad(`option %d: effect.verb must be "handoff", "close_threads", "catalogue", "open_pr", "open_session", "raise_budget" or "raise_trust"`, i+1)
		}
		if o.GetRecommended() {
			recommended++
		}
		o.Id = strconv.Itoa(i + 1)
	}
	if recommended > 1 {
		return bad("at most one option is recommended")
	}
	c.ExpiresAt, c.WriterDefinition, c.DraftedBy, c.Detail = "", "", "", ""
	return key, nil
}

// text checks one of a card's agent-written strings: not blank, at most max
// characters, and no control or format character (bidi overrides, zero-width
// marks) that could make the console show something other than what it
// stores. The ask may break lines.
func text(field, s string, max int, newlines bool) error {
	if !utf8.ValidString(s) || strings.TrimSpace(s) == "" || utf8.RuneCountInString(s) > max {
		return fmt.Errorf("%w: %s must be 1 to %d characters", ErrInvalid, field, max)
	}
	for _, r := range s {
		if (r != '\n' || !newlines) && (unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r)) {
			return fmt.Errorf("%w: %s holds a control or format character (U+%04X)", ErrInvalid, field, r)
		}
	}
	return nil
}

// cardLock is the advisory lock every card draft takes, in the two-key form
// so it never meets the transcript's per-session hashtext(id) locks: class
// 82 (docs/adr/0082), key 0.
//
// ponytail: one fleet-wide lock, fine at ten cards a day per definition;
// lock per definition (budget) and per subject (supersede) if drafts queue.
const cardLock = `SELECT pg_advisory_xact_lock(82, 0)`

// budgetKeySQL is whose card budget a session spends: its definition, or role@repo for a role session, NULL for a
// console session (docs/adr/0091 §5). The count in onCard writes the same expression with the table alias.
const budgetKeySQL = `COALESCE(definition_name, character, role || '@' || repo)`

// onCard is OnAppend's card branch. It trusts nothing the entry says beyond
// the card itself: only an agent or core writes one, it is checked again as
// Draft checked it, and who drafted it, for which definition, and when it
// expires come from the entry and the session. Under cardLock, so that two
// drafts can neither both pass the budget nor both stay open on one subject:
// an agent's draft past CardBudget fails the append, and the open card on
// the same subject turns stale.
func onCard(ctx context.Context, tx pgx.Tx, sessionID string, e transcript.Entry) error {
	draftedBy := map[string]string{"agent": "agent", "system": "core"}[e.From]
	if draftedBy == "" {
		return fmt.Errorf("%w: a card is written by an agent or by core, not %q", ErrInvalid, e.From)
	}
	var c agentfleetv1.Card
	if err := protojson.Unmarshal([]byte(e.Text), &c); err != nil {
		return fmt.Errorf("%w: a card: %v", ErrInvalid, err)
	}
	subject, err := normalize(&c)
	if err != nil {
		return err
	}
	if k := c.GetSubject().GetKind(); (k == "alert_group" || k == "character" || k == "session") && draftedBy != "core" {
		return fmt.Errorf("%w: only core files an %s card", ErrInvalid, k)
	}
	if _, err := tx.Exec(ctx, cardLock); err != nil {
		return fmt.Errorf("card lock: %w", err)
	}
	var def, budgetKey *string
	var trust string
	if err := tx.QueryRow(ctx, `SELECT definition_name, `+budgetKeySQL+`, trust_set FROM sessions WHERE id = $1`, sessionID).Scan(&def, &budgetKey, &trust); err != nil {
		return fmt.Errorf("card writer: %w", err)
	}
	if err := checkCoreVerbs(&c, draftedBy, trust); err != nil {
		return err
	}
	if draftedBy == "agent" {
		var n int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM decisions d JOIN sessions s ON s.id = d.session_id
			 WHERE d.kind = 'card' AND COALESCE(s.definition_name, s.character, s.role || '@' || s.repo) IS NOT DISTINCT FROM $1
			   AND d.created_at > now() - $2::interval
			   AND d.payload ->> 'draftedBy' IS DISTINCT FROM 'core'`,
			budgetKey, CardWindow.String()).Scan(&n); err != nil {
			return fmt.Errorf("card budget: %w", err)
		}
		if n >= CardBudget {
			return fmt.Errorf("%w: %d cards in the last %s", ErrCardBudget, n, CardWindow)
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE decisions SET state = 'stale', version = nextval('decisions_version_seq')
		 WHERE kind = 'card' AND state = 'open' AND lower(subject) = lower($1)`, subject); err != nil {
		return fmt.Errorf("supersede card: %w", err)
	}
	expires := time.Now().UTC().Add(CardTTL).Truncate(time.Second)
	c.ExpiresAt, c.DraftedBy = expires.Format(time.RFC3339), draftedBy
	if def != nil {
		c.WriterDefinition = *def
	}
	payload, err := protojson.Marshal(&c)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO decisions (session_id, request_seq, kind, ask, payload, subject, expires_at)
		VALUES ($1, $2, 'card', $3, $4::jsonb, $5, $6)`,
		sessionID, e.Seq, clip(c.GetAsk(), maxAsk), string(payload), subject, expires)
	return err
}

// checkCoreVerbs: a card carrying a core-run verb is core's own (docs/adr/0086 §4), and open_pr
// only for a B.C writer: a session that holds A never files one.
func checkCoreVerbs(c *agentfleetv1.Card, draftedBy, trust string) error {
	for _, o := range c.GetOptions() {
		v := o.GetEffect().GetVerb()
		switch {
		case !IsCoreVerb(v):
		case draftedBy != "core":
			return fmt.Errorf("%w: only core files a card with a %s option", ErrInvalid, v)
		case v == VerbOpenPR && trust != "BC":
			return fmt.Errorf("%w: open_pr needs a B.C writer, this one holds %q", ErrInvalid, trust)
		}
	}
	return nil
}

// cardReply refuses a reply to a card that would not answer it: one a human
// did not write (ErrNotOwner), or one to a card that is stale or past its
// expiry. A reply to anything else, or to a card already closed otherwise,
// is left to OnAppend's ordinary path. FOR UPDATE: ExpireCards or a
// supersede cannot move the row between this read and the answer.
func cardReply(ctx context.Context, tx pgx.Tx, sessionID string, e transcript.Entry) error {
	var state string
	var past bool
	err := tx.QueryRow(ctx, `
		SELECT state, COALESCE(expires_at <= now(), false) FROM decisions
		 WHERE session_id = $1 AND request_seq = $2 AND kind = 'card' FOR UPDATE`,
		sessionID, *e.ReplyTo).Scan(&state, &past)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("card reply: %w", err)
	case e.From != "human":
		return ErrNotOwner
	case state == Stale:
		return ErrStale
	case state == Expired, state == Open && past:
		return ErrExpired
	}
	return nil
}
