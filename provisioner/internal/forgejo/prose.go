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

// text is s when author is trusted, else the withheld marker.
func (c *Client) text(author, s string) string {
	if c.IsTrusted(author) {
		return s
	}
	return forge.Withheld(author)
}

type issueJSON struct {
	Number int64  `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	State  string `json:"state"`
	User   struct {
		Login string `json:"login"`
	} `json:"user"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	PullRequest *struct{} `json:"pull_request"`
}

func (c *Client) item(i issueJSON, body bool) forge.Item {
	it := forge.Item{Number: i.Number, Title: c.text(i.User.Login, i.Title), Author: i.User.Login, State: i.State}
	for _, l := range i.Labels {
		it.Labels = append(it.Labels, l.Name)
	}
	if body {
		it.Body = c.text(i.User.Login, i.Body)
	}
	return it
}

func checkKind(kind string) error {
	if kind != "pulls" && kind != "issues" {
		return fmt.Errorf("kind %q: want pulls or issues: %w", kind, forge.ErrRefused)
	}
	return nil
}

// ListItems lists issues or pulls of a fleet repo with the read token: number, author, state and labels
// always, the title only for a trusted author. Forgejo serves pulls through its issues listing (type=pulls).
func (c *Client) ListItems(ctx context.Context, owner, name, kind, state string) ([]forge.Item, error) {
	if err := checkKind(kind); err != nil {
		return nil, err
	}
	if !slices.Contains([]string{"open", "closed", "all"}, state) {
		return nil, fmt.Errorf("state %q: want open, closed or all: %w", state, forge.ErrRefused)
	}
	if _, err := c.repo(ctx, owner, name); err != nil {
		return nil, err
	}
	tok, err := c.token(ReadTokenKey)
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
	if err := checkKind(kind); err != nil {
		return forge.Item{}, err
	}
	if _, err := c.repo(ctx, owner, name); err != nil {
		return forge.Item{}, err
	}
	tok, err := c.token(ReadTokenKey)
	if err != nil {
		return forge.Item{}, err
	}
	i, err := c.getItem(ctx, tok, owner, name, kind, n)
	if err != nil {
		return forge.Item{}, err
	}
	it := c.item(i, true)
	var cs []struct {
		Body string `json:"body"`
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := c.call(ctx, tok, http.MethodGet, fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, name, n), nil, &cs); err != nil {
		return forge.Item{}, err
	}
	for _, x := range cs {
		it.Comments = append(it.Comments, forge.Comment{Author: x.User.Login, Body: c.text(x.User.Login, x.Body)})
	}
	return it, nil
}

// CommentItem comments as ukubi-fleet on an issue or PR, refused unless its author is trusted: a comment is an
// answer to the thread, and the agent must not be steered into a thread it was never allowed to read.
func (c *Client) CommentItem(ctx context.Context, owner, name string, n int64, body string) (string, error) {
	if _, err := c.repo(ctx, owner, name); err != nil {
		return "", err
	}
	rtok, err := c.token(ReadTokenKey)
	if err != nil {
		return "", err
	}
	i, err := c.getItem(ctx, rtok, owner, name, "", n)
	if err != nil {
		return "", err
	}
	if !c.IsTrusted(i.User.Login) {
		return "", fmt.Errorf("%s/%s#%d is by %s, not a trusted author: %w", owner, name, n, i.User.Login, forge.ErrRefused)
	}
	wtok, err := c.token(WriteTokenKey)
	if err != nil {
		return "", err
	}
	var out struct {
		HTMLURL string `json:"html_url"`
	}
	if err := c.call(ctx, wtok, http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, name, n), map[string]any{"body": body}, &out); err != nil {
		return "", err
	}
	return out.HTMLURL, nil
}
