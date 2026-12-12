package definitions

import (
	"fmt"

	"google.golang.org/protobuf/encoding/protojson"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// RoleSpec is a role session's stored AgentSpec (protojson, docs/adr/0091 §7) as the Spec the reach checks read. Only
// sidecarTools is set: a role holds no spawns, owns, cluster or credentials, so each check on them refuses.
func RoleSpec(raw []byte) (*Spec, error) {
	a := &agentfleetv1.AgentSpec{}
	if err := protojson.Unmarshal(raw, a); err != nil {
		return nil, fmt.Errorf("stored role spec: %w", err)
	}
	return &Spec{SidecarTools: a.GetSidecarTools()}, nil
}
