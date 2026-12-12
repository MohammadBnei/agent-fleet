//go:build integration

package switches

import (
	"context"
	"testing"

	"github.com/MohammadBnei/agent-fleet/core/internal/dbtest"
)

func TestStore(t *testing.T) {
	ctx := context.Background()
	s := NewStore(dbtest.NewPool(t))
	if on, err := s.Get(ctx, InfraWrite, true); err != nil || !on {
		t.Fatalf("default = %v, %v", on, err)
	}
	if ch, err := s.Set(ctx, InfraWrite, true, true, "root"); err != nil || ch {
		t.Fatalf("set to the default = %v, %v", ch, err)
	}
	if ch, err := s.Set(ctx, InfraWrite, false, true, "root"); err != nil || !ch {
		t.Fatalf("flip off = %v, %v", ch, err)
	}
	if on, _ := s.Get(ctx, InfraWrite, true); on {
		t.Fatal("still on")
	}
	if ch, _ := s.Set(ctx, InfraWrite, false, true, "root"); ch {
		t.Fatal("same value reported as a change")
	}
}
