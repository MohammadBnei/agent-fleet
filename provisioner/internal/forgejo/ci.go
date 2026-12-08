package forgejo

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/MohammadBnei/agent-fleet/provisioner/internal/forge"
)

var _ forge.CI = (*Client)(nil)

const (
	maxLogBytes = 64 << 10
	ciLimit     = 30
)

var (
	nameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	// refRe is a commit sha or a branch name without a slash: one path segment, escaped again on use.
	refRe     = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	plainRe   = regexp.MustCompile(`^[A-Za-z0-9 ._/:()#-]{0,100}$`)
	hostRe    = regexp.MustCompile(`^[A-Za-z0-9.:-]{1,253}$`)
	pullRefRe = regexp.MustCompile(`(?:^|/)pull/([0-9]{1,9})(?:/|$)`)
)

// dotted reports a name that is only dots: "." and ".." would be cleaned by Forgejo's router.
func dotted(s string) bool { return strings.Trim(s, ".") == "" }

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

type runJSON struct {
	ID          int64   `json:"id"`
	Name        string  `json:"name"`
	Path        string  `json:"path"`
	Event       string  `json:"event"`
	Status      string  `json:"status"`
	Conclusion  string  `json:"conclusion"`
	HeadSHA     string  `json:"head_sha"`
	HeadBranch  string  `json:"head_branch"`
	Ref         string  `json:"ref"`
	PrettyRef   string  `json:"prettyref"`
	Title       string  `json:"display_title"`
	CreatedAt   string  `json:"created_at"`
	StartedAt   string  `json:"started_at"`
	TriggerUser userRef `json:"trigger_user"`
	TriggerActr userRef `json:"trigger_actor"`
	Actor       userRef `json:"actor"`
}

// triggerTrusted: every user the run names (trigger user, trigger actor, actor) is trusted and at least one is
// named; for a pull request event the PR's author and its head repo's owner must be too. Fail closed: a pull
// request event whose PR cannot be found is untrusted.
func (c *Client) triggerTrusted(ctx context.Context, tok, owner, name string, r runJSON) (login string, ok bool) {
	users := []userRef{r.TriggerUser, r.TriggerActr, r.Actor}
	ok = false
	for _, u := range users {
		if u.Login == "" && u.OriginalAuthor == "" {
			continue
		}
		if !c.trusted(u.Login, u.OriginalAuthor) {
			return forge.Untrusted, false
		}
		ok, login = true, u.Login
	}
	if !ok {
		return forge.Untrusted, false
	}
	if strings.HasPrefix(r.Event, "pull_request") {
		var n string
		for _, s := range []string{r.Ref, r.PrettyRef, r.HeadBranch} {
			if m := pullRefRe.FindStringSubmatch(s); m != nil {
				n = m[1]
				break
			}
		}
		if n == "" {
			return login, false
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
		if err := c.call(ctx, tok, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls/%s", owner, name, n), nil, &pr); err != nil {
			return login, false
		}
		if !c.trusted(pr.User.Login, pr.OriginalAuthor) || pr.Head.Repo == nil || !c.IsTrusted(pr.Head.Repo.Owner.Login) {
			return login, false
		}
	}
	return login, true
}

func (c *Client) getRun(ctx context.Context, tok, owner, name string, id int64) (runJSON, error) {
	var r runJSON
	err := c.call(ctx, tok, http.MethodGet, fmt.Sprintf("/repos/%s/%s/actions/runs/%d", owner, name, id), nil, &r)
	return r, err
}

// ReadCI answers forge_ci with the read token. Every URL is built here from validated names and integers, never
// from a caller's string, so no path can be passed through (Forgejo cleans dot-segments, the vault does not).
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
	switch q.Kind {
	case "runs":
		var res struct {
			Runs []runJSON `json:"workflow_runs"`
		}
		if err := c.call(ctx, tok, http.MethodGet, fmt.Sprintf("%s/actions/runs?limit=%d", base, ciLimit), nil, &res); err != nil {
			return out, err
		}
		for _, r := range res.Runs {
			login, ok := c.triggerTrusted(ctx, tok, owner, name, r)
			run := forge.CIRun{ID: r.ID, Status: plain(r.Status), Conclusion: plain(r.Conclusion), Event: plain(r.Event), HeadSHA: plain(r.HeadSHA),
				Created: plain(firstNonEmpty(r.CreatedAt, r.StartedAt)), TriggerUser: login, Title: forge.Withheld, Workflow: forge.Withheld}
			if !ok {
				run.TriggerUser = forge.Untrusted
			} else {
				run.Title, run.Workflow = r.Title, firstNonEmpty(r.Name, r.Path)
			}
			out.Runs = append(out.Runs, run)
		}
	case "jobs":
		if q.RunID <= 0 {
			return out, fmt.Errorf("run_id is required: %w", forge.ErrRefused)
		}
		r, err := c.getRun(ctx, tok, owner, name, q.RunID)
		if err != nil {
			return out, err
		}
		_, trusted := c.triggerTrusted(ctx, tok, owner, name, r)
		var res struct {
			Jobs []struct {
				ID         int64  `json:"id"`
				Name       string `json:"name"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
			} `json:"jobs"`
		}
		if err := c.call(ctx, tok, http.MethodGet, fmt.Sprintf("%s/actions/runs/%d/jobs", base, q.RunID), nil, &res); err != nil {
			return out, err
		}
		for _, j := range res.Jobs {
			job := forge.CIJob{ID: j.ID, Status: plain(j.Status), Conclusion: plain(j.Conclusion), Name: forge.Withheld}
			if trusted {
				job.Name = j.Name
			}
			out.Jobs = append(out.Jobs, job)
		}
	case "log":
		if q.JobID <= 0 {
			return out, fmt.Errorf("job_id is required: %w", forge.ErrRefused)
		}
		var job struct {
			RunID int64 `json:"run_id"`
		}
		if err := c.call(ctx, tok, http.MethodGet, fmt.Sprintf("%s/actions/jobs/%d", base, q.JobID), nil, &job); err != nil {
			return out, err
		}
		if job.RunID <= 0 {
			out.Log = forge.Withheld // the job names no run to judge: fail closed
			return out, nil
		}
		r, err := c.getRun(ctx, tok, owner, name, job.RunID)
		if err != nil {
			return out, err
		}
		if _, ok := c.triggerTrusted(ctx, tok, owner, name, r); !ok {
			out.Log = forge.Withheld
			return out, nil
		}
		b, err := c.callRaw(ctx, tok, fmt.Sprintf("%s/actions/jobs/%d/logs", base, q.JobID))
		if err != nil {
			return out, err
		}
		out.Log = tail(b, maxLogBytes)
	case "statuses":
		if !refRe.MatchString(q.Ref) || dotted(q.Ref) {
			return out, fmt.Errorf("ref %q: a commit sha or a branch name without a slash: %w", q.Ref, forge.ErrRefused)
		}
		var res []struct {
			Context     string  `json:"context"`
			Status      string  `json:"status"`
			State       string  `json:"state"`
			TargetURL   string  `json:"target_url"`
			Description string  `json:"description"`
			Creator     userRef `json:"creator"`
		}
		if err := c.call(ctx, tok, http.MethodGet, fmt.Sprintf("%s/commits/%s/statuses?limit=%d", base, url.PathEscape(q.Ref), ciLimit), nil, &res); err != nil {
			return out, err
		}
		for _, s := range res {
			st := forge.CIStatus{Context: plain(s.Context), State: plain(firstNonEmpty(s.Status, s.State)), Description: forge.Withheld, Creator: c.who(s.Creator.Login, s.Creator.OriginalAuthor)}
			if u, err := url.Parse(s.TargetURL); err == nil && hostRe.MatchString(u.Host) {
				st.TargetHost = u.Host
			}
			if c.trusted(s.Creator.Login, s.Creator.OriginalAuthor) {
				st.Description = s.Description
			}
			out.Statuses = append(out.Statuses, st)
		}
	default:
		return out, fmt.Errorf("kind %q: want runs, jobs, log or statuses: %w", q.Kind, forge.ErrRefused)
	}
	return out, nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// tail is the last max bytes of b, starting on a rune boundary, with a note when it cut.
func tail(b []byte, max int) string {
	if len(b) <= max {
		return string(b)
	}
	b = b[len(b)-max:]
	for len(b) > 0 && !utf8.RuneStart(b[0]) {
		b = b[1:]
	}
	return "[log cut: the last 64 KB]\n" + string(b)
}

// callRaw GETs a plain-text body with the token. Errors carry the path and status, never the body.
func (c *Client) callRaw(ctx context.Context, tok, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+"/api/v1"+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "token "+tok)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return nil, &forge.StatusError{Status: resp.StatusCode, Msg: fmt.Sprintf("forgejo: GET %s: %d", path, resp.StatusCode)}
	}
	var buf bytes.Buffer
	_, err = io.Copy(&buf, io.LimitReader(resp.Body, 16<<20))
	return buf.Bytes(), err
}
