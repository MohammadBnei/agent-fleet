package forgejo

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Forgejo calls a run of a commit that main has moved past "success" when its "fresh" job found a newer commit and
// every other job was skipped or did nothing. Nothing was checked, and "success" would say the build went well.
// The rule (ukubi-game 826): a successful run with a job whose status context has "/ fresh (", and in which no
// other job took uncheckedSeconds or more, checked nothing. Skipped jobs and "Successful in 0s" to "4s" are no check.
const (
	uncheckedSeconds = 5
	// StatusNotChecked replaces a run's "success" when it checked nothing; the land reads any word it does not know
	// as it is and does not count it as well.
	StatusNotChecked = "not checked, a newer one was"
	// StatusNotKnown replaces "success" when the run's statuses cannot be read: whether it checked anything is not known.
	StatusNotKnown = "not known whether it checked anything"
	// statusPage is how many statuses one commit is read for; a full page may be cut, so it is not trusted.
	statusPage = 50
)

var (
	freshRe   = regexp.MustCompile(`/ fresh \(`)
	secondsRe = regexp.MustCompile(`^Successful in (?:(\d+)m)?(\d+)s$`)
)

type runStatus struct {
	Context     string `json:"context"`
	Status      string `json:"status"`
	TargetURL   string `json:"target_url"`
	Description string `json:"description"`
}

// checkedNothing reads one run's statuses (those whose target_url names the run's index) and answers whether it
// checked nothing. known is false when the run owns no status at all: it cannot be told.
func checkedNothing(statuses []runStatus, owner, name string, index int64) (nothing, known bool) {
	prefix := fmt.Sprintf("/%s/%s/actions/runs/%d/jobs/", owner, name, index)
	fresh := false
	for _, s := range statuses {
		path := s.TargetURL
		if u, err := url.Parse(s.TargetURL); err == nil {
			path = u.Path
		}
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		known = true
		if freshRe.MatchString(s.Context) {
			fresh = true
			continue
		}
		if s.Description == "Has been skipped" {
			continue
		}
		if m := secondsRe.FindStringSubmatch(s.Description); m != nil && m[1] == "" {
			if n, _ := strconv.Atoi(m[2]); n < uncheckedSeconds {
				continue
			}
		}
		return false, true
	}
	return fresh, known
}

// runVerdict is the status word to show for a run whose Forgejo status is "success": the same word when it checked
// something, StatusNotChecked when it checked nothing, StatusNotKnown when its statuses cannot be read.
func (c *Client) runVerdict(ctx context.Context, tok, base, owner, name string, r runJSON, bySHA map[string][]runStatus) string {
	sts, ok := bySHA[r.CommitSHA]
	if !ok {
		if !validRef(r.CommitSHA) {
			return StatusNotKnown
		}
		if err := c.call(ctx, tok, http.MethodGet, fmt.Sprintf("%s/commits/%s/statuses?limit=%d", base, url.PathEscape(r.CommitSHA), statusPage), nil, &sts); err != nil || len(sts) >= statusPage {
			sts = nil // unreadable, or possibly cut: not known
		}
		bySHA[r.CommitSHA] = sts
	}
	nothing, known := checkedNothing(sts, owner, name, r.Index)
	switch {
	case sts == nil || !known:
		return StatusNotKnown
	case nothing:
		return StatusNotChecked
	}
	return "success"
}
