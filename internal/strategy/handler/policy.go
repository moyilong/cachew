package handler

import (
	"net/http"
	"strconv"
	"time"

	"github.com/alecthomas/errors"

	"github.com/block/cachew/internal/cache"
	"github.com/block/cachew/internal/logging"
)

// CachePolicy separates freshness from retention so upstream failures can use a bounded stale copy.
type CachePolicy struct {
	FreshFor     time.Duration `hcl:"fresh-for,optional" default:"10m" help:"Time to serve cached content without contacting upstream."`
	StaleIfError time.Duration `hcl:"stale-if-error,optional" default:"1h" help:"Additional time to retain and serve content on upstream errors."`
}

// Validate rejects durations that cannot define a bounded retention window.
func (p *CachePolicy) Validate() error {
	if p != nil && (p.FreshFor <= 0 || p.StaleIfError < 0 || p.FreshFor+p.StaleIfError <= 0) {
		return errors.New("cache-policy requires positive fresh-for and nonnegative stale-if-error without duration overflow")
	}
	return nil
}

// CachePolicy enables bounded stale responses for mutable HTTP resources.
func (h *Handler) CachePolicy(policy *CachePolicy) *Handler {
	h.policy = policy
	return h
}

const storedAtHeader = "X-Cachew-Stored-At"

func (h *Handler) usable(r *http.Request, key cache.Key, headers http.Header, stale bool) bool {
	if h.policy == nil {
		return !stale && h.fresh(r, key, headers)
	}
	storedAt, err := strconv.ParseInt(headers.Get(storedAtHeader), 10, 64)
	if err != nil {
		return false
	}
	lifetime := h.policy.FreshFor
	if stale {
		lifetime += h.policy.StaleIfError
	}
	age := time.Since(time.Unix(0, storedAt))
	return age >= 0 && age < lifetime
}

func (h *Handler) cacheTTL(r *http.Request) time.Duration {
	if h.policy != nil {
		return h.policy.FreshFor + h.policy.StaleIfError
	}
	return h.ttlFunc(r)
}

func (h *Handler) serveStale(w http.ResponseWriter, r *http.Request, key cache.Key) bool {
	if h.policy == nil || r.Context().Err() != nil {
		return false
	}
	served, err := h.serveCached(w, r, key, true)
	if err != nil {
		logging.FromContext(r.Context()).ErrorContext(r.Context(), "Failed to serve stale cache", "error", err)
	}
	return served
}
