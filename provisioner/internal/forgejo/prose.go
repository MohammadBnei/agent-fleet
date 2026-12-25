package forgejo

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/MohammadBnei/agent-fleet/provisioner/internal/forge"
)

var _ forge.Prose = (*Client)(nil)

// IsTrusted reports whether login's prose may reach an agent: FORGEJO_TRUSTED_LOGINS
// plus the fleet's own bot users (ukubi-fleet, ukubi-review). The one place that list is named.
func (c *Client) IsTrusted(login string) bool {
	return strings.EqualFold(login, FleetLogin) || strings.EqualFold(login, ReviewLogin) ||
		slices.ContainsFunc(c.Trusted, func(l string) bool { return strings.EqualFold(l, login) })
}

// trusted: the author is trusted and the item was not migrated. A migrated item's user is whoever ran the import
// and its real author is original_author, which this does not vouch for, so any original_author withholds.
func (c *Client) trusted(login, original string) bool {
	return original == "" && c.IsTrusted(login)
}

// who is the login shown for an author: the login if trusted, else "untrusted".
func (c *Client) who(login, original string) string {
	if c.trusted(login, original) {
		return login
	}
	return forge.Untrusted
}

// text is s when its author is trusted, else the withheld marker.
func (c *Client) text(login, original, s string) string {
	if c.trusted(login, original) {
		return s
	}
	return forge.Withheld
}

type issueJSON struct {
	Number         int64  `json:"number"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	State          string `json:"state"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
	OriginalAuthor string `json:"original_author"`
	User           struct {
		Login string `json:"login"`
	} `json:"user"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	PullRequest *struct{} `json:"pull_request"`
}

func (c *Client) item(i issueJSON, body bool) forge.Item {
	it := forge.Item{Number: i.Number, Title: c.text(i.User.Login, i.OriginalAuthor, i.Title), Author: c.who(i.User.Login, i.OriginalAuthor), State: i.State,
		Created: plain(i.CreatedAt), Updated: plain(i.UpdatedAt)}
	for _, l := range i.Labels {
		it.Labels = append(it.Labels, l.Name)
	}
	if body {
		it.Body = c.text(i.User.Login, i.OriginalAuthor, i.Body)
	}
	return it
}

// checkKind returns the plural kind: the singular (issue, pull) is accepted too.
func checkKind(kind string) (string, error) {
	switch kind {
	case "issue", "pull":
		kind += "s"
	}
	if kind != "pulls" && kind != "issues" {
		return "", fmt.Errorf("kind %q: want pulls or issues: %w", kind, forge.ErrRefused)
	}
	return kind, nil
}

// ListItems lists issues or pulls of a fleet repo with the write token (server-side only; the read token lacks read:issue): number, author, state and labels
// always, the title only for a trusted author. Forgejo serves pulls through its issues listing (type=pulls).
func (c *Client) ListItems(ctx context.Context, owner, name, kind, state string) ([]forge.Item, error) {
	kind, err := checkKind(kind)
	if err != nil {
		return nil, err
	}
	if !slices.Contains([]string{"open", "closed", "all"}, state) {
		return nil, fmt.Errorf("state %q: want open, closed or all: %w", state, forge.ErrRefused)
	}
	if err := c.checkRepo(ctx, owner, name); err != nil {
		return nil, err
	}
	tok, err := c.token(WriteTokenKey) // ukubi-fleet's write token: the read token lacks read:issue; it never leaves the provisioner
	if err != nil {
		return nil, err
	}
	var raw []issueJSON
	q := fmt.Sprintf("/repos/%s/%s/issues?type=%s&state=%s&limit=%d", owner, name, kind, state, perPage)
	if err := c.call(ctx, tok, http.MethodGet, q, nil, &raw); err != nil {
		return nil, err
	}
	out := make([]forge.Item, 0, len(raw))
	for _, i := range raw {
		out = append(out, c.item(i, false))
	}
	return out, nil
}

// getItem fetches one issue or PR, refusing a kind mismatch.
func (c *Client) getItem(ctx context.Context, tok, owner, name, kind string, n int64) (issueJSON, error) {
	var i issueJSON
	if err := c.call(ctx, tok, http.MethodGet, fmt.Sprintf("/repos/%s/%s/issues/%d", owner, name, n), nil, &i); err != nil {
		return i, err
	}
	if kind != "" && (i.PullRequest != nil) != (kind == "pulls") {
		return i, fmt.Errorf("%s/%s#%d is not in %s: %w", owner, name, n, kind, forge.ErrRefused)
	}
	return i, nil
}

// ReadItem returns one item with its comments (the first page). Each prose field, the item's title and body and
// every comment body, is withheld unless its own author is trusted.
func (c *Client) ReadItem(ctx context.Context, owner, name, kind string, n int64) (forge.Item, error) {
	kind, err := checkKind(kind)
	if err != nil {
		return forge.Item{}, err
	}
	if err := c.checkRepo(ctx, owner, name); err != nil {
		return forge.Item{}, err
	}
	tok, err := c.token(WriteTokenKey)
	if err != nil {
		return forge.Item{}, err
	}
	i, err := c.getItem(ctx, tok, owner, name, kind, n)
	if err != nil {
		return forge.Item{}, err
	}
	it := c.item(i, true)
	var cs []struct {
		Body           string `json:"body"`
		OriginalAuthor string `json:"original_author"`
		User           struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := c.call(ctx, tok, http.MethodGet, fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, name, n), nil, &cs); err != nil {
		return forge.Item{}, err
	}
	for _, x := range cs {
		it.Comments = append(it.Comments, forge.Comment{Author: c.who(x.User.Login, x.OriginalAuthor), Body: c.text(x.User.Login, x.OriginalAuthor, x.Body)})
	}
	return it, nil
}

// CommentItem comments as ukubi-fleet on an issue or PR, refused unless its author is trusted: a comment is an
// answer to the thread, and the agent must not be steered into a thread it was never allowed to read.
func (c *Client) CommentItem(ctx context.Context, owner, name string, n int64, body string) (string, error) {
	if err := c.checkRepo(ctx, owner, name); err != nil {
		return "", err
	}
	// The write token reads too: the read token has no read:issue scope (owner ruling 2026-12-13).
	wtok, err := c.token(WriteTokenKey)
	if err != nil {
		return "", err
	}
	i, err := c.getItem(ctx, wtok, owner, name, "", n)
	if err != nil {
		return "", err
	}
	if !c.trusted(i.User.Login, i.OriginalAuthor) {
		return "", fmt.Errorf("%s/%s#%d is by an untrusted author: %w", owner, name, n, forge.ErrRefused)
	}
	if i.PullRequest != nil {
		// A trusted PR author is not enough: the head may be a fork whose owner is not (a PR opened for someone
		// else, or from a repo that has since been deleted). Both refuse.
		var pr struct {
			Head struct {
				Repo *struct {
					Owner struct {
						Login string `json:"login"`
					} `json:"owner"`
				} `json:"repo"`
			} `json:"head"`
		}
		if err := c.call(ctx, wtok, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, name, n), nil, &pr); err != nil {
			return "", err
		}
		if pr.Head.Repo == nil || !c.IsTrusted(pr.Head.Repo.Owner.Login) {
			return "", fmt.Errorf("%s/%s#%d has an untrusted head repo: %w", owner, name, n, forge.ErrRefused)
		}
	}
	var out struct {
		HTMLURL string `json:"html_url"`
	}
	if err := c.call(ctx, wtok, http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, name, n), map[string]any{"body": body}, &out); err != nil {
		return "", err
	}
	return out.HTMLURL, nil
}

// checkRepo: the names are plain path segments, and the repo is one of the fleet's.
func (c *Client) checkRepo(ctx context.Context, owner, name string) error {
	if !validName(owner) || !validName(name) {
		return fmt.Errorf("repo %q/%q: %w", owner, name, forge.ErrRefused)
	}
	_, err := c.repo(ctx, owner, name)
	return err
}
