// Package gateway is the sidecar's loopback route to llm-gateway (docs/adr/0088):
// the worker's ANTHROPIC_BASE_URL points here, and the sidecar, not the worker,
// holds the key. Answers stream through unbuffered.
package gateway

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"time"
)

const missingKey = `{"type":"error","error":{"type":"api_error","message":"fleet gateway key not provisioned for this session"}}`

// bodyError is the one error this side answers itself: a body it could not
// read, which therefore never reached the upstream.
const bodyError = `{"type":"error","error":{"type":"invalid_request_error","message":"could not read the request body"}}`

// New proxies to upstream. keyFile is read on every request; sessionID is
// stamped over whatever identity the client sent.
func New(upstream *url.URL, keyFile, sessionID string) http.Handler {
	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) { pr.SetURL(upstream) }}
	rp.FlushInterval = -1 // SSE: every chunk goes out as it arrives
	rp.Transport = &pictureRetry{base: &http.Transport{
		ResponseHeaderTimeout: 10 * time.Minute, // a long first token; the body streams for as long as it needs
		IdleConnTimeout:       90 * time.Second,
		DisableCompression:    true,
	}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A browser page cannot reach this loopback listener's key.
		if r.Header.Get("Origin") != "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		b, err := os.ReadFile(keyFile)
		key := strings.TrimSpace(string(b))
		if keyFile == "" || err != nil || key == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(missingKey))
			return
		}
		r.Header.Del("Authorization")
		r.Header.Set("x-api-key", key)
		r.Header.Set("X-Ukubi-Session", sessionID)
		r.Header.Set("X-Ukubi-Tag", "coding")
		// An image inside a tool_result does not survive the gateway's
		// conversion to chat completions (pictures.go), so it moves out of it
		// before the request goes upstream. Only the messages route: the CLI
		// sends the rest of the API as it is.
		if r.Method == http.MethodPost && r.URL.Path == "/v1/messages" {
			var err error
			if r, err = moveBody(r); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(bodyError))
				return
			}
		}
		rp.ServeHTTP(w, r)
	})
}

// moveBody reads a small body to move its pictures, and hands the transport the
// client's own body through the request's context, for the one retry. A body
// that is compressed, over maxRewrite, or of unknown length streams through
// unread, which is logged: its length and nothing of its content.
func moveBody(r *http.Request) (*http.Request, error) {
	if enc := r.Header.Get("Content-Encoding"); enc != "" {
		slog.Info("gateway: body left as it is, compressed", "encoding", enc, "bytes", r.ContentLength)
		return r, nil
	}
	if r.ContentLength < 0 || r.ContentLength > maxRewrite {
		slog.Info("gateway: body left as it is, too big or of unknown length", "bytes", r.ContentLength)
		return r, nil
	}
	rewriteMu.Lock()
	defer rewriteMu.Unlock()
	buf := make([]byte, r.ContentLength)
	if _, err := io.ReadFull(r.Body, buf); err != nil {
		return r, err
	}
	_ = r.Body.Close()
	seen, pics := rewrite(buf, false)
	if seen == nil {
		seen = buf
	}
	r.Body = io.NopCloser(bytes.NewReader(seen))
	r.ContentLength = int64(len(seen))
	if pics == 0 {
		// Nothing was sent to the model, so there is nothing to retry: a blind
		// model already got the sentence in the picture's place.
		return r, nil
	}
	return r.WithContext(context.WithValue(r.Context(), retryKey{}, retryBody{original: buf, pics: pics})), nil
}

// retryKey carries the client's body from the handler to the transport.
type retryKey struct{}

// retryBody is the body the client sent, before any picture moved, and how many
// pictures the first body sent to the model.
type retryBody struct {
	original []byte
	pics     int
}

// pictureRetry sends the same history without its pictures once, when the
// upstream refuses the first body. A gateway that refuses an image would
// otherwise fail every call of the session, the whole history going again each
// time. No other status, never a second time: the retry goes to the base
// transport, not through here.
type pictureRetry struct{ base http.RoundTripper }

func (t *pictureRetry) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.base.RoundTrip(req)
	if err != nil {
		return res, err
	}
	first, _ := req.Context().Value(retryKey{}).(retryBody)
	if first.original == nil || !refusedPicture(res.StatusCode) {
		return res, nil
	}
	// Closed, not drained: draining an answer the upstream is still writing can
	// hang.
	_ = res.Body.Close()
	slog.Warn("gateway: upstream refused the moved pictures, sending the turn without them", "status", res.StatusCode, "pictures", first.pics)
	body := blindBody(first.original)
	req2 := req.Clone(req.Context())
	req2.Body = io.NopCloser(bytes.NewReader(body))
	req2.ContentLength = int64(len(body))
	return t.base.RoundTrip(req2)
}

// refusedPicture is the four statuses a gateway answers when it will not take
// the picture.
func refusedPicture(code int) bool {
	switch code {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity, http.StatusBadGateway:
		return true
	}
	return false
}
