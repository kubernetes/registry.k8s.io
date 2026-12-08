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
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/registry.k8s.io/pkg/net/cloudcidrs"
)

func TestRegionToAWSRegionToHostURL(t *testing.T) {
	// ensure known regions return a configured bucket
	regions := []string{}
	for _, ipInfo := range cloudcidrs.AllIPInfos() {
		// AWS regions, excluding "GLOBAL" meta region, AWS US Gov Cloud and European Soveign Cloud
		if ipInfo.Cloud == cloudcidrs.AWS &&
			ipInfo.Region != "GLOBAL" && !strings.HasPrefix(ipInfo.Region, "us-gov-") && !strings.HasPrefix(ipInfo.Region, "eusc-") {
			regions = append(regions, ipInfo.Region)
		}
	}
	idToURL := make(map[uint8]string)
	urlToID := make(map[string]uint8)
	for _, region := range regions {
		blobBase, id := awsRegionToBlobBase(region, "")
		if blobBase == "" {
			t.Fatalf("received empty string for known region %q", region)
		}
		if id == 0 {
			t.Fatalf("expected non-zero bucketID for known region %q", region)
		}
		if prev, ok := idToURL[id]; ok && prev != blobBase {
			t.Fatalf("bucketID %d maps to multiple URLs: %q and %q", id, prev, blobBase)
		}
		if prev, ok := urlToID[blobBase]; ok && prev != id {
			t.Fatalf("bucket URL %q maps to multiple IDs: %d and %d", blobBase, prev, id)
		}
		idToURL[id] = blobBase
		urlToID[blobBase] = id
	}
	// test default region
	if blobBase, id := awsRegionToBlobBase("nonsensical-region", "____default____"); blobBase != "____default____" || id != 0 {
		t.Fatalf("unexpected default region result: (%q, %d)", blobBase, id)
	}
}

func TestBlobCache(t *testing.T) {
	var bc syncSet[string]
	k1 := "a-0123456789abcdef"
	k2 := "b-0123456789abcdef"
	bc.Put(k1)
	bc.Put(k1)
	bc.Put(k2)
	if !bc.Get(k1) || !bc.Get(k2) {
		t.Fatal("Cache did not contain keys we just put")
	}
	if bc.Get("bar") {
		t.Fatal("Cache contained key we did not put")
	}
	var bk syncSet[blobKey]
	bk1 := blobKey{bucketID: 1, digest: "sha256:aaa0123456789ab"}
	bk2 := blobKey{bucketID: 1, digest: "sha256:bbb0123456789ab"}
	bk.Put(bk1)
	bk.Put(bk1)
	bk.Put(bk2)
	if !bk.Get(bk1) || !bk.Get(bk2) || bk.Get(blobKey{bucketID: 2, digest: "missing"}) {
		t.Fatal("blobKey syncSet returned unexpected result")
	}
}

func TestCachedBlobCheckerLocalServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "sha256:exists") {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := newCachedBlobChecker()
	blobBase := srv.URL + "/containers/images/"
	if !c.BlobExistsBucket(0, blobBase, "sha256:exists", "trace1") {
		t.Fatal("expected existing blob to be found")
	}
	// cached hit via BlobExistsBucket
	if !c.BlobExistsBucket(0, blobBase, "sha256:exists", "trace1") {
		t.Fatal("expected cached blob hit via BlobExistsBucket")
	}
	if c.BlobExistsBucket(0, blobBase, "sha256:missing", "trace1") {
		t.Fatal("expected missing blob to return false")
	}
	// bad URL triggers headStatus request creation error
	if c.BlobExistsBucket(0, "://bad-url/", "sha256:bad", "trace1") {
		t.Fatal("expected invalid URL to return false")
	}
}
func TestHeadStatusAcceptsManifests(t *testing.T) {
	for _, mediaType := range []string{
		"application/vnd.oci.image.index.v1+json",
		"application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json",
		"application/vnd.docker.distribution.manifest.v2+json",
		// only accepted by */*
		"application/vnd.docker.distribution.manifest.v1+prettyjws",
		"application/vnd.oci.artifact.manifest.v1+json",
	} {
		t.Run(mediaType, func(t *testing.T) {
			t.Parallel()
			// like Artifact Registry, answer manifest requests with 404 if
			// the media type of the manifest is not accepted
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodHead {
					t.Errorf("unexpected method %q", r.Method)
				}
				for accepted := range strings.SplitSeq(r.Header.Get("Accept"), ",") {
					if accepted = strings.TrimSpace(accepted); accepted == mediaType || accepted == "*/*" {
						w.Header().Set("Content-Type", mediaType)
						return
					}
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			defer server.Close()
			status, err := headStatus(server.URL+"/v2/pause/manifests/sha256:da86e6ba6ca197bf6bc5e9d900febd906b133eaa4750e6bed647b0fbe50ed43e", "")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if status != http.StatusOK {
				t.Fatalf("expected status %d, got: %d", http.StatusOK, status)
			}
		})
	}
}
