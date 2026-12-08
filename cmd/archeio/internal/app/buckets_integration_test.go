//go:build !nointegration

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
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"testing"

	"k8s.io/registry.k8s.io/pkg/net/cloudcidrs"
)

func TestIntegrationCachedBlobChecker(t *testing.T) {
	t.Parallel()
	blobBase, bucketID := awsRegionToBlobBase("us-east-1", "")
	blobs := newCachedBlobChecker()
	testCases := []struct {
		Name         string
		BucketID     uint8
		BlobBase     string
		Digest       string
		ExpectExists bool
	}{
		{
			Name:         "known bucket entry",
			BucketID:     bucketID,
			BlobBase:     blobBase,
			Digest:       "sha256:da86e6ba6ca197bf6bc5e9d900febd906b133eaa4750e6bed647b0fbe50ed43e",
			ExpectExists: true,
		},
		// to cover the case that we get a cache hit
		{
			Name:         "same-known bucket entry",
			BucketID:     bucketID,
			BlobBase:     blobBase,
			Digest:       "sha256:da86e6ba6ca197bf6bc5e9d900febd906b133eaa4750e6bed647b0fbe50ed43e",
			ExpectExists: true,
		},
		{
			Name:         "known bucket, bad entry",
			BucketID:     0,
			BlobBase:     blobBase[:len(blobBase)-len("/containers/images/")] + "/c0ntainers/images/",
			Digest:       "sha256:da86e6ba6ca197bf6bc5e9d900febd906b133eaa4750e6bed647b0fbe50ed43e",
			ExpectExists: false,
		},
		{
			Name:         "bogus bucket on domain without webserver",
			BucketID:     0,
			BlobBase:     "http://bogus.k8s.io/",
			Digest:       "foo",
			ExpectExists: false,
		},
		// control character makes http.NewRequest fail URL parsing
		{
			Name:         "unparseable blob URL",
			BucketID:     0,
			BlobBase:     "http://bogus.k8s.io/",
			Digest:       "foo\nbar",
			ExpectExists: false,
		},
	}
	// run test cases in parallel and then serial
	// this populates the cache on the first run while doing parallel testing
	// and allows us to check cached behavior on the second run
	for i := range testCases {
		tc := testCases[i]
		t.Run(tc.Name, func(t *testing.T) {
			exists := blobs.BlobExistsBucket(tc.BucketID, tc.BlobBase, tc.Digest, "4bf92f3577b34da6a3ce929d0e0e4736")
			if exists != tc.ExpectExists {
				t.Fatalf("expected: %v but got: %v", tc.ExpectExists, exists)
			}
		})
	}
	for i := range testCases {
		tc := testCases[i]
		t.Run(tc.Name, func(t *testing.T) {
			exists := blobs.BlobExistsBucket(tc.BucketID, tc.BlobBase, tc.Digest, "")
			if exists != tc.ExpectExists {
				t.Fatalf("expected: %v but got: %v", tc.ExpectExists, exists)
			}
		})
	}
}

func TestIntegrationHeadStatusManifest(t *testing.T) {
	t.Parallel()
	// a known pause image index, Artifact Registry answers 404 if its media
	// type is not accepted
	const manifestURL = "https://europe-west3-docker.pkg.dev/v2/k8s-artifacts-prod/images/pause/manifests/sha256:ee6521f290b2168b6e0935a181d4cff9be1ac3f505666ef0e3c98fae8199917a"
	status, err := headStatus(manifestURL, "4bf92f3577b34da6a3ce929d0e0e4736")
	if err != nil {
		t.Fatalf("Failed to check %q: %v", manifestURL, err)
	}
	if status != http.StatusOK {
		t.Fatalf("expected status %d for %q, got: %d", http.StatusOK, manifestURL, status)
	}
}

func TestIntegrationAllBucketsValid(t *testing.T) {
	t.Parallel()
	// a known pause image blob
	const testBlob = "da86e6ba6ca197bf6bc5e9d900febd906b133eaa4750e6bed647b0fbe50ed43e"
	expectedDigest, err := hex.DecodeString(testBlob)
	if err != nil {
		t.Fatalf("Failed to decode test blob digest: %v", err)
	}
	// iterate all AWS regions and their mapped buckets
	ipInfos := cloudcidrs.AllIPInfos()
	for i := range ipInfos {
		ipInfo := ipInfos[i]
		// we only have bucket mappings for AWS currently
		// otherwise these are the deployed terraform defaults,
		// which are a subset of the buckets for AWS-external traffic
		// see also: https://github.com/kubernetes/registry.k8s.io/issues/194
		if ipInfo.Cloud != cloudcidrs.AWS {
			continue
		}
		// skip regions that aren't mapped and would've used the default
		blobBase, _ := awsRegionToBlobBase(ipInfo.Region, "")
		if blobBase == "" {
			continue
		}
		// for all remaining regions, fetch a real blob to make sure this
		// bucket will work
		t.Run(ipInfo.Region, func(t *testing.T) {
			t.Parallel()
			url := blobBase + "sha256:" + testBlob
			// nolint:gosec
			r, err := http.Get(url)
			if err != nil {
				t.Fatalf("Failed to get %q: %v", url, err)
			}
			defer r.Body.Close()
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("Failed to read body for %q: %v", url, err)
			}
			digest := sha256.Sum256(b)
			if !bytes.Equal(digest[:], expectedDigest) {
				t.Fatalf("Digest for %q was %q but expected %q", url, hex.EncodeToString(digest[:]), hex.EncodeToString(expectedDigest))
			}
		})
	}
}
