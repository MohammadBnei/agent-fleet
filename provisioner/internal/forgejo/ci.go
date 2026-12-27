package forgejo

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/MohammadBnei/agent-fleet/provisioner/internal/forge"
)

var _ forge.CI = (*Client)(nil)

const (
	ciLimit = 30
	// maxRunsBody bounds the runs listing, which Forgejo does not page (limit is ignored: a repo with 786 runs
	// answers all of them, each with its webhook payload). Read as a stream, never held.
	maxRunsBody = 64 << 20
)

var (
	nameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	// refRe is a commit sha or a branch name: slash-separated segments (fleet/fix-x), each checked by validRef.
	refRe   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}(/[A-Za-z0-9_.-]{1,100}){0,3}$`)
	plainRe = regexp.MustCompile(`^[A-Za-z0-9 ._/:()#-]{0,100}$`)
	hostRe  = regexp.MustCompile(`^[A-Za-z0-9.:-]{1,253}$`)
	prNumRe = regexp.MustCompile(`^#([0-9]{1,9})$`)
)

// dotted reports a name that is only dots: "." and ".." would be cleaned by Forgejo's router.
func dotted(s string) bool { return strings.Trim(s, ".") == "" }

// validRef accepts a sha or a branch name; no segment may be only dots (a "../" would be cleaned by the router).
func validRef(s string) bool {
	return refRe.MatchString(s) && !slices.ContainsFunc(strings.Split(s, "/"), dotted)
}

// validName guards every path segment built from a caller's string.
func validName(s string) bool { return nameRe.MatchString(s) && !dotted(s) }

// plain is s when it is short and made of ordinary characters, else the marker: a value only a CI system sets
// (a status context, a state) still never carries a sentence.
func plain(s string) string {
	// ponytail: a heuristic, not a boundary: at most five words of ordinary characters. A context like
	// "workflow / job (push)" fits; a sentence does not. The boundary is withholding free text, which this is not.
	if plainRe.MatchString(s) && strings.Count(s, " ") <= 4 {
		return s
	}
	return forge.Withheld
}

type userRef struct {
	Login          string `json:"login"`
	OriginalAuthor string `json:"original_author"`
}

// runJSON is Forgejo's ActionRun, the keys this tool may read. It has no field for event_payload (the full
// webhook payload, with PR bodies and comments): the decoder skips it and it can never be passed on.
type runJSON struct {
	ID           int64           `json:"id"`
	Index        int64           `json:"index_in_repo"` // the number in a status's /actions/runs/N URL
	Event        string          `json:"event"`
	TriggerEvent string          `json:"trigger_event"`
	Status       string          `json:"status"`
	CommitSHA    string          `json:"commit_sha"`
	Title        string          `json:"title"`
	PrettyRef    string          `json:"prettyref"`
	WorkflowID   string          `json:"workflow_id"`
	IsForkPull   bool            `json:"is_fork_pull_request"`
	Created      json.RawMessage `json:"created"`
	Started      json.RawMessage `json:"started"`
	TriggerUser  userRef         `json:"trigger_user"`
}

// rawText is a JSON string or number as text ("" for null or anything else).
func rawText(r json.RawMessage) string {
	var v any
	if json.Unmarshal(r, &v) != nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return fmt.Sprintf("%.0f", x)
	}
	return ""
}

func (r runJSON) isPull() bool {
	return strings.HasPrefix(r.Event, "pull_request") || strings.HasPrefix(r.TriggerEvent, "pull_request")
}

// runTrust decides, per run, whether the person-written fields (title, workflow) may be shown. Fail closed.
type runTrust struct {
	c           *Client
	tok         string
	owner, name string
	pulls       map[string]bool // PR number -> author and head repo owner trusted
}

// shownEvents are the events whose title may be shown at all. Any other (issue_comment, issues, release and the rest
// carry text a stranger can write while the trigger user looks trusted) is withheld.
var shownEvents = []string{"push", "schedule", "workflow_dispatch"}

// trusted: the event is allow-listed, the trigger user is trusted, the run is not a fork pull request, and for a pull
// request event the PR's author and its head repo's owner are too (the number is the run's prettyref, "#509"; a PR
// not found withholds). A push run's title is the head commit message: after the owner rebase-merges an outsider's PR
// it is the outsider's text, and the merge vouches for it (docs/adr/0065 amendment).
func (t *runTrust) trusted(ctx context.Context, r runJSON) bool {
	if r.IsForkPull || !t.c.trusted(r.TriggerUser.Login, r.TriggerUser.OriginalAuthor) {
		return false
	}
	if !r.isPull() {
		return slices.Contains(shownEvents, r.Event) && slices.Contains(shownEvents, r.TriggerEvent)
	}
	m := prNumRe.FindStringSubmatch(r.PrettyRef)
	if m == nil {
		return false
	}
	if v, ok := t.pulls[m[1]]; ok {
		return v
	}
	var pr struct {
		OriginalAuthor string `json:"original_author"`
		User           struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			Repo *struct {
				Owner struct {
					Login string `json:"login"`
				} `json:"owner"`
			} `json:"repo"`
		} `json:"head"`
	}
	ok := t.c.call(ctx, t.tok, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls/%s", t.owner, t.name, m[1]), nil, &pr) == nil &&
		t.c.trusted(pr.User.Login, pr.OriginalAuthor) && pr.Head.Repo != nil && t.c.IsTrusted(pr.Head.Repo.Owner.Login)
	t.pulls[m[1]] = ok
	return ok
}

func (t *runTrust) show(ctx context.Context, r runJSON) forge.CIRun {
	run := forge.CIRun{ID: r.ID, Status: plain(r.Status), Event: plain(r.Event), HeadSHA: plain(r.CommitSHA),
		Created: plain(rawText(r.Created)), TriggerUser: forge.Untrusted, Title: forge.Withheld, Workflow: forge.Withheld}
	if t.trusted(ctx, r) {
		run.TriggerUser, run.Title, run.Workflow = r.TriggerUser.Login, r.Title, r.WorkflowID
	}
	return run
}

// ReadCI answers forge_ci with the read token. Every URL is built here from validated names and integers, never
// from a caller's string, so no path can be passed through (Forgejo cleans dot-segments, the vault does not).
// This Forgejo has no jobs or job-log API (the jobs path answers 404), so only runs and statuses exist.
func (c *Client) ReadCI(ctx context.Context, owner, name string, q forge.CIQuery) (forge.CIResult, error) {
	var out forge.CIResult
	if err := c.checkRepo(ctx, owner, name); err != nil {
		return out, err
	}
	tok, err := c.token(ReadTokenKey)
	if err != nil {
		return out, err
	}
	base := fmt.Sprintf("/repos/%s/%s", owner, name)
	trust := &runTrust{c: c, tok: tok, owner: owner, name: name, pulls: map[string]bool{}}
	switch q.Kind {
	case "runs":
		var runs []runJSON
		err := c.eachRun(ctx, tok, base, func(r runJSON) {
			runs = append(runs, r)
			if len(runs) >= 4*ciLimit {
				runs = newest(runs)
			}
		})
		if err != nil {
			return out, err
		}
		bySHA := map[string][]runStatus{} // a commit's statuses, read once, only for a run that says success
		for _, r := range newest(runs) {
			shown := trust.show(ctx, r)
			if r.Status == "success" && !r.isPull() { // only a push can be passed over; a pull request's run costs no request
				shown.Status = c.runVerdict(ctx, tok, base, owner, name, r, bySHA)
			}
			out.Runs = append(out.Runs, shown)
		}
	case "statuses":
		if !validRef(q.Ref) {
			return out, fmt.Errorf("ref %q: a commit sha or a branch name: %w", q.Ref, forge.ErrRefused)
		}
		var res []struct {
			Context     string  `json:"context"`
			Status      string  `json:"status"`
			TargetURL   string  `json:"target_url"`
			Description string  `json:"description"`
			Creator     userRef `json:"creator"`
		}
		if err := c.call(ctx, tok, http.MethodGet, fmt.Sprintf("%s/commits/%s/statuses?limit=%d", base, url.PathEscape(q.Ref), ciLimit), nil, &res); err != nil {
			return out, err
		}
		// Forgejo Actions statuses have no creator; the run their target_url names decides trust, as for the runs kind.
		runURL := regexp.MustCompile("^/" + regexp.QuoteMeta(owner+"/"+name) + "/actions/runs/([0-9]+)/jobs/[0-9]+$")
		var byIndex map[string]runJSON // read once, only if a status needs it
		runOf := func(target string) (runJSON, bool) {
			m := runURL.FindStringSubmatch(target)
			if m == nil {
				return runJSON{}, false
			}
			if byIndex == nil {
				byIndex = map[string]runJSON{}
				_ = c.eachRun(ctx, tok, base, func(r runJSON) { byIndex[fmt.Sprint(r.Index)] = r }) // an error leaves it withheld
			}
			r, ok := byIndex[m[1]]
			return r, ok
		}
		for _, s := range res {
			st := forge.CIStatus{Context: forge.Withheld, State: plain(s.Status), Description: forge.Withheld, Creator: c.who(s.Creator.Login, s.Creator.OriginalAuthor)}
			// A relative target_url (a run of this forge) has no host: nothing to show.
			if u, err := url.Parse(s.TargetURL); err == nil && hostRe.MatchString(u.Host) {
				st.TargetHost = u.Host
			}
			shown := c.trusted(s.Creator.Login, s.Creator.OriginalAuthor)
			if s.Creator.Login == "" && s.Creator.OriginalAuthor == "" {
				r, ok := runOf(s.TargetURL)
				shown = ok && trust.trusted(ctx, r)
			}
			if shown {
				st.Context, st.Description = s.Context, s.Description
			}
			out.Statuses = append(out.Statuses, st)
		}
	default:
		return out, fmt.Errorf("kind %q: want runs or statuses: %w", q.Kind, forge.ErrRefused)
	}
	return out, nil
}

// eachRun streams the repo's whole runs listing, one run at a time. ponytail: limit and page are sent but this
// Forgejo ignores them; the stream is read whole (bounded). Page it server-side if Forgejo ever honours them.
func (c *Client) eachRun(ctx context.Context, tok, base string, each func(runJSON)) error {
	return c.stream(ctx, tok, fmt.Sprintf("%s/actions/runs?limit=%d&page=1", base, ciLimit), func(dec *json.Decoder) error {
		return decodeRuns(dec, each)
	})
}

// newest keeps the ciLimit highest ids, newest first.
func newest(runs []runJSON) []runJSON {
	slices.SortFunc(runs, func(a, b runJSON) int { return int(b.ID - a.ID) })
	if len(runs) > ciLimit {
		runs = runs[:ciLimit]
	}
	return runs
}

// decodeRuns walks {"total_count":..., "workflow_runs":[...]} one run at a time.
func decodeRuns(dec *json.Decoder, each func(runJSON)) error {
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return fmt.Errorf("forgejo: runs: not an object")
	}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return err
		}
		if k != "workflow_runs" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return err
			}
			continue
		}
		if t, err := dec.Token(); err != nil || t != json.Delim('[') {
			return fmt.Errorf("forgejo: runs: workflow_runs is not a list")
		}
		for dec.More() {
			var r runJSON
			if err := dec.Decode(&r); err != nil {
				return err
			}
			each(r)
		}
		if _, err := dec.Token(); err != nil {
			return err
		}
	}
	return nil
}

// stream GETs path with the token and hands the body, capped at maxRunsBody, to fn as a JSON decoder.
func (c *Client) stream(ctx context.Context, tok, path string, fn func(*json.Decoder) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+"/api/v1"+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "token "+tok)
	req.Header.Set("Accept", "application/json")
	hc := *c.HTTP
	hc.Timeout = 60 * time.Second // the whole listing is read
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	p := strings.SplitN(path, "?", 2)[0]
	if resp.StatusCode/100 != 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return &forge.StatusError{Status: resp.StatusCode, Msg: fmt.Sprintf("forgejo: GET %s: %d", p, resp.StatusCode)}
	}
	return fn(json.NewDecoder(io.LimitReader(resp.Body, maxRunsBody)))
}
