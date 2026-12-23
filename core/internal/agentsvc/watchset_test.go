package agentsvc

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

func fastPoll(t *testing.T, every time.Duration) {
	t.Helper()
	old := setPoll
	setPoll = every
	t.Cleanup(func() { setPoll = old })
}

func TestWatchSet(t *testing.T) {
	type set = map[string]string // name -> state
	type frame struct{ changed, removed []string }
	for name, tc := range map[string]struct {
		reads []set
		want  []frame
	}{
		"an empty baseline is sent": {[]set{{}, {}}, []frame{{}}},
		"a quiet poll sends nothing": {
			[]set{{"a": "idle"}, {"a": "idle"}, {"a": "working"}},
			[]frame{{changed: []string{"a=idle"}}, {changed: []string{"a=working"}}},
		},
		"a row that left is named once": {
			[]set{{"a": "idle", "b": "idle", "c": "idle"}, {"b": "idle"}, {"b": "idle"}},
			[]frame{{changed: []string{"a=idle", "b=idle", "c=idle"}}, {removed: []string{"a", "c"}}},
		},
		"a row that came back is sent again": {
			[]set{{"a": "idle"}, {}, {"a": "idle"}},
			[]frame{{changed: []string{"a=idle"}}, {removed: []string{"a"}}, {changed: []string{"a=idle"}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fastPoll(t, time.Millisecond)
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			read := func(context.Context) ([]*agentfleetv1.Character, error) {
				if len(tc.reads) == 0 {
					stop()
					return nil, nil
				}
				var out []*agentfleetv1.Character
				for name, state := range tc.reads[0] {
					out = append(out, &agentfleetv1.Character{Name: name, State: state})
				}
				tc.reads = tc.reads[1:]
				return out, nil
			}
			var got []frame
			err := watchSet(ctx, (*agentfleetv1.Character).GetName, read, func(changed []*agentfleetv1.Character, removed []string) error {
				f := frame{removed: removed}
				for _, r := range changed {
					f.changed = append(f.changed, r.GetName()+"="+r.GetState())
				}
				slices.Sort(f.changed)
				got = append(got, f)
				return nil
			})
			if err != nil || !slices.EqualFunc(got, tc.want, func(a, b frame) bool {
				return slices.Equal(a.changed, b.changed) && slices.Equal(a.removed, b.removed)
			}) {
				t.Errorf("frames %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// A reader that takes long misses the states in between and never gets an old one late: nothing is read, so nothing
// is queued, while its send blocks.
func TestWatchSet_SlowReader(t *testing.T) {
	fastPoll(t, time.Millisecond)
	now, reads := "one", 0
	done := errors.New("seen enough")
	var got []string
	err := watchSet(context.Background(), (*agentfleetv1.Character).GetName, func(context.Context) ([]*agentfleetv1.Character, error) {
		reads++
		return []*agentfleetv1.Character{{Name: "a", State: now}}, nil
	}, func(changed []*agentfleetv1.Character, _ []string) error {
		got = append(got, changed[0].GetState())
		if len(got) == 2 {
			return done
		}
		before := reads
		for _, now = range []string{"two", "three", "four"} {
			time.Sleep(5 * setPoll) // each state outlives several polls
		}
		if reads != before {
			t.Errorf("%d reads while the reader was busy", reads-before)
		}
		return nil
	})
	if !errors.Is(err, done) || !slices.Equal(got, []string{"one", "four"}) {
		t.Errorf("got %v, %v; want one, then four", got, err)
	}
}
