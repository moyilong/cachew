package strategy

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/alecthomas/errors"

	"github.com/block/cachew/internal/cache"
	"github.com/block/cachew/internal/logging"
	"github.com/block/cachew/internal/spool"
	"github.com/block/cachew/internal/strategy/handler"
)

// RegisterAndroidSDK registers the Android SDK caching strategy.
func RegisterAndroidSDK(r *Registry, spools spool.Provider) {
	Register(r, "android-sdk", "Caches Android SDK package downloads.", func(ctx context.Context, config AndroidSDKConfig, c cache.Cache, mux Mux) (*AndroidSDK, error) {
		registry, err := spools()
		if err != nil {
			return nil, errors.Wrap(err, "create spool registry")
		}
		return NewAndroidSDK(ctx, config, c, mux, registry)
	})
}

// androidSDKArchiveTTL retains versioned archives because their content never changes.
const androidSDKArchiveTTL = 365 * 24 * time.Hour

// AndroidSDKConfig separates mutable feed freshness from immutable archive retention.
type AndroidSDKConfig struct {
	// FeedTTL limits staleness of mutable XML feeds while versioned archives use a longer TTL.
	FeedTTL time.Duration `hcl:"feed-ttl,optional" help:"Cache TTL for mutable SDK feed XML files" default:"1h"`
}

// AndroidSDK gives mutable XML feeds shorter TTLs than versioned package archives.
type AndroidSDK struct {
	config AndroidSDKConfig
	cache  cache.Cache
	client *http.Client
}

var _ Strategy = (*AndroidSDK)(nil)

// NewAndroidSDK creates and registers the Android SDK strategy.
func NewAndroidSDK(ctx context.Context, config AndroidSDKConfig, c cache.Cache, mux Mux, spools *spool.Registry) (*AndroidSDK, error) {
	logger := logging.FromContext(ctx)

	s := &AndroidSDK{
		config: config,
		cache:  c,
		client: &http.Client{},
	}

	hdlr := handler.New(s.client, c, spools).
		CacheKey(func(r *http.Request) string {
			return s.buildOriginalURL(r)
		}).
		TTL(func(r *http.Request) time.Duration {
			if strings.HasSuffix(r.URL.Path, ".xml") {
				return s.config.FeedTTL
			}
			return androidSDKArchiveTTL
		}).
		Transform(func(r *http.Request) (*http.Request, error) {
			originalURL := s.buildOriginalURL(r)
			return http.NewRequestWithContext(r.Context(), http.MethodGet, originalURL, nil)
		})

	mux.Handle("GET /android-sdk/{host}/{path...}", hdlr)
	logger.InfoContext(ctx, "Android SDK strategy initialized", "feed_ttl", config.FeedTTL)
	return s, nil
}

// String implements the Strategy interface.
func (s *AndroidSDK) String() string { return "android-sdk" }

func (s *AndroidSDK) buildOriginalURL(r *http.Request) string {
	host := r.PathValue("host")
	path := r.PathValue("path")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: schemeHTTPS, Host: host, Path: path, RawQuery: r.URL.RawQuery}).String()
}
