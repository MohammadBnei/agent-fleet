package agentsvc

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
	"github.com/MohammadBnei/agent-fleet/core/internal/models"
	"github.com/MohammadBnei/agent-fleet/core/internal/roles"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
)

// claudeClient is the one client that may name a Claude model (docs/adr/0091 S3): the owner's Mac session. Every
// other client gets gateway models. A fixed rule in code, not a per-client list.
const claudeClient = "mac"

// target is what a call runs: a role on a repo (docs/adr/0091 §1).
type target struct {
	role, repo string
	model      string // the effective model, never ""
	spec       []byte // protojson of the AgentSpec roles.Spec built
	specSHA    string
}

// lockKey is the thread lock's second part.
func (t target) lockKey() string { return roleLockKey(t.role, t.repo) }

func roleLockKey(role, repo string) string { return "role\x00" + role + "@" + repo }

// pinnedTo is whether s still runs the version this call would create: the role's spec sha rebuilt from the current
// presets (docs/adr/0091 §7).
func (t target) pinnedTo(s *sessions.Session) bool { return deref(s.AgentSpecSHA, "") == t.specSHA }

// openThread is the client's open thread on this target.
func (t target) openThread(ctx context.Context, store *sessions.Store, client, key string) (*sessions.Session, error) {
	return store.OpenRoleThread(ctx, client, t.role, t.repo, key)
}

// apply fills what a role thread's row carries.
func (t target) apply(p *sessions.CreateParams) {
	p.Role, p.Repo, p.Model, p.AgentSpec, p.AgentSpecSHA = t.role, t.repo, t.model, t.spec, t.specSHA
}

func invalid(err error) error {
	return errkeys.Connect(connect.CodeInvalidArgument, errkeys.KeyInternal, err)
}

// resolveTarget is the one place a call's role is settled. Its spec is roles.Spec's, its repo a startable fleet repo, its model inside
// the ceiling, and a gateway model unless the client is the Mac's. trustSet and lifecycle are the call's own.
func (s *Server) resolveTarget(ctx context.Context, p Principal, role, repo, model, trustSet, lifecycle string, startable bool) (target, error) {
	switch {
	case role == "":
		return target{}, invalid(errors.New("role is required (with repo)"))
	case p.Client == "":
		return target{}, errkeys.Connect(connect.CodePermissionDenied, errkeys.KeyInternal, errors.New("only clients may name a role"))
	case repo == "" || strings.ContainsRune(role+repo+model, 0):
		return target{}, invalid(errors.New("a role call names a repo"))
	}
	// The voice reads every log and holds set AB (docs/adr/0091 amendment 2026-12-30). It starts from the owner's characters
	// row (StartCharacter, never this path); a call here gives it the call's own set, BC. Only the owner's Mac may name it.
	if role == roles.Voice && p.Client != claudeClient {
		return target{}, errkeys.Connect(connect.CodePermissionDenied, errkeys.KeyInternal, errors.New("the voice starts from a characters row, not from a client's call"))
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
// (clientNameRe), so it never matches a claim stored for a definition.
func roleRequestSHA(role, repo, model string, rest ...string) string {
	return requestSHA(append([]string{"@role", role, repo, model}, rest...)...)
}
