package agentsvc

import (
	"slices"
	"testing"
)

// The registered table: every row passes checkClient, one token per client, the four registered names present.
func TestRegisteredClients(t *testing.T) {
	seen := map[string]string{}
	for _, c := range registered {
		if err := checkClient(c); err != nil {
			t.Errorf("%s: %v", c.Name, err)
		}
		if ref := c.Spec.TokenRef; ref != "" {
			if other, dup := seen[ref]; dup {
				t.Errorf("tokenRef %s is shared by %s and %s", ref, other, c.Name)
			}
			seen[ref] = c.Name
		}
	}
	for _, n := range []string{"bridge", "foreman", "mac", "ukubi-game"} {
		if !slices.ContainsFunc(registered, func(c Client) bool { return c.Name == n }) {
			t.Errorf("client %s is not registered", n)
		}
	}
}

func TestCheckClient(t *testing.T) {
	one := 0
	for name, c := range map[string]Client{
		"bad tokenRef":   {Name: "x", Spec: ClientSpec{TokenRef: "secret-value", Actors: AllowList{Allow: []string{"moha"}}}},
		"prefix":         {Name: "x", Spec: ClientSpec{TokenRef: "AGENTFLEET_DB_PASSWORD", Actors: AllowList{Allow: []string{"moha"}}}},
		"empty actors":   {Name: "x"},
		"bad actor":      {Name: "x", Spec: ClientSpec{Actors: AllowList{Allow: []string{"not a login"}}}},
		"foreman role":   {Name: "x", Spec: ClientSpec{Actors: AllowList{Allow: []string{"agent:foreman@agent-fleet"}}}},
		"empty repo":     {Name: "x", Spec: ClientSpec{Actors: AllowList{Allow: []string{"agent:dev@"}}}},
		"bad answers":    {Name: "x", Spec: ClientSpec{Answers: "all", Actors: AllowList{Allow: []string{"moha"}}}},
		"zero maxParked": {Name: "x", Spec: ClientSpec{MaxParked: &one, Actors: AllowList{Allow: []string{"moha"}}}},
		"standing name":  {Name: "standing:x", Spec: ClientSpec{Actors: AllowList{Allow: []string{"moha"}}}},
	} {
		if checkClient(c) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ok := Client{Name: "x", Spec: ClientSpec{Actors: AllowList{Allow: []string{"moha", "agent:reviewer@agent-fleet", "agent:ops@infra-bootstrap"}}}}
	if err := checkClient(ok); err != nil {
		t.Errorf("valid row: %v", err)
	}
}
