package handler_test

import (
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alecthomas/assert/v2"
	"github.com/alecthomas/errors"
	"github.com/alecthomas/hcl/v2"

	"github.com/block/cachew/internal/cache"
	"github.com/block/cachew/internal/httputil"
	"github.com/block/cachew/internal/strategy/handler"
)

type policyTransport func(*http.Request) (*http.Response, error)

func (f policyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCachePolicy(t *testing.T) {
	for _, tt := range []struct {
		name        string
		age         time.Duration
		status      int
		method      string
		rangeHeader string
		wantStatus  int
		wantBody    string
		wantCalls   int32
		missing     bool
	}{
		{name: "Fresh", age: time.Minute, status: 418, wantStatus: 200, wantBody: "old", wantCalls: 0},
		{name: "Teapot", age: 15 * time.Minute, status: 418, wantStatus: 200, wantBody: "old", wantCalls: 1},
		{name: "RateLimited", age: 15 * time.Minute, status: 429, wantStatus: 200, wantBody: "old", wantCalls: 1},
		{name: "Unavailable", age: 15 * time.Minute, status: 503, wantStatus: 200, wantBody: "old", wantCalls: 1},
		{name: "NetworkFailure", age: 15 * time.Minute, status: 0, wantStatus: 200, wantBody: "old", wantCalls: 1},
		{name: "Expired", age: 71 * time.Minute, status: 418, wantStatus: 418, wantBody: "upstream", wantCalls: 1},
		{name: "Unauthorized", age: 15 * time.Minute, status: 401, wantStatus: 401, wantBody: "upstream", wantCalls: 1},
		{name: "NotFound", age: 15 * time.Minute, status: 404, wantStatus: 404, wantBody: "upstream", wantCalls: 1},
		{name: "Refresh", age: 15 * time.Minute, status: 200, wantStatus: 200, wantBody: "upstream", wantCalls: 1},
		{name: "Head", age: 15 * time.Minute, status: 418, method: http.MethodHead, wantStatus: 200, wantCalls: 1},
		{name: "Range", age: 15 * time.Minute, status: 418, rangeHeader: "bytes=1-2", wantStatus: 206, wantBody: "ld", wantCalls: 1},
		{name: "Missing", missing: true, status: 418, wantStatus: 418, wantBody: "upstream", wantCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := mustNewMemoryCache()
			defer c.Close()
			const url = "http://example.com/object"
			key := cache.NewKey(url)
			stamp := strconv.FormatInt(time.Now().Add(-tt.age).UnixNano(), 10)
			cw, err := c.Create(t.Context(), key, http.Header{"X-Cachew-Stored-At": {stamp}}, time.Hour)
			assert.NoError(t, err)
			_, err = io.WriteString(cw, "old")
			assert.NoError(t, err)
			assert.NoError(t, cw.Close())
			if tt.missing {
				assert.NoError(t, c.Delete(t.Context(), key))
			}
			var calls atomic.Int32
			base := policyTransport(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				if tt.status == 0 {
					return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection unavailable")}
				}
				return &http.Response{StatusCode: tt.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("upstream")), Request: r}, nil
			})
			client := &http.Client{Transport: httputil.NewBackoffTransport(base, time.Minute, time.Hour, slog.New(slog.DiscardHandler))}
			h := handler.New(client, c, newTestSpools(t)).Transform(upstreamTransform(url)).
				CachePolicy(&handler.CachePolicy{FreshFor: 10 * time.Minute, StaleIfError: time.Hour})
			method := tt.method
			if method == "" {
				method = http.MethodGet
			}
			w := serve(t, h, method, url, map[string]string{"Range": tt.rangeHeader})
			assert.Equal(t, tt.wantStatus, w.Code)
			assert.Equal(t, tt.wantBody, w.Body.String())
			assert.Equal(t, "", w.Header().Get("X-Cachew-Stored-At"))
			assert.Equal(t, tt.wantCalls, calls.Load())
			if tt.wantBody == "old" && tt.age > 10*time.Minute {
				assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			}
			if tt.wantStatus == 200 || tt.wantStatus == 206 {
				w = serve(t, h, method, url, map[string]string{"Range": tt.rangeHeader})
				assert.Equal(t, tt.wantBody, w.Body.String())
				assert.Equal(t, tt.wantCalls, calls.Load(), "fresh responses and cooldowns must avoid another upstream call")
			}
			if tt.status != 200 && !tt.missing {
				headers, err := c.Stat(t.Context(), key)
				assert.NoError(t, err)
				assert.Equal(t, stamp, headers.Get("X-Cachew-Stored-At"), "failures must not extend stale eligibility")
			}
		})
	}
}

func TestCachePolicyConfig(t *testing.T) {
	for _, input := range []string{"", "cache-policy {}", "cache-policy { fresh-for = \"2m\" stale-if-error = \"3m\" }"} {
		var cfg struct {
			Policy *handler.CachePolicy `hcl:"cache-policy,block"`
		}
		assert.NoError(t, hcl.Unmarshal([]byte(input), &cfg))
		assert.NoError(t, cfg.Policy.Validate())
		if input == "" {
			assert.True(t, cfg.Policy == nil)
		}
		if input == "cache-policy {}" {
			assert.Equal(t, 10*time.Minute, cfg.Policy.FreshFor)
			assert.Equal(t, time.Hour, cfg.Policy.StaleIfError)
		}
	}
	for _, p := range []handler.CachePolicy{{}, {FreshFor: -1}, {FreshFor: 1, StaleIfError: -1}, {FreshFor: 1<<63 - 1, StaleIfError: 1}} {
		assert.Error(t, p.Validate())
	}
}
