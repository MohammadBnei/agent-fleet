package agentsvc

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/MohammadBnei/agent-fleet/core/internal/definitions"
	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
	"github.com/MohammadBnei/agent-fleet/core/internal/models"
	"github.com/MohammadBnei/agent-fleet/core/internal/roles"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
)

// claudeClient is the one client that may name a Claude model (docs/adr/0091 S3): the owner's Mac session. Every
// other client gets gateway models. A fixed rule in code, not a per-client list.
const claudeClient = "mac"

// target is what a call runs: a definition's head, or a role on a repo (docs/adr/0091 §1). Exactly one is set.
type target struct {
	name string // the definition's name as the caller sent it; "" for a role
	head definitions.Head

	role, repo string
	model      string // the effective model, never ""
	spec       []byte // protojson of the AgentSpec roles.Spec built
	specSHA    string
}

func (t target) isRole() bool { return t.role != "" }

// headPtr is CreateThread's head: nil for a role.
func (t target) headPtr() *definitions.Head {
	if t.isRole() {
		return nil
	}
	return &t.head
}

// lockKey is the thread lock's second part, in place of the definition for a role.
func (t target) lockKey() string {
	if t.isRole() {
		return roleLockKey(t.role, t.repo)
	}
	return t.name
}

func roleLockKey(role, repo string) string { return "role\x00" + role + "@" + repo }

// pinnedTo is whether s still runs the version this call would create: a definition's sha, or a role's spec sha
// rebuilt from the current presets (docs/adr/0091 §7).
func (t target) pinnedTo(s *sessions.Session) bool {
	if t.isRole() {
		return deref(s.AgentSpecSHA, "") == t.specSHA
	}
	return deref(s.DefinitionSHA, "") == t.head.SHA
}

// openThread is the client's open thread on this target.
func (t target) openThread(ctx context.Context, store *sessions.Store, client, key string) (*sessions.Session, error) {
	if t.isRole() {
		return store.OpenRoleThread(ctx, client, t.role, t.repo, key)
	}
	return store.OpenThread(ctx, client, t.name, key)
}

// apply fills what a role thread's row carries.
func (t target) apply(p *sessions.CreateParams) {
	if t.isRole() {
		p.Role, p.Repo, p.Model, p.AgentSpec, p.AgentSpecSHA = t.role, t.repo, t.model, t.spec, t.specSHA
	}
}

func invalid(err error) error {
	return errkeys.Connect(connect.CodeInvalidArgument, errkeys.KeyInternal, err)
}

// resolveTarget is the one place a call's definition or role is settled. Exactly one of definition and role is set.
// A role call skips the definition lookup: its spec is roles.Spec's, its repo a startable fleet repo, its model inside
// the ceiling, and a gateway model unless the client is the Mac's. trustSet and lifecycle are the call's own.
func (s *Server) resolveTarget(ctx context.Context, p Principal, definition, role, repo, model, trustSet, lifecycle string, startable bool) (target, error) {
	switch {
	case (definition == "") == (role == ""):
		return target{}, invalid(errors.New("exactly one of definition and role must be set"))
	case definition != "":
		head, ok := s.usable(p, definition)
		if !ok {
			return target{}, errkeys.Connect(connect.CodeNotFound, errkeys.KeyDefinitionUnavailable, definitions.ErrUnknown)
		}
		return target{name: definition, head: head}, nil
	case p.Client == "":
		return target{}, errkeys.Connect(connect.CodePermissionDenied, errkeys.KeyInternal, errors.New("only clients may name a role"))
	case repo == "" || strings.ContainsRune(role+repo+model, 0):
		return target{}, invalid(errors.New("a role call names a repo"))
	}
	spec, sha, err := roles.Spec(role, repo, model, trustSet, lifecycle)
	if err != nil {
		return target{}, invalid(err)
	}
	eff := spec.GetModelAllow()[0]
	if _, gateway := models.Gateway(eff); !gateway && p.Client != claudeClient {
		return target{}, invalid(fmt.Errorf("model %q is a Claude model; only client %q may name one", eff, claudeClient))
	}
	// startable: only a call that may start a session checks the repo. An existing thread needs none, so context to
	// an open role thread on a repo set inactive since keeps arriving (Open without wake never creates one).
	if startable {
		if _, err := s.opener.StartableRepo(ctx, repo); err != nil {
			if connect.CodeOf(err) == connect.CodeNotFound {
				return target{}, invalid(fmt.Errorf("%q is not a fleet repo", repo))
			}
			return target{}, err
		}
	}
	raw, err := protojson.Marshal(spec)
	if err != nil {
		return target{}, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	return target{role: role, repo: repo, model: eff, spec: raw, specSHA: sha}, nil
}

// roleRequestSHA is a role request's identity: a shape that starts with "@role", which no definition name can
// (definitions.nameRe), so it never matches a claim stored for a definition, and a definition's hash stays as it was.
func roleRequestSHA(role, repo, model string, rest ...string) string {
	return requestSHA(append([]string{"@role", role, repo, model}, rest...)...)
}
