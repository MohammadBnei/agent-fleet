package agentsvc

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/MohammadBnei/agent-fleet/core/internal/dashboard"
	"github.com/MohammadBnei/agent-fleet/core/internal/errkeys"
	"github.com/MohammadBnei/agent-fleet/core/internal/models"
	"github.com/MohammadBnei/agent-fleet/core/internal/roles"
	"github.com/MohammadBnei/agent-fleet/core/internal/sessions"
	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"
)

// maxPrompt bounds a character row's prompt: it joins the session's spec, which the worker applies whole.
const maxPrompt = 16 << 10

// characterRow checks a create or update's fields and builds the row: the role and the prompt must make a spec, the
// repo a startable fleet repo. The name is checked by the caller (create and start check it too).
func (s *Server) characterRow(ctx context.Context, name, role, repo, prompt, model string, persona *agentfleetv1.CharacterPersona) (sessions.CharacterRow, error) {
	c := sessions.CharacterRow{Name: name, Role: role, Repo: repo, Prompt: prompt, Model: model, Persona: []byte("{}")}
	// The owner's own path may name a Claude model for the voice alone (docs/adr/0091 amendment 2026-12-25); the
	// ceiling is roles.Spec's, run just below.
	if _, gateway := models.Gateway(model); model != "" && !gateway && role != roles.Voice {
		return c, invalid(fmt.Errorf("model %q is a Claude model; only the voice may take one", model))
	}
	if len(prompt) > maxPrompt {
		return c, invalid(fmt.Errorf("the prompt is at most %d bytes", maxPrompt))
	}
	if _, _, _, err := dashboard.CharacterSpec(c); err != nil {
		return c, invalid(err)
	}
	if repo == "" || s.opener == nil {
		return c, invalid(errors.New("a character names its repo"))
	}
	if _, err := s.opener.StartableRepo(ctx, repo); err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return c, invalid(fmt.Errorf("%q is not a fleet repo", repo))
		}
		return c, err
	}
	if persona != nil {
		raw, err := protojson.Marshal(persona)
		if err != nil {
			return c, invalid(err)
		}
		c.Persona = raw
	}
	return c, nil
}

// CreateCharacter makes a characters row (docs/adr/0091 step 6b-2), owner only. It starts nothing: StartCharacter does.
func (s *Server) CreateCharacter(ctx context.Context, req *connect.Request[agentfleetv1.CreateCharacterRequest]) (*connect.Response[agentfleetv1.CreateCharacterResponse], error) {
	if err := ownerOnly(ctx); err != nil {
		return nil, err
	}
	p, _ := FromContext(ctx)
	m := req.Msg
	if err := s.dash.CheckCharacterName(m.GetName()); err != nil {
		return nil, err
	}
	c, err := s.characterRow(ctx, m.GetName(), m.GetRole(), m.GetRepo(), m.GetPrompt(), m.GetModel(), m.GetPersona())
	if err != nil {
		return nil, err
	}
	c.CreatedBy = p.Member.Sub
	if c.CreatedBy == "" {
		c.CreatedBy = p.Member.Email
	}
	if err := s.sessions.CreateCharacterRow(ctx, c); err != nil {
		if errors.Is(err, sessions.ErrCharacterExists) {
			return nil, errkeys.Connect(connect.CodeAlreadyExists, errkeys.KeyInternal, err)
		}
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	view, err := s.characterNamed(ctx, c.Name)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&agentfleetv1.CreateCharacterResponse{Character: view}), nil
}

// UpdateCharacter replaces a row's role, repo, prompt, model and persona, owner only. A started character keeps the version
// it runs until its next Start.
func (s *Server) UpdateCharacter(ctx context.Context, req *connect.Request[agentfleetv1.UpdateCharacterRequest]) (*connect.Response[agentfleetv1.UpdateCharacterResponse], error) {
	if err := ownerOnly(ctx); err != nil {
		return nil, err
	}
	m := req.Msg
	if _, err := s.sessions.CharacterRowByName(ctx, m.GetName()); errors.Is(err, sessions.ErrNotFound) {
		return nil, errkeys.Connect(connect.CodeNotFound, errkeys.KeyCharacterNotFound, errors.New("no such character row"))
	} else if err != nil {
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	c, err := s.characterRow(ctx, m.GetName(), m.GetRole(), m.GetRepo(), m.GetPrompt(), m.GetModel(), m.GetPersona())
	if err != nil {
		return nil, err
	}
	if err := s.sessions.UpdateCharacterRow(ctx, c); err != nil {
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	view, err := s.characterNamed(ctx, c.Name)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&agentfleetv1.UpdateCharacterResponse{Character: view}), nil
}

// ArchiveCharacter archives the standing session a stopped definition left behind, owner only: Start refuses a row
// while that session lives, so this frees the name. A row's own session goes with DeleteCharacter.
func (s *Server) ArchiveCharacter(ctx context.Context, req *connect.Request[agentfleetv1.ArchiveCharacterRequest]) (*connect.Response[agentfleetv1.ArchiveCharacterResponse], error) {
	if err := ownerOnly(ctx); err != nil {
		return nil, err
	}
	name := req.Msg.GetName()
	if _, err := s.sessions.CharacterRowByName(ctx, name); err == nil {
		return nil, errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyInternal, fmt.Errorf("%q is a row: delete it instead", name))
	} else if !errors.Is(err, sessions.ErrNotFound) {
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	sess, err := s.sessions.StandingByDefinitionName(ctx, name)
	if errors.Is(err, sessions.ErrNotFound) {
		return nil, errkeys.Connect(connect.CodeNotFound, errkeys.KeyCharacterNotFound, errors.New("no such definition character session"))
	} else if err != nil {
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	if sess.StoppedAt == nil {
		return nil, errkeys.Connect(connect.CodeFailedPrecondition, errkeys.KeyInternal, fmt.Errorf("%q is started: stop it first", name))
	}
	if err := s.dash.ArchiveStoppedSession(ctx, sess.ID); err != nil {
		return nil, err
	}
	return connect.NewResponse(&agentfleetv1.ArchiveCharacterResponse{}), nil
}

// DeleteCharacter stops and archives the row's standing session, then deletes the row, owner only. The session goes
// first, so a failure leaves a row that can be deleted again, never a running session with no row.
func (s *Server) DeleteCharacter(ctx context.Context, req *connect.Request[agentfleetv1.DeleteCharacterRequest]) (*connect.Response[agentfleetv1.DeleteCharacterResponse], error) {
	if err := ownerOnly(ctx); err != nil {
		return nil, err
	}
	name := req.Msg.GetName()
	if _, err := s.sessions.CharacterRowByName(ctx, name); errors.Is(err, sessions.ErrNotFound) {
		return nil, errkeys.Connect(connect.CodeNotFound, errkeys.KeyCharacterNotFound, errors.New("no such character row"))
	} else if err != nil {
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	switch sess, err := s.sessions.StandingByCharacter(ctx, name); {
	case errors.Is(err, sessions.ErrNotFound):
	case err != nil:
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	default:
		if sess.StoppedAt == nil {
			if _, err := s.dash.StopStanding(ctx, connect.NewRequest(&agentfleetv1.StopStandingRequest{Definition: name})); err != nil && !errors.Is(err, dashboard.ErrStandingStopped) {
				return nil, err
			}
		}
		if _, err := s.dash.ArchiveSession(ctx, connect.NewRequest(&agentfleetv1.ArchiveSessionRequest{SessionId: sess.ID})); err != nil {
			return nil, err
		}
	}
	if err := s.sessions.DeleteCharacterRow(ctx, name); err != nil && !errors.Is(err, sessions.ErrNotFound) {
		return nil, errkeys.Connect(connect.CodeInternal, errkeys.KeyInternal, err)
	}
	return connect.NewResponse(&agentfleetv1.DeleteCharacterResponse{}), nil
}
