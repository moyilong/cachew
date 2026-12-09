package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alecthomas/assert/v2"
	"github.com/alecthomas/hcl/v2"

	"github.com/block/cachew/internal/cache"
	"github.com/block/cachew/internal/config"
	"github.com/block/cachew/internal/logging"
	"github.com/block/cachew/internal/metadatadb"
	"github.com/block/cachew/internal/metrics"
	"github.com/block/cachew/internal/opa"
	"github.com/block/cachew/internal/strategy"
)

func TestIndexFile(t *testing.T) {
	const content = "<!doctype html><html><body>Cachew 首页</body></html>"
	path := filepath.Join(t.TempDir(), "home.html")
	assert.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	handler, err := indexTestMux(t, path)
	assert.NoError(t, err)

	for _, tt := range []struct {
		name   string
		method string
		path   string
		status int
		body   string
	}{
		{"Home", http.MethodGet, "/", http.StatusOK, content},
		{"Query", http.MethodGet, "/?source=test", http.StatusOK, content},
		{"Head", http.MethodHead, "/", http.StatusOK, ""},
		{"Post", http.MethodPost, "/", http.StatusMethodNotAllowed, ""},
		{"UnknownPath", http.MethodGet, "/missing", http.StatusNotFound, ""},
		{"FileName", http.MethodGet, "/home.html", http.StatusNotFound, ""},
		{"Liveness", http.MethodGet, "/_liveness", http.StatusOK, "OK"},
		{"Readiness", http.MethodGet, "/_readiness", http.StatusOK, "OK"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), tt.method, tt.path, nil))
			assert.Equal(t, tt.status, w.Code)
			if tt.status == http.StatusOK {
				assert.Equal(t, tt.body, w.Body.String())
			}
			if strings.HasPrefix(tt.path, "/?") || tt.path == "/" && tt.status == http.StatusOK {
				assert.Equal(t, "text/html; charset=utf-8", w.Header().Get("Content-Type"))
				assert.Equal(t, strconv.Itoa(len(content)), w.Header().Get("Content-Length"))
			}
		})
	}
}

func TestIndexFileDisabled(t *testing.T) {
	handler, err := indexTestMux(t, "")
	assert.NoError(t, err)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestIndexFileAuthorization(t *testing.T) {
	const content = "<!doctype html><title>Cachew</title>"
	path := filepath.Join(t.TempDir(), "index.html")
	assert.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	mux, err := indexTestMux(t, path)
	assert.NoError(t, err)
	ctx := logging.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))

	for _, tt := range []struct {
		name   string
		policy string
		method string
		path   string
		status int
	}{
		{"DefaultGet", "", http.MethodGet, "/", http.StatusOK},
		{"DefaultHead", "", http.MethodHead, "/", http.StatusOK},
		{"AdminDenied", "", http.MethodGet, "/admin/log/level", http.StatusForbidden},
		{"APIDenied", "", http.MethodGet, "/api/v1/stats", http.StatusForbidden},
		{"CustomPolicyDenied", "package cachew.authz\ndefault allow := false", http.MethodGet, "/", http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, err := newServer(ctx, mux, "", metrics.Config{}, opa.Config{Policy: tt.policy}, logging.Config{})
			assert.NoError(t, err)
			r := httptest.NewRequestWithContext(ctx, tt.method, tt.path, nil)
			r.RemoteAddr = "10.0.0.1:1234"
			w := httptest.NewRecorder()
			server.Handler.ServeHTTP(w, r)
			assert.Equal(t, tt.status, w.Code)
			if tt.status == http.StatusOK {
				assert.Equal(t, "text/html; charset=utf-8", w.Header().Get("Content-Type"))
				if tt.method == http.MethodGet {
					assert.Equal(t, content, w.Body.String())
				} else {
					assert.Equal(t, "", w.Body.String())
				}
			}
		})
	}
}

func TestIndexFileInvalid(t *testing.T) {
	dir := t.TempDir()
	for _, path := range []string{filepath.Join(dir, "missing.html"), dir} {
		t.Run(path, func(t *testing.T) {
			_, err := indexTestMux(t, path)
			assert.Error(t, err)
			assert.Contains(t, err.Error(), "read index-file")
		})
	}
}

func TestIndexFileConfig(t *testing.T) {
	for _, tt := range []struct {
		name     string
		input    string
		env      string
		expected string
	}{
		{"Default", "", "", ""},
		{"HCL", `index-file = "./home.html"`, "", "./home.html"},
		{"Environment", "", "./env.html", "./env.html"},
		{"HCLPrecedence", `index-file = "./home.html"`, "./env.html", "./home.html"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CACHEW_INDEX_FILE", tt.env)
			ast, err := hcl.Parse(strings.NewReader(tt.input + "\nlog { level = \"info\" }"))
			assert.NoError(t, err)
			global, _ := config.Split[GlobalConfig](ast)
			cfg, _, err := loadGlobalConfig(global)
			assert.NoError(t, err)
			assert.Equal(t, tt.expected, cfg.IndexFile)
		})
	}
}

func indexTestMux(t *testing.T, path string) (http.Handler, error) {
	t.Helper()
	cr := cache.NewRegistry()
	cache.RegisterMemory(cr)
	mr := metadatadb.NewRegistry()
	metadatadb.RegisterMemory(mr)
	sr := strategy.NewRegistry()
	strategy.RegisterAPIV1(sr)
	ast, err := hcl.Parse(strings.NewReader("cache memory {}\nmetadata memory {}"))
	assert.NoError(t, err)
	ctx := logging.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))
	return newMux(ctx, &atomic.Bool{}, path, cr, mr, sr, ast, nil)
}
