package git_test

import (
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/assert/v2"
	"github.com/alecthomas/hcl/v2"

	"github.com/block/cachew/internal/cache"
	"github.com/block/cachew/internal/gitclone"
	"github.com/block/cachew/internal/githubapp"
	"github.com/block/cachew/internal/logging"
	"github.com/block/cachew/internal/strategy/git"
)

func TestStartupFetch(t *testing.T) {
	for _, tt := range []struct {
		name   string
		config string
		fetch  bool
	}{
		{name: "Default", fetch: true},
		{name: "Enabled", config: "startup-fetch = true", fetch: true},
		{name: "Disabled", config: "startup-fetch = false"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := logging.ContextWithLogger(t.Context(), slog.New(slog.DiscardHandler))
			root := filepath.Join(t.TempDir(), "mirrors")
			mirror := filepath.Join(root, "example.com", "org", "repo")
			upstream := createUpstreamAndMirror(t, mirror)
			old, err := exec.CommandContext(ctx, "git", "-C", mirror, "rev-parse", "HEAD").Output()
			assert.NoError(t, err)
			latest := commitUpstream(t, upstream, "updated")
			gitConfig := filepath.Join(t.TempDir(), "gitconfig")
			assert.NoError(t, exec.CommandContext(ctx, "git", "config", "--file", gitConfig,
				"url."+upstream+".insteadOf", "https://example.com/org/repo").Run())
			t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
			var config git.Config
			assert.NoError(t, hcl.Unmarshal([]byte(tt.config), &config))
			assert.NotZero(t, config.StartupFetch)
			assert.Equal(t, tt.fetch, *config.StartupFetch)
			c, err := cache.NewMemory(ctx, cache.MemoryConfig{MaxTTL: time.Hour})
			assert.NoError(t, err)
			defer c.Close()
			mux := newTestMux()
			cm := gitclone.NewManagerProvider(ctx, gitclone.Config{MirrorRoot: root}, nil)
			s, err := git.New(ctx, config, newTestScheduler(ctx, t), c, mux, cm,
				func() (*githubapp.TokenManager, error) { return nil, nil }, newTestSpools(t)) //nolint:nilnil
			assert.NoError(t, err)
			waitForReady(t, s)
			before, err := exec.CommandContext(ctx, "git", "-C", mirror, "rev-parse", "HEAD").Output()
			assert.NoError(t, err)
			if tt.fetch {
				assert.Equal(t, latest, strings.TrimSpace(string(before)))
			} else {
				assert.Equal(t, string(old), string(before))
				_, err = os.Stat(filepath.Join(mirror, "FETCH_HEAD"))
				assert.True(t, os.IsNotExist(err))
			}
			response := requestBundle(ctx, mux, strings.TrimSpace(string(old)))
			assert.Equal(t, http.StatusOK, response.Code)
			after, err := exec.CommandContext(ctx, "git", "-C", mirror, "rev-parse", "HEAD").Output()
			assert.NoError(t, err)
			assert.Equal(t, latest, strings.TrimSpace(string(after)))
		})
	}
}
