package agentsvc

import (
	"context"
	"slices"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
)

// setPoll is how often a watched set is read again. ponytail: one query per open stream; the owner has a few tabs and
// the fleet a dozen runs. Share one reader between streams if either grows by ten.
var setPoll = 2 * time.Second

// watchSet sends the whole set, empty or not, then each row that changed (whole, never a diff) and the key of each
// that left, until streamMaxAge. It holds no queue: while send blocks on a slow reader nothing is read, and the next
// frame is what is true then.
func watchSet[T proto.Message](ctx context.Context, key func(T) string, read func(context.Context) ([]T, error), send func(changed []T, removed []string) error) error {
	ctx, cancel := context.WithTimeout(ctx, streamMaxAge)
	defer cancel()
	tick := time.NewTicker(setPoll)
	defer tick.Stop()
	sent := map[string]T{}
	for first := true; ; first = false {
		rows, err := read(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
		}
		now := make(map[string]T, len(rows))
		var changed []T
		for _, r := range rows {
			now[key(r)] = r
			if old, ok := sent[key(r)]; !ok || !proto.Equal(old, r) {
				changed = append(changed, r)
			}
		}
		var removed []string
		for k := range sent {
			if _, ok := now[k]; !ok {
				removed = append(removed, k)
			}
		}
		slices.Sort(removed)
		sent = now
		if first || len(changed) > 0 || len(removed) > 0 {
			if err := send(changed, removed); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}
