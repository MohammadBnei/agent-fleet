package main

import "testing"

func TestSchemaBehind(t *testing.T) {
	for _, c := range []struct {
		v     int64
		dirty bool
		want  bool
	}{{wantSchema, false, false}, {wantSchema - 1, false, true}, {wantSchema, true, true}, {wantSchema + 1, false, false}} {
		if got := schemaBehind(c.v, c.dirty); got != c.want {
			t.Errorf("schemaBehind(%d, %v) = %v", c.v, c.dirty, got)
		}
	}
}
