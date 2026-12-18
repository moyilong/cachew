package strategy_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alecthomas/assert/v2"
	"github.com/alecthomas/hcl/v2"

	"github.com/block/cachew/internal/cache"
	"github.com/block/cachew/internal/logging"
	"github.com/block/cachew/internal/spool"
	"github.com/block/cachew/internal/strategy"
	"github.com/block/cachew/internal/strategy/handler"
)

type policyOrigin struct{ calls atomic.Int32 }

func (p *policyOrigin) RoundTrip(r *http.Request) (*http.Response, error) {
	p.calls.Add(1)
	return &http.Response{StatusCode: http.StatusTeapot, Header: make(http.Header), Body: http.NoBody, Request: r}, nil
}

func TestStrategyDefaultCachePolicy(t *testing.T) {
	for _, name := range []string{"host", "proxy"} {
		for _, tt := range []struct {
			name       string
			global     *handler.CachePolicy
			local      string
			wantCalls  int32
			wantStatus int
		}{
			{name: "Absent", wantStatus: http.StatusOK},
			{name: "Inherited", global: &handler.CachePolicy{FreshFor: time.Second, StaleIfError: time.Hour}, wantCalls: 1, wantStatus: http.StatusOK},
			{name: "LocalOverride", global: &handler.CachePolicy{FreshFor: time.Second}, local: "cache-policy { fresh-for = \"2m\" }", wantStatus: http.StatusOK},
			{name: "LocalDefaults", global: &handler.CachePolicy{FreshFor: time.Second}, local: "cache-policy {}", wantStatus: http.StatusOK},
			{name: "DisableFallback", global: &handler.CachePolicy{FreshFor: time.Hour}, local: "cache-policy { fresh-for = \"1s\" stale-if-error = \"0s\" }", wantCalls: 1, wantStatus: http.StatusTeapot},
		} {
			t.Run(name+"/"+tt.name, func(t *testing.T) {
				ctx := logging.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))
				origin := &policyOrigin{}
				original := http.DefaultTransport
				http.DefaultTransport = origin                         //nolint:reassign
				t.Cleanup(func() { http.DefaultTransport = original }) //nolint:reassign
				c, err := cache.NewMemory(ctx, cache.MemoryConfig{MaxTTL: time.Hour})
				assert.NoError(t, err)
				defer c.Close()
				ns, err := cache.ParseNamespace(name)
				assert.NoError(t, err)
				cw, err := c.Namespace(ns).Create(ctx, cache.NewKey("https://example.com/file"),
					http.Header{"X-Cachew-Stored-At": {strconv.FormatInt(time.Now().Add(-time.Minute).UnixNano(), 10)}}, time.Hour)
				assert.NoError(t, err)
				_, err = io.WriteString(cw, "cached")
				assert.NoError(t, err)
				assert.NoError(t, cw.Close())
				registry := strategy.NewRegistry()
				registry.DefaultCachePolicy = tt.global
				spools := newTestSpools(t)
				provider := func() (*spool.Registry, error) { return spools, nil }
				strategy.RegisterHost(registry, provider)
				strategy.RegisterHTTPProxy(registry, provider)
				blockText := name
				if name == "host" {
					blockText += " \"https://example.com\""
				}
				ast, err := hcl.Parse(strings.NewReader(blockText + " { " + tt.local + " }"))
				assert.NoError(t, err)
				mux := http.NewServeMux()
				block, ok := ast.Entries[0].(*hcl.Block)
				assert.True(t, ok)
				s, err := registry.Create(ctx, name, block, c, mux, nil)
				assert.NoError(t, err)
				var h http.Handler = mux
				target := "/example.com/file"
				if interceptor, intercepts := s.(strategy.Interceptor); intercepts {
					h = interceptor.Intercept(mux)
					target = "http://example.com/file"
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, target, nil))
				assert.Equal(t, tt.wantStatus, w.Code)
				assert.Equal(t, tt.wantCalls, origin.calls.Load())
				if tt.wantStatus == http.StatusOK {
					assert.Equal(t, "cached", w.Body.String())
				}
			})
		}
	}
}
