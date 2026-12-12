package dashboard

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

type fakeSwitches struct {
	on       *bool
	getErr   error
	flipsSet int
}

func (f *fakeSwitches) Get(_ context.Context, _ string, def bool) (bool, error) {
	if f.getErr != nil {
		return false, f.getErr
	}
	if f.on == nil {
		return def, nil
	}
	return *f.on, nil
}

func (f *fakeSwitches) Set(_ context.Context, _ string, on, def bool, _ string) (bool, error) {
	old := def
	if f.on != nil {
		old = *f.on
	}
	f.on = &on
	f.flipsSet++
	return old != on, nil
}

// docs/adr/0091 §2: ON by default, OFF after the owner flips it, and unreadable means OFF (fail-safe).
func TestInfraWriteSwitch(t *testing.T) {
	ctx := context.Background()
	s := &Server{}
	if s.infraReadOnly(ctx) {
		t.Fatal("no store: the switch must read ON")
	}
	if _, err := s.SetInfraWrite(ctx, connect.NewRequest(&agentfleetv1.SetInfraWriteRequest{})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("no store: %v", err)
	}
	f := &fakeSwitches{}
	s.SetSwitches(f)
	if s.infraReadOnly(ctx) {
		t.Fatal("default must be ON")
	}
	if _, err := s.SetInfraWrite(ctx, connect.NewRequest(&agentfleetv1.SetInfraWriteRequest{Enabled: false})); err != nil {
		t.Fatal(err)
	}
	if !s.infraReadOnly(ctx) {
		t.Fatal("OFF must make infra read-only")
	}
	if _, err := s.SetInfraWrite(ctx, connect.NewRequest(&agentfleetv1.SetInfraWriteRequest{Enabled: true})); err != nil {
		t.Fatal(err)
	}
	if s.infraReadOnly(ctx) {
		t.Fatal("ON again must allow write")
	}
	f.getErr = errors.New("db down")
	if !s.infraReadOnly(ctx) {
		t.Fatal("an unreadable switch must fail closed")
	}
}
