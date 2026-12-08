/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package app

import (
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"k8s.io/klog/v2"
)

const (
	// upstreamMissingTTL is how long content missing in the regional
	// upstream is served from the signature upstream without checking
	// again, content may still be replicated to the regional upstream
	upstreamMissingTTL = 10 * time.Minute
	// upstreamMissingMaxEntries bounds the negative cache, clients can
	// request arbitrary digests
	upstreamMissingMaxEntries = 10000
	// upstreamFailureThreshold is the number of consecutive failed checks
	// after which checks are skipped for upstreamBreakerCooldown
	upstreamFailureThreshold = 5
	upstreamBreakerCooldown  = 30 * time.Second
)

// upstreamChecker checks if content addressed requests can be served by the
// regional upstream registry
type upstreamChecker interface {
	// Missing reports whether the regional upstream answered that
	// contentURL does not exist. Failed checks report false, so that the
	// request is served by the regional upstream as without a check.
	// traceID is propagated on the outbound probe for log correlation and
	// must not affect caching
	Missing(contentURL, traceID string) bool
	// MissingParts checks whether base+suffix is missing without building
	// base+suffix on cache hits.
	MissingParts(base, suffix, traceID string) bool
}

// cachedUpstreamChecker checks with an HTTP HEAD request if content exists in
// the regional upstream. Found content is immutable and cached forever,
// missing content is cached for upstreamMissingTTL. Concurrent checks for the
// same content are deduplicated, and consecutive failures skip checks for a
// while so that regional upstream outages don't stall requests.
type cachedUpstreamChecker struct {
	base  string
	found syncSet[string]
	group singleflight.Group
	v3    klog.Verbose

	mu        sync.RWMutex
	missing   map[string]time.Time
	sweepAt   time.Time
	failures  int
	openUntil time.Time

	// injectable for testing
	now  func() time.Time
	head func(url, traceID string) (int, error)
}

func newCachedUpstreamCheckerWithBase(base string) *cachedUpstreamChecker {
	return &cachedUpstreamChecker{
		base:    base,
		missing: map[string]time.Time{},
		now:     time.Now,
		head:    headStatus,
		v3:      klog.V(3),
	}
}

func (c *cachedUpstreamChecker) cacheKey(contentURL string) string {
	if c.base != "" {
		return strings.TrimPrefix(contentURL, c.base)
	}
	return contentURL
}

func (c *cachedUpstreamChecker) Missing(contentURL, traceID string) bool {
	return c.missingByParts(c.cacheKey(contentURL), "", contentURL, traceID)
}

// MissingParts checks if base+suffix is missing without concatenating base+suffix on cache hits.
func (c *cachedUpstreamChecker) MissingParts(base, suffix, traceID string) bool {
	if c.base != "" && base == c.base {
		return c.missingByParts(suffix, base, "", traceID)
	}
	return c.Missing(base+suffix, traceID)
}

func (c *cachedUpstreamChecker) missingByParts(key, base, contentURL, traceID string) bool {
	if c.found.Get(key) {
		return false
	}
	now := c.now()
	c.mu.RLock()
	expiry, cached := c.missing[key]
	open := now.Before(c.openUntil)
	c.mu.RUnlock()
	if cached && now.Before(expiry) {
		if c.v3.Enabled() {
			if contentURL == "" {
				contentURL = base + key
			}
			c.v3.InfoS("content found in upstream missing cache", "url", contentURL, "traceID", traceID)
		}
		return true
	}
	if contentURL == "" {
		contentURL = base + key
	}
	if open {
		if c.v3.Enabled() {
			c.v3.InfoS("skipping upstream check, recent checks failed", "url", contentURL, "traceID", traceID)
		}
		return false
	}
	// Clone key before singleflight/caching so positive and negative caches
	// never retain the backing request URI buffer.
	key = strings.Clone(key)
	missing, _, _ := c.group.Do(key, func() (any, error) {
		return c.check(key, contentURL, traceID), nil
	})
	return missing.(bool)
}

func (c *cachedUpstreamChecker) check(key, contentURL, traceID string) bool {
	if c.v3.Enabled() {
		c.v3.InfoS("content not yet in upstream existence cache; checking remote", "url", contentURL, "traceID", traceID)
	}
	status, err := c.head(contentURL, traceID)
	if err == nil && status == http.StatusOK {
		// populate lock-free found set outside c.mu
		c.found.Put(key)
		c.mu.Lock()
		c.failures = 0
		delete(c.missing, key)
		c.mu.Unlock()
		return false
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case err == nil && status == http.StatusNotFound:
		c.failures = 0
		c.putMissing(key, now)
		return true
	case err == nil && status >= 400 && status < 500 && status != http.StatusTooManyRequests:
		// the upstream answered, for example 400 for a malformed digest,
		// which clients can send at will, so it must not trip the breaker
		if c.v3.Enabled() {
			c.v3.InfoS("upstream rejected content check", "url", contentURL, "status", status, "traceID", traceID)
		}
		c.failures = 0
		return false
	}
	if c.v3.Enabled() {
		c.v3.InfoS("failed to check upstream content", "url", contentURL, "status", status, "err", err, "traceID", traceID)
	}
	c.failures++
	if c.failures >= upstreamFailureThreshold {
		klog.InfoS("skipping upstream checks after consecutive failures", "failures", c.failures, "cooldown", upstreamBreakerCooldown)
		c.failures = 0
		c.openUntil = now.Add(upstreamBreakerCooldown)
	}
	return false
}

// putMissing caches contentURL as missing, c.mu must be held
func (c *cachedUpstreamChecker) putMissing(contentURL string, now time.Time) {
	if len(c.missing) >= upstreamMissingMaxEntries {
		// a full cache is only swept once its earliest entry expired
		if now.Before(c.sweepAt) {
			return
		}
		c.sweepAt = now.Add(upstreamMissingTTL)
		for u, expiry := range c.missing {
			if !now.Before(expiry) {
				delete(c.missing, u)
			} else if expiry.Before(c.sweepAt) {
				c.sweepAt = expiry
			}
		}
		if len(c.missing) >= upstreamMissingMaxEntries {
			return
		}
	}
	c.missing[contentURL] = now.Add(upstreamMissingTTL)
}
