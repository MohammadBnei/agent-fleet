//go:build integration

package agentsvc

import (
	"context"
	"net/http"

	"connectrpc.com/connect"

	"github.com/MohammadBnei/agent-fleet/core/internal/auth"
)

type asSub struct{}

func (asSub) principal(ctx context.Context, h http.Header) context.Context {
	sub := h.Get("X-Sub")
	groups := []string{"shared-notes"}
	switch sub {
	case "carol":
		groups = nil
	case "root":
		groups = []string{auth.RequiredGroup}
	}
	return withPrincipal(ctx, Principal{Member: &auth.Identity{Sub: sub, Email: sub + "@bnei.dev", Groups: groups}, Origin: h.Get("X-Origin"),
		Surface: h.Get("X-Surface") != ""})
}

func (a asSub) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		return next(a.principal(ctx, req.Header()), req)
	}
}

func (asSub) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (a asSub) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		return next(a.principal(ctx, conn.RequestHeader()), conn)
	}
}

func as[T any](sub string, msg *T) *connect.Request[T] {
	r := connect.NewRequest(msg)
	r.Header().Set("X-Sub", sub)
	return r
}
