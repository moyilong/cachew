package strategy

import (
	"context"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alecthomas/errors"

	"github.com/block/cachew/internal/cache"
	"github.com/block/cachew/internal/httputil"
	"github.com/block/cachew/internal/spool"
	"github.com/block/cachew/internal/strategy/handler"
)

// RegisterHost registers the host strategy, which caches GET requests proxied to a single upstream host.
func RegisterHost(r *Registry, spools spool.Provider) {
	Register(r, "host", "A generic host-based proxying strategy.", func(ctx context.Context, config HostConfig, c cache.Cache, mux Mux) (*Host, error) {
		if config.CachePolicy == nil {
			config.CachePolicy = r.DefaultCachePolicy
		}
		registry, err := spools()
		if err != nil {
			return nil, errors.Wrap(err, "create spool registry")
		}
		return NewHost(ctx, config, c, mux, registry)
	})
}

// HostConfig represents the configuration for the Host strategy.
//
// A target of "https://github.com/" mounts the strategy under "/github.com"; Hosts adds direct hostname routes.
type HostConfig struct {
	CachePolicy *handler.CachePolicy `hcl:"cache-policy,block"`
	Target      string               `hcl:"target,label" help:"The target URL to proxy requests to."`
	Aliases     []string             `hcl:"aliases,optional" help:"Additional hostnames to serve as aliases for the target."`
	Hosts       []string             `hcl:"hosts,optional" help:"Hostnames to serve this target on directly, without a path prefix."`
	Headers     map[string]string    `hcl:"headers,optional" help:"Headers to add to upstream requests."`
	Fallbacks   []HostFallbackConfig `hcl:"fallback,block" help:"Ordered, trusted fallback upstreams."`
}

// HostFallbackConfig maps a primary path prefix to a trusted mirror URL.
type HostFallbackConfig struct {
	Target     string `hcl:"target,label" help:"Fallback base URL."`
	PathPrefix string `hcl:"path-prefix,optional" help:"Primary path prefix to replace with the fallback URL path (defaults to /)."`
}

// The Host [Strategy] forwards all GET requests to the specified host, caching the response payloads.
type Host struct {
	target   *url.URL
	cache    cache.Cache
	client   *http.Client
	prefixes []string
	hosts    []string
	headers  map[string]string
}

var _ Strategy = (*Host)(nil)

// NewHost creates a Host strategy and registers its route under the target's host and path on mux.
func NewHost(_ context.Context, config HostConfig, cache cache.Cache, mux Mux, spools *spool.Registry) (*Host, error) {
	if err := config.CachePolicy.Validate(); err != nil {
		return nil, errors.Wrap(err, "invalid cache policy")
	}
	u, err := url.Parse(config.Target)
	if err != nil {
		return nil, errors.Errorf("invalid target URL: %w", err)
	}
	prefix := "/" + u.Host + u.EscapedPath()
	prefixes := []string{prefix}
	seenPrefixes := map[string]struct{}{prefix: {}}
	for _, alias := range config.Aliases {
		if err := httputil.ValidatePathSegment(alias); err != nil {
			return nil, errors.Wrapf(err, "invalid host alias %q", alias)
		}
		aliasPrefix := "/" + alias + u.EscapedPath()
		if _, seen := seenPrefixes[aliasPrefix]; seen {
			return nil, errors.Errorf("duplicate host alias %q", alias)
		}
		seenPrefixes[aliasPrefix] = struct{}{}
		prefixes = append(prefixes, aliasPrefix)
	}
	hosts := make([]string, 0, len(config.Hosts))
	seenHosts := make(map[string]struct{}, len(config.Hosts))
	for _, host := range config.Hosts {
		if err := validateHostRoute(host); err != nil {
			return nil, errors.Wrapf(err, "invalid host route %q", host)
		}
		if _, seen := seenHosts[host]; seen {
			return nil, errors.Errorf("duplicate host route %q", host)
		}
		seenHosts[host] = struct{}{}
		hosts = append(hosts, host)
	}
	h := &Host{
		target:   u,
		cache:    cache,
		client:   &http.Client{},
		prefixes: prefixes,
		hosts:    hosts,
		headers:  config.Headers,
	}

	if len(config.Fallbacks) > 0 {
		transport := &hostFallbackTransport{client: &http.Client{Transport: http.DefaultTransport}}
		for _, config := range config.Fallbacks {
			target, err := url.Parse(config.Target)
			if err != nil || target.Host == "" || (target.Scheme != schemeHTTP && target.Scheme != schemeHTTPS) ||
				target.User != nil || target.RawQuery != "" || target.Fragment != "" {
				return nil, errors.Errorf("invalid fallback URL %q: expected an HTTP(S) base URL without credentials, query or fragment", config.Target)
			}
			pathPrefix := strings.TrimSuffix(config.PathPrefix, "/")
			if pathPrefix != "" && !strings.HasPrefix(pathPrefix, "/") {
				return nil, errors.Errorf("invalid fallback path-prefix %q: must start with /", config.PathPrefix)
			}
			transport.fallbacks = append(transport.fallbacks, hostFallback{target: target, prefix: pathPrefix})
		}
		h.client.Transport = transport
	}

	hdlr := handler.New(h.client, cache, spools).CachePolicy(config.CachePolicy).Metrics("host", u.Hostname()).
		CacheKey(func(r *http.Request) string {
			return h.buildTargetURL(r).String()
		}).
		Transform(func(r *http.Request) (*http.Request, error) {
			if err := httputil.ValidatePath(r.URL.Path); err != nil {
				return nil, httputil.Errorf(http.StatusBadRequest, "%w", err)
			}
			targetURL := h.buildTargetURL(r)
			req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, targetURL.String(), nil)
			if err != nil {
				return nil, errors.Wrap(err, "creating upstream request")
			}
			for k, v := range h.headers {
				req.Header.Set(k, v)
			}
			return req, nil
		})

	for _, routePrefix := range prefixes {
		mux.Handle("GET "+routePrefix+"/", hdlr)
	}
	for _, host := range hosts {
		mux.Handle("GET "+host+"/", hdlr)
	}
	return h, nil
}

func (d *Host) String() string { return "host:" + d.target.Host + d.target.Path }

func (d *Host) buildTargetURL(r *http.Request) *url.URL {
	path := r.URL.Path
	if !d.isHostBasedRequest(r) {
		for _, prefix := range d.prefixes {
			if len(path) >= len(prefix) && (len(path) == len(prefix) || path[len(prefix)] == '/') {
				path = path[len(prefix):]
				break
			}
		}
	}
	if path == "" {
		path = "/"
	}

	targetURL := *d.target
	targetURL.Path = path
	targetURL.RawPath = ""
	targetURL.RawQuery = r.URL.RawQuery
	return &targetURL
}

func (d *Host) isHostBasedRequest(r *http.Request) bool {
	host := r.Host
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		host = parsed
	} else if strings.Count(host, ":") == 1 {
		host, _, _ = strings.Cut(host, ":")
	}
	return slices.Contains(d.hosts, host)
}

func validateHostRoute(host string) error {
	if host == "" {
		return errors.New("must not be empty")
	}
	u, err := url.Parse("//" + host)
	if err != nil || u.Host != host || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return errors.New("must be a hostname, optionally with a port")
	}
	return nil
}

type hostFallback struct {
	target *url.URL
	prefix string
}

type hostFallbackTransport struct {
	client    *http.Client
	fallbacks []hostFallback
}

func (t *hostFallbackTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	var retryAt time.Time
	do := func(req *http.Request) (*http.Response, error) {
		resp, err := t.client.Do(req)
		if err == nil && resp.StatusCode == http.StatusTooManyRequests {
			until, valid := httputil.RetryAfterDeadline(resp.Header.Get("Retry-After"), time.Now(), 0)
			if valid && (retryAt.IsZero() || until.Before(retryAt)) {
				retryAt = until
			}
		}
		return resp, errors.WithStack(err)
	}
	resp, err := do(r)
	for _, fallback := range t.fallbacks {
		if r.Context().Err() != nil || (err == nil && !httputil.RetryableStatus(resp.StatusCode)) {
			break
		}
		path := r.URL.Path
		if fallback.prefix != "" && path != fallback.prefix && !strings.HasPrefix(path, fallback.prefix+"/") {
			continue
		}
		if resp != nil {
			const maxDrain = 2 << 10
			if resp.ProtoMajor == 1 && resp.ContentLength <= maxDrain {
				body := resp.Body
				closed := make(chan struct{})
				timer := time.AfterFunc(100*time.Millisecond, func() {
					_ = body.Close()
					close(closed)
				})
				_, _ = io.CopyN(io.Discard, body, maxDrain) //nolint:errcheck // A failed drain must not prevent fallback.
				if !timer.Stop() {
					<-closed
				}
			}
			_ = resp.Body.Close()
		}
		req := r.Clone(r.Context())
		target := *fallback.target
		target.Path = strings.TrimSuffix(target.Path, "/") + "/" + strings.TrimPrefix(strings.TrimPrefix(path, fallback.prefix), "/")
		target.RawPath = ""
		target.RawQuery = r.URL.RawQuery
		req.URL = &target
		req.Host = ""
		resp, err = do(req)
	}
	if err == nil && resp.StatusCode == http.StatusTooManyRequests && !retryAt.IsZero() {
		resp.Header.Set("Retry-After", strconv.FormatInt(int64(math.Ceil(max(0, time.Until(retryAt).Seconds()))), 10))
	}
	return resp, errors.WithStack(err)
}
