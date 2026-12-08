/*
Copyright 2022 The Kubernetes Authors.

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

	"k8s.io/klog/v2"
)

// awsRegionToBlobBase returns the S3 blob base URL (including "/containers/images/")
// and a stable compact bucket ID (0 for defaultBlobBase, 1..32 for known AWS regional buckets).
func awsRegionToBlobBase(region, defaultBlobBase string) (string, uint8) {
	switch region {
	// each of these has the region in which we have a bucket listed first
	// and then additional regions we're mapping to that bucket
	// based roughly on physical adjacency (and therefore _presumed_ latency)
	//
	// As of late 2025, we don't have access to cn-northwest-1 or cn-north-1 regions as they are part of the aws-cn partition.
	// So we are mapping them to ap-east-1(Hong Kong) for now.
	// aws ec2 describe-regions --all-regions --query "Regions[].RegionName" --output json | jq .[] | awk '{print $0","}' | sort --version-sort

	// Africa (Cape Town)
	case "af-south-1":
		return "https://prod-registry-k8s-io-af-south-1.s3.dualstack.af-south-1.amazonaws.com/containers/images/", 1
	// Asia Pacific (Hong Kong) and China Regions
	case "ap-east-1", "cn-northwest-1", "cn-north-1":
		return "https://prod-registry-k8s-io-ap-east-1.s3.dualstack.ap-east-1.amazonaws.com/containers/images/", 2
	// Asia Pacific (Taipei)
	case "ap-east-2":
		return "https://prod-registry-k8s-io-ap-east-1.s3.dualstack.ap-east-1.amazonaws.com/containers/images/", 2
	// Asia Pacific (Tokyo)
	case "ap-northeast-1":
		return "https://prod-registry-k8s-io-ap-northeast-1.s3.dualstack.ap-northeast-1.amazonaws.com/containers/images/", 3
	// Asia Pacific (Seoul)
	case "ap-northeast-2":
		return "https://prod-registry-k8s-io-ap-northeast-2.s3.dualstack.ap-northeast-2.amazonaws.com/containers/images/", 4
	// Asia Pacific (Osaka)
	case "ap-northeast-3":
		return "https://prod-registry-k8s-io-ap-northeast-3.s3.dualstack.ap-northeast-3.amazonaws.com/containers/images/", 5
	// Asia Pacific (Singapore)
	case "ap-southeast-1":
		return "https://prod-registry-k8s-io-ap-southeast-1.s3.dualstack.ap-southeast-1.amazonaws.com/containers/images/", 6
	// Asia Pacific (Sydney)
	case "ap-southeast-2":
		return "https://prod-registry-k8s-io-ap-southeast-2.s3.dualstack.ap-southeast-2.amazonaws.com/containers/images/", 7
	// Asia Pacific (Jakarta)
	case "ap-southeast-3":
		return "https://prod-registry-k8s-io-ap-southeast-3.s3.dualstack.ap-southeast-3.amazonaws.com/containers/images/", 8
	// Asia Pacific (Melbourne)
	case "ap-southeast-4":
		return "https://prod-registry-k8s-io-ap-southeast-4.s3.dualstack.ap-southeast-4.amazonaws.com/containers/images/", 9
	// Asia Pacific (Singapore)
	case "ap-southeast-5":
		return "https://prod-registry-k8s-io-ap-southeast-5.s3.dualstack.ap-southeast-5.amazonaws.com/containers/images/", 10
	// Asia Pacific (New Zealand)
	case "ap-southeast-6":
		return "https://prod-registry-k8s-io-ap-southeast-6.s3.dualstack.ap-southeast-6.amazonaws.com/containers/images/", 11
	// Asia Pacific (Thailand)
	case "ap-southeast-7":
		return "https://prod-registry-k8s-io-ap-southeast-7.s3.dualstack.ap-southeast-7.amazonaws.com/containers/images/", 12
	// Asia Pacific (Mumbai)
	case "ap-south-1":
		return "https://prod-registry-k8s-io-ap-south-1.s3.dualstack.ap-south-1.amazonaws.com/containers/images/", 13
	// Asia Pacific (Hyderabad)
	case "ap-south-2":
		return "https://prod-registry-k8s-io-ap-south-2.s3.dualstack.ap-south-2.amazonaws.com/containers/images/", 14
	// Canada (Central)
	case "ca-central-1":
		return "https://prod-registry-k8s-io-ca-central-1.s3.dualstack.ca-central-1.amazonaws.com/containers/images/", 15
	// Canada (Calgary)
	case "ca-west-1":
		return "https://prod-registry-k8s-io-ca-west-1.s3.dualstack.ca-west-1.amazonaws.com/containers/images/", 16
	// Europe (Frankfurt)
	case "eu-central-1":
		return "https://prod-registry-k8s-io-eu-central-1.s3.dualstack.eu-central-1.amazonaws.com/containers/images/", 17
	// Europe (Zurich)
	case "eu-central-2":
		return "https://prod-registry-k8s-io-eu-central-2.s3.dualstack.eu-central-2.amazonaws.com/containers/images/", 18
	// Europe (Stockholm)
	case "eu-north-1":
		return "https://prod-registry-k8s-io-eu-north-1.s3.dualstack.eu-north-1.amazonaws.com/containers/images/", 19
	// Europe (Milan)
	case "eu-south-1":
		return "https://prod-registry-k8s-io-eu-south-1.s3.dualstack.eu-south-1.amazonaws.com/containers/images/", 20
	// Europe (Spain)
	case "eu-south-2":
		return "https://prod-registry-k8s-io-eu-south-2.s3.dualstack.eu-south-2.amazonaws.com/containers/images/", 21
	// Europe (Ireland)
	case "eu-west-1":
		return "https://prod-registry-k8s-io-eu-west-1.s3.dualstack.eu-west-1.amazonaws.com/containers/images/", 22
	// Europe (London)
	case "eu-west-2":
		return "https://767373bbdcb8270361b96548387bf2a9ad0d48758c35-eu-west-2.s3.dualstack.eu-west-2.amazonaws.com/containers/images/", 23
	// Europe (Paris)
	case "eu-west-3":
		return "https://prod-registry-k8s-io-eu-west-3.s3.dualstack.eu-west-3.amazonaws.com/containers/images/", 24
	// Israel (Tel Aviv)
	case "il-central-1":
		return "https://prod-registry-k8s-io-il-central-1.s3.dualstack.il-central-1.amazonaws.com/containers/images/", 25
	// Middle East (UAE) and Middle East (Bahrain)
	case "me-central-1", "me-south-1":
		return "https://prod-registry-k8s-io-me-central-1.s3.dualstack.me-central-1.amazonaws.com/containers/images/", 26
	// Mexico (Central)
	case "mx-central-1":
		return "https://prod-registry-k8s-io-mx-central-1.s3.dualstack.mx-central-1.amazonaws.com/containers/images/", 27
	// South America (São Paulo)
	case "sa-east-1":
		return "https://prod-registry-k8s-io-sa-east-1.s3.dualstack.sa-east-1.amazonaws.com/containers/images/", 28
	// US East (N. Virginia)
	case "us-east-1":
		return "https://prod-registry-k8s-io-us-east-1.s3.dualstack.us-east-1.amazonaws.com/containers/images/", 29
	// US East (Ohio)
	case "us-east-2":
		return "https://prod-registry-k8s-io-us-east-2.s3.dualstack.us-east-2.amazonaws.com/containers/images/", 30
	// US West (N. California)
	case "us-west-1":
		return "https://prod-registry-k8s-io-us-west-1.s3.dualstack.us-west-1.amazonaws.com/containers/images/", 31
	// US West (Oregon)
	case "us-west-2":
		return "https://prod-registry-k8s-io-us-west-2.s3.dualstack.us-west-2.amazonaws.com/containers/images/", 32
	default:
		return defaultBlobBase, 0
	}
}

// blobChecker checks if an OCI blob exists in backing storage, possibly with caching.
type blobChecker interface {
	// BlobExistsBucket checks existence by compact (bucketID, digest) key
	// without building or hashing the full S3 URL on cache hits.
	// traceID is propagated on the outbound existence probe for log
	// correlation and must not affect caching.
	BlobExistsBucket(bucketID uint8, blobBase, digest, traceID string) bool
}

// cachedBlobChecker caches confirmed S3 blob existence using lock-free reads.
type cachedBlobChecker struct {
	byKey syncSet[blobKey]
	v3    klog.Verbose
}

func newCachedBlobChecker() *cachedBlobChecker {
	return &cachedBlobChecker{
		v3: klog.V(3),
	}
}

// syncSet is a grow-only set backed by sync.Map for lock-free reads and O(1) inserts.
type syncSet[K comparable] struct {
	m sync.Map
}

type blobKey struct {
	bucketID uint8
	digest   string
}

func (b *syncSet[K]) Get(k K) bool {
	_, exists := b.m.Load(k)
	return exists
}

func (b *syncSet[K]) Put(k K) {
	b.m.Store(k, struct{}{})
}

// BlobExistsBucket checks existence by compact (bucketID, digest) key without
// building or hashing the full S3 URL on cache hits.
func (c *cachedBlobChecker) BlobExistsBucket(bucketID uint8, blobBase, digest, traceID string) bool {
	key := blobKey{bucketID: bucketID, digest: digest}
	if c.byKey.Get(key) {
		if c.v3.Enabled() {
			c.v3.InfoS("blob found in existence cache", "url", blobBase+digest, "traceID", traceID)
		}
		return true
	}
	if c.probeRemote(blobBase+digest, traceID) {
		// Clone digest on insert so the cache never retains r.URL.Path's backing buffer.
		key.digest = strings.Clone(digest)
		c.byKey.Put(key)
		return true
	}
	return false
}

func (c *cachedBlobChecker) probeRemote(blobURL, traceID string) bool {
	if c.v3.Enabled() {
		c.v3.InfoS("blob not yet in existence cache; checking remote", "url", blobURL, "traceID", traceID)
	}
	status, err := headStatus(blobURL, traceID)
	// fallback to assuming blob is unavailable on errors
	if err != nil {
		if c.v3.Enabled() {
			c.v3.InfoS("failed to check remote blob", "url", blobURL, "err", err, "traceID", traceID)
		}
		return false
	}
	// if the blob exists it HEAD should return 200 OK
	// this is true for S3 and for OCI registries
	if status == http.StatusOK {
		return true
	}
	if c.v3.Enabled() {
		c.v3.InfoS("remote blob check returned non-OK status", "url", blobURL, "status", status, "traceID", traceID)
	}
	return false
}

// headAccept is the Accept header of HEAD checks. Artifact Registry answers
// manifest requests with 404 if the media type of the manifest is not
// accepted, even if the manifest exists. */* covers the remaining types, for
// example Docker schema1. Blob requests ignore it.
const headAccept = "application/vnd.oci.image.index.v1+json, " +
	"application/vnd.oci.image.manifest.v1+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.docker.distribution.manifest.v2+json, " +
	"*/*"

var (
	// headClient shares http.DefaultTransport and holds no per-request state.
	headClient       = &http.Client{Timeout: 5 * time.Second}
	headUserAgent    = []string{"archeio/1.0"}
	headAcceptValues = []string{headAccept}
)

// headStatus performs an HTTP HEAD request against url and returns the
// response status code
func headStatus(url, traceID string) (int, error) {
	// carry the trace ID on the probe so backend access logs can be
	// correlated, the bare url remains the cache key
	req, err := http.NewRequest(http.MethodHead, withTraceID(url, traceID), nil) //nolint:gosec // url is built from configured S3/upstream hosts
	if err != nil {
		return 0, err
	}
	req.Header["User-Agent"] = headUserAgent
	req.Header["Accept"] = headAcceptValues
	r, err := headClient.Do(req) //nolint:gosec // url is built from configured S3/upstream hosts
	if err != nil {
		return 0, err
	}
	r.Body.Close()
	return r.StatusCode, nil
}
