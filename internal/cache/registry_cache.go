// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cache

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	configpkg "gitea.dev/codespace/internal/config"
	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/registry/handlers"
	storagedriver "github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/factory"
	// Storage drivers register themselves with the distribution factory.
	_ "github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
	_ "github.com/distribution/distribution/v3/registry/storage/driver/s3-aws"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sys/unix"
)

type registryCache struct {
	id                   string
	role                 string
	storageDir           string
	storageConfig        configpkg.CacheStorageConfig
	drivers              map[string]storagedriver.StorageDriver // upstream host, or the empty key for builds
	maxBytes             int64
	minFreeBytes         int64
	maxAge               time.Duration
	gcInterval           time.Duration
	lastCleanup          time.Time // owned by the maintenance loop
	secret               []byte
	tokenKey             []byte
	upstreams            map[string]registryCacheUpstream
	handler              http.Handler
	registries           []*handlers.App
	storageLock          *os.File
	maintenance          sync.RWMutex
	maintenanceRequested atomic.Bool
	sessionsMu           sync.Mutex
	sessions             map[[sha256.Size]byte]sessionEntry
	statusMu             sync.Mutex
	status               Status
}

type registryCacheUpstream struct {
	host  string
	allow []string
}

// newRegistryCache opens a registry with scoped authorization supplied by the Manager client.
// The caller must close it to release its storage lock and upstream registries.
func newRegistryCache(ctx context.Context, config configpkg.CacheConfig, cacheKey string, tokenKey []byte) (*registryCache, error) {
	cache, err := parseRegistryConfig(config)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cacheKey) == "" || len(tokenKey) < 32 {
		return nil, fmt.Errorf("cache registry keys are invalid")
	}
	if cache.storageConfig.Driver == "filesystem" {
		if err := os.MkdirAll(cache.storageDir, 0o700); err != nil {
			return nil, fmt.Errorf("create cache registry storage: %w", err)
		}
		lock, err := os.OpenFile(filepath.Join(cache.storageDir, "registry.lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			_ = lock.Close()
			return nil, fmt.Errorf("lock registry cache storage: %w", err)
		}
		cache.storageLock = lock
	}
	cache.secret = []byte(cacheKey)
	cache.tokenKey = append([]byte(nil), tokenKey...)
	roots := []string{""}
	if config.Role == configpkg.RoleImageMirror {
		roots = slices.Sorted(maps.Keys(config.Upstreams))
	}
	cache.drivers = make(map[string]storagedriver.StorageDriver, len(roots))
	for _, root := range roots {
		driver, err := factory.Create(ctx, config.Storage.Driver, cache.storageParameters(root))
		if err == nil {
			err = probeStorage(ctx, driver)
		}
		if err != nil {
			_ = cache.Close()
			return nil, fmt.Errorf("open %s storage %q: %w", config.Role, root, err)
		}
		cache.drivers[root] = driver
	}
	cache.handler = cache.wrapDistributionHandler(ctx)
	return cache, nil
}

// probeStorage verifies write and delete access before the service advertises
// readiness. Mirror and build components each probe only their own storage.
func probeStorage(ctx context.Context, driver storagedriver.StorageDriver) error {
	probe := "/health/" + rand.Text()
	if err := driver.PutContent(ctx, probe, []byte("ready")); err != nil {
		return fmt.Errorf("check cache storage: %w", err)
	}
	if err := driver.Delete(ctx, probe); err != nil {
		return fmt.Errorf("remove cache storage probe: %w", err)
	}
	return nil
}

func parseRegistryConfig(registry configpkg.CacheConfig) (*registryCache, error) {
	if !registry.Enabled {
		return nil, fmt.Errorf("cache registry is disabled")
	}
	if err := registry.ValidateRole(); err != nil {
		return nil, err
	}
	maxBytes, minFreeBytes, err := registry.StorageLimits()
	if err != nil {
		return nil, err
	}
	upstreams := make(map[string]registryCacheUpstream, len(registry.Upstreams))
	for host, upstream := range registry.Upstreams {
		upstreams[configpkg.CacheUpstreamID(host)] = registryCacheUpstream{
			host:  host,
			allow: slices.Clone(upstream.Allow),
		}
	}
	cache := &registryCache{
		id:            registry.ID,
		role:          registry.Role,
		storageDir:    filepath.Join(registry.Storage.Path, registry.ID),
		storageConfig: registry.Storage,
		maxBytes:      maxBytes,
		minFreeBytes:  minFreeBytes,
		maxAge:        registry.MaxAge.ToStdlib(),
		gcInterval:    registry.GCInterval.ToStdlib(),
		upstreams:     upstreams,
	}
	return cache, nil
}

func (c *registryCache) Close() error {
	var errs []error
	for _, registry := range c.registries {
		errs = append(errs, registry.Shutdown())
	}
	if c.storageLock != nil {
		errs = append(errs, c.storageLock.Close())
	}
	return errors.Join(errs...)
}

func (c *registryCache) storageParameters(mirror string) map[string]any {
	root := "builds"
	if mirror != "" {
		root = path.Join("mirrors", mirror)
	}
	if c.storageConfig.Driver == "filesystem" {
		return map[string]any{"rootdirectory": filepath.Join(c.storageDir, root)}
	}
	s3 := c.storageConfig.S3
	return map[string]any{"bucket": s3.Bucket, "region": s3.Region, "regionendpoint": s3.Endpoint, "forcepathstyle": s3.ForcePathStyle, "accesskey": s3.AccessKey, "secretkey": s3.SecretKey, "rootdirectory": path.Join(s3.Prefix, c.id, root)}
}

func (c *registryCache) distributionConfig(upstream string) *configuration.Configuration {
	config := &configuration.Configuration{
		Version: "0.1",
		Storage: configuration.Storage{
			c.storageConfig.Driver: configuration.Parameters(c.storageParameters(upstream)),
			"redirect":             configuration.Parameters{"disable": true},
			"delete":               configuration.Parameters{"enabled": true},
			"maintenance": configuration.Parameters{
				"uploadpurging": map[any]any{
					"enabled":  false,
					"age":      "24h",
					"interval": "1h",
					"dryrun":   false,
				},
			},
		},
	}
	config.Log.AccessLog.Disabled = true
	config.Log.Level = "error"
	config.HTTP.Secret = string(c.secret)
	return config
}

func (c *registryCache) wrapDistributionHandler(ctx context.Context) http.Handler {
	var app *handlers.App
	if c.role == configpkg.RoleBuildCache {
		app = handlers.NewApp(ctx, c.distributionConfig(""))
		c.registries = append(c.registries, app)
	}
	mirrors := make(map[string]*handlers.App, len(c.upstreams))
	localMirrors := make(map[string]*handlers.App, len(c.upstreams))
	for upstreamID, upstream := range c.upstreams {
		remoteURL := "https://" + upstream.host
		if upstream.host == "docker.io" {
			remoteURL = "https://registry-1.docker.io"
		}
		local := handlers.NewApp(ctx, c.distributionConfig(upstream.host))
		localMirrors[upstreamID] = local
		c.registries = append(c.registries, local)
		// The Manager-authorized maintenance pass owns all storage deletion.
		ttl := time.Duration(0)
		proxyConfig := c.distributionConfig(upstream.host)
		proxyConfig.Proxy = configuration.Proxy{RemoteURL: remoteURL, TTL: &ttl}
		proxy := handlers.NewApp(ctx, proxyConfig)
		mirrors[upstreamID] = proxy
		c.registries = append(c.registries, proxy)
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		// A maintenance pass first marks the cache unavailable to new requests,
		// then waits for existing requests to leave the read section.
		if c.maintenanceRequested.Load() || !c.maintenance.TryRLock() {
			writer.Header().Set("Retry-After", "30")
			http.Error(writer, "cache registry maintenance in progress", http.StatusServiceUnavailable)
			return
		}
		defer c.maintenance.RUnlock()
		repository, action := registryRequestScope(request)
		if err := c.authorize(request, repository, action); err != nil {
			writer.Header().Set("WWW-Authenticate", registryAuthenticationChallenge)
			http.Error(writer, err.Error(), http.StatusUnauthorized)
			return
		}
		if action == "ping" {
			writer.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
			writer.Header().Set("Content-Type", "application/json")
			if request.Method == http.MethodGet {
				_, _ = writer.Write([]byte("{}"))
			}
			return
		}
		mirrorRepository, mirrored := strings.CutPrefix(repository, "mirror/")
		lowSpace := false
		if action == "push" || mirrored {
			var err error
			lowSpace, err = c.lowDiskSpace()
			lowSpace = lowSpace || err != nil
			if lowSpace && action == "push" {
				http.Error(writer, "cache disk free space is below the write threshold", http.StatusServiceUnavailable)
				return
			}
		}
		if mirrored {
			upstreamID, _, _ := strings.Cut(mirrorRepository, "/")
			forward := request.Clone(request.Context())
			forward.URL.Path = "/v2/" + strings.TrimPrefix(request.URL.Path, "/v2/mirror/"+upstreamID+"/")
			forward.URL.RawPath = ""
			forward.Header.Del("Authorization")
			if lowSpace {
				// Immutable reads can use local storage without downloading or
				// refreshing a mutable tag. A miss lets the client fall back.
				if _, err := digest.Parse(path.Base(forward.URL.Path)); err != nil {
					http.Error(writer, "cache disk free space is below the write threshold", http.StatusServiceUnavailable)
					return
				}
				localMirrors[upstreamID].ServeHTTP(writer, forward)
				return
			}
			mirrors[upstreamID].ServeHTTP(writer, forward)
			return
		}
		app.ServeHTTP(writer, request)
	})
}
