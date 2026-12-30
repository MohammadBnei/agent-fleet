// Package models is the one place that knows which model ids run through the
// LLM gateway instead of the subscription (docs/adr/0065 amendment). The
// route is the id: anything not starting with "claude-" is a gateway id.
// Prices are USD per 1M tokens, to be verified against the provider.
package models

import "strings"

// Info is a gateway model's context window and price.
type Info struct {
	ContextTokens int32
	InUSD, OutUSD float64 // per 1M tokens
	// CacheInUSD is the price of an input token read from the cache, per 1M.
	// Billing a cache read at InUSD overstated a cache-heavy turn about tenfold.
	CacheInUSD float64
}

const (
	RouteSubscription = "subscription"
	RouteGateway      = "gateway"
	// DisabledMsg is what every refusal says when FLEET_GATEWAY_MODELS is not "on".
	DisabledMsg = "gateway models are disabled (FLEET_GATEWAY_MODELS)"
)

// A new id here that can see pictures must also be added to sees in sidecar/internal/gateway/pictures.go, or its sessions are told they cannot see.
var gateway = map[string]Info{
	"zai-org-glm-5":                        {198000, 1.00, 3.20, 0.20},
	"z-ai-glm-5-3":                         {1000000, 1.75, 5.50, 0.325},
	"kimi-k2-7-code":                       {256000, 0.75, 3.50, 0.16},
	"qwen3-coder-480b-a35b-instruct-turbo": {256000, 0.35, 1.50, 0.04},
	"deepseek-v4-1-flash":                  {1000000, 0.30, 1.20, 0.0075},
}

// Gateway returns the gateway model's info; ok is false for any other id.
func Gateway(id string) (Info, bool) {
	i, ok := gateway[id]
	return i, ok
}

// claudeContext is the window of each claude-* id the dashboard offers. The repo records no
// other figure for them, so all are 200000 (the standard window, not the 1M beta).
var claudeContext = map[string]int32{
	"claude-opus-5-5":            200000,
	"claude-opus-5":              200000,
	"claude-opus-4-8":            200000,
	"claude-sonnet-5":            200000,
	"claude-haiku-4-5":           200000,
	"claude-sonnet-4-5-20250929": 200000,
	"claude-opus-4-5-20251101":   200000,
}

// ContextWindow is the context window of a gateway or known claude-* id; ok is false otherwise.
func ContextWindow(id string) (int32, bool) {
	if i, ok := gateway[id]; ok {
		return i.ContextTokens, true
	}
	w, ok := claudeContext[id]
	return w, ok
}

// IDs lists the gateway model ids (unsorted).
func IDs() []string {
	out := make([]string, 0, len(gateway))
	for id := range gateway {
		out = append(out, id)
	}
	return out
}

// Route is "gateway" for an id that is not a claude-* id, else "subscription".
// "" (no model: Claude Code picks) is the subscription.
func Route(id string) string {
	if id != "" && !strings.HasPrefix(id, "claude-") {
		return RouteGateway
	}
	return RouteSubscription
}

// BilledUSD prices tokens on the gateway map; 0 for a subscription or unknown id.
// in is the uncached input, cacheWrite is billed as input, cacheRead at the
// model's cached-input price.
func BilledUSD(id string, in, out, cacheRead, cacheWrite int64) float64 {
	i, ok := Gateway(id)
	if !ok {
		return 0
	}
	return float64(in+cacheWrite)/1e6*i.InUSD + float64(out)/1e6*i.OutUSD + float64(cacheRead)/1e6*i.CacheInUSD
}
