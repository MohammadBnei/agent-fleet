package forgejo

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Forgejo calls a run of a commit that main has moved past "success" when its "fresh" job finds a newer commit and the
// jobs behind it are skipped. Nothing was checked, and "success" would say the build went well. The rule (ukubi-game
// 826, last form): among the statuses that belong to the run, one has "/ fresh (" in its context, and one with
// "/ test (" or "/ guard (" in its context has the description "Has been skipped", the forge's own word. No clock is
// involved (the rule rests on the job names of one repository, "test" and "guard" behind "fresh"; another shape stays
// "success", as before, so renaming those jobs there silently ends this), and "all the others were skipped" is never true: a job that only calls others says "Successful in 0s",
// while one skipped job is not enough, an ordinary deploy skips two of its own.
const (
	// StatusNotChecked replaces a run's "success" when it checked nothing; the land reads any word it does not know
	// as it is and does not count it as well.
	StatusNotChecked = "not checked, a newer one was"
	// StatusNotKnown replaces "success" when the run's statuses cannot be read: whether it checked anything is not known.
	StatusNotKnown = "not known whether it checked anything"
)

var (
	freshRe  = regexp.MustCompile(`/ fresh \(`)
	behindRe = regexp.MustCompile(`/ (test|guard) \(`)
)

const skipped = "Has been skipped"

type runStatus struct {
	Context     string `json:"context"`
	Status      string `json:"status"`
	TargetURL   string `json:"target_url"`
	Description string `json:"description"`
}

// checkedNothing reads one run's statuses (those whose target_url names the run's index) and answers whether it
// Forgejo answers every row of the commit whatever limit says, and a row is a change of state (pending, running,
// done), not a job, so a job has several; page is never sent, since page 2 cuts. The rule only needs a row to exist.
// checked nothing. known is false when the run owns no status at all: it cannot be told.
func checkedNothing(statuses []runStatus, owner, name string, index int64) (nothing, known bool) {
	prefix := fmt.Sprintf("/%s/%s/actions/runs/%d/jobs/", owner, name, index)
	fresh, behindSkipped := false, false
	for _, s := range statuses {
		path := s.TargetURL
		if u, err := url.Parse(s.TargetURL); err == nil {
			path = u.Path
		}
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		known = true
		switch {
		case freshRe.MatchString(s.Context):
			fresh = true
		case behindRe.MatchString(s.Context) && s.Description == skipped:
			behindSkipped = true
		}
	}
	return fresh && behindSkipped, known
}

// runVerdict is the status word to show for a run whose Forgejo status is "success": the same word when it checked
// something, StatusNotChecked when it checked nothing, StatusNotKnown when its statuses cannot be read.
func (c *Client) runVerdict(ctx context.Context, tok, base, owner, name string, r runJSON, bySHA map[string][]runStatus) string {
	sts, ok := bySHA[r.CommitSHA]
	if !ok {
		if !validRef(r.CommitSHA) {
			return StatusNotKnown
		}
		if err := c.call(ctx, tok, http.MethodGet, fmt.Sprintf("%s/commits/%s/statuses", base, url.PathEscape(r.CommitSHA)), nil, &sts); err != nil {
			sts = nil // unreadable (a cut body fails to decode): not known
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
