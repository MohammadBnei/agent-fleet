package dashboard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/MohammadBnei/agent-fleet/core/internal/definitions"
	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
	"github.com/MohammadBnei/agent-fleet/core/internal/roles"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// CheckCharacterName refuses a name a characters row may not take (docs/adr/0091 step 6b-2): a malformed one, a role's
// and a current definition's. Checked at create and again at start, as a definition may appear later.
func (s *Server) CheckCharacterName(name string) error {
	switch {
	case !definitions.ValidName(name):
		return errkeys.Connect(connect.CodeInvalidArgument, errkeys.KeyInternal, fmt.Errorf("character name %q must be lowercase letters, digits and hyphens", name))
	case roles.IsName(name):
		return errkeys.Connect(connect.CodeInvalidArgument, errkeys.KeyInternal, fmt.Errorf("%q is a role's name", name))
	case s.definitions != nil:
		if _, err := s.definitions.Resolve(name); !errors.Is(err, definitions.ErrUnknown) {
			return errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyInternal, fmt.Errorf("%q is a definition's name", name))
		}
	}
	return nil
}

// CharacterSpec is the spec a row's session runs on: the role's preset with the row's prompt appended, so the sha covers
// it, as protojson with its sha and the effective model.
func CharacterSpec(c sessions.CharacterRow) (raw []byte, sha, model string, err error) {
	spec, _, err := roles.Spec(c.Role, c.Repo, "", sessions.TrustFor(sessions.TierFleet), roles.Standing)
	if err != nil {
		return nil, "", "", err
	}
	if c.Prompt != "" {
		spec.SystemPromptAppend += "\n\n" + c.Prompt
	}
	if sha, err = roles.SHA(spec); err != nil {
		return nil, "", "", err
	}
	if raw, err = protojson.Marshal(spec); err != nil {
		return nil, "", "", err
	}
	return raw, sha, spec.GetModelAllow()[0], nil
}

// startCharacterRow is StartStanding for a characters row: the character's one standing session at the fleet tier (BC),
// pinned to the spec built from the row, with sessions.character set. A stopped one is resumed on the row as it is now.
func (s *Server) startCharacterRow(ctx context.Context, c sessions.CharacterRow) (*connect.Response[agentfleetv1.StartStandingResponse], error) {
	by := adminSub(ctx)
	if by == "" {
		return nil, errkeys.Connect(connect.CodeUnauthenticated, errkeys.KeyInternal, errors.New("no identity on the request: a character is started by its admin"))
	}
	if err := s.CheckCharacterName(c.Name); err != nil {
		return nil, err
	}
	raw, sha, model, err := CharacterSpec(c)
	if err != nil {
		return nil, errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyInternal, err)
	}
	// A definition's standing session of the same name is never resumed as the row.
	if _, err := s.sessions.StandingByDefinitionName(ctx, c.Name); err == nil {
		return nil, errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyInternal, fmt.Errorf("a definition's standing session %q still exists; archive it first", c.Name))
	} else if !errors.Is(err, sessions.ErrNotFound) {
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	row, err := s.sessions.StandingByCharacter(ctx, c.Name)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		principal := sessions.StandingPrefix + c.Name
		title := c.Name
		row, err = s.createSession(ctx, &agentfleetv1.CreateSessionRequest{Title: &title}, nil, sessions.CreateParams{
			Owner: "client:" + principal, Visibility: "private", Lifecycle: sessions.Standing,
			Invoker: principal, ThreadKey: "main", StartedBy: by, TrustSet: sessions.TrustFor(sessions.TierFleet),
			Role: c.Role, Repo: c.Repo, Model: model, AgentSpec: raw, AgentSpecSHA: sha, Character: c.Name,
		})
		if err != nil {
			if _, rerr := s.sessions.StandingByCharacter(ctx, c.Name); rerr == nil {
				return nil, errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyInternal, fmt.Errorf("%q is already started: %w", c.Name, ErrStandingStarted))
			}
			return nil, err
		}
	case err != nil:
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	default:
		if row.StoppedAt == nil {
			return nil, errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyInternal, fmt.Errorf("%q is already started: %w", c.Name, ErrStandingStarted))
		}
		release, err := s.sends.lock(ctx, row.ID)
		if err != nil {
			return nil, errkeys.Connect(connect.CodeCanceled, errkeys.KeyInternal, err)
		}
		defer release()
		if ok, err := s.sessions.RestartStanding(ctx, row.ID, "", by, model, raw, sha, c.Role, c.Repo); err != nil {
			return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
		} else if !ok {
			return nil, errkeys.Connect(connect.CodeAborted, errkeys.KeyInternal, fmt.Errorf("the character changed or its pod is still stopping; retry: %w", ErrStandingStopping))
		}
		if row, err = s.sessions.Get(ctx, row.ID); err != nil {
			return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
		}
	}
	slog.InfoContext(ctx, "dashboard StartStanding", "character", c.Name, "sessionId", row.ID, "by", by)
	return connect.NewResponse(&agentfleetv1.StartStandingResponse{Session: SessionToProto(*row)}), nil
}
