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
	"bytes"
	"encoding/json"
	"flag"
	"net/http/httptest"
	"testing"

	"github.com/go-logr/zapr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"k8s.io/klog/v2"

	"k8s.io/registry.k8s.io/pkg/net/cloudcidrs"
)

func TestTrackPullEventDisabledVerbosity(t *testing.T) {
	t.Parallel()
	r := httptest.NewRequest("GET", "http://localhost:8080/v2/pause/blobs/sha256:abc", nil)
	newPullTracker().trackAction(r, "4bf92f3577b34da6a3ce929d0e0e4736", "upstream", nil, "pause", "blobs", "sha256:abc")
}

// TestTrackPullEventPaths covers both the zapr fast path (ContextualLogger)
// and the klog.V(1) fallback path, asserting exact caller lines and JSON fields.
func TestTrackPullEventPaths(t *testing.T) {
	if flag.Lookup("v") == nil {
		klog.InitFlags(nil)
	}
	prevV := flag.Lookup("v").Value.String()
	if err := flag.Set("v", "1"); err != nil {
		t.Fatalf("set -v=1: %v", err)
	}
	defer func() {
		klog.ClearLogger()
		_ = flag.Set("v", prevV)
	}()
	t.Setenv("K_SERVICE", "test-svc")

	r := httptest.NewRequest("GET", "http://localhost:8080/v2/pause/blobs/sha256:abc", nil)
	r.Header.Set("User-Agent", "test-ua")
	r.Header.Set("X-Client-Asn", "16509")
	ipInfo := &cloudcidrs.IPInfo{Cloud: cloudcidrs.AWS, Region: "us-west-2"}

	// 1. zapr ContextualLogger fast path: verify emitted JSON fields and exact caller line
	var buf bytes.Buffer
	encCfg := zap.NewProductionEncoderConfig()
	encCfg.MessageKey = "message"
	core := zapcore.NewCore(zapcore.NewJSONEncoder(encCfg), zapcore.AddSync(&buf), zapcore.Level(-1))
	klog.SetLoggerWithOptions(zapr.NewLogger(zap.New(core, zap.AddCaller())), klog.ContextualLogger(true))

	newPullTracker().trackAction(r, "4bf92f3577b34da6a3ce929d0e0e4736", "s3", ipInfo, "pause", "blobs", "sha256:abc")
	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("unmarshal zapr log %q: %v", buf.String(), err)
	}
	if entry["message"] != "image_pull" || entry["image"] != "pause" || entry["type"] != "blob" || entry["backend"] != "s3" || entry["region"] != "us-west-2" || entry["service"] != "test-svc" {
		t.Fatalf("unexpected zapr log entry: %v", entry)
	}
	if directCaller, _ := entry["caller"].(string); directCaller != "app/analytics.go:113" {
		t.Fatalf("expected direct-zap caller app/analytics.go:113 (Check call), got %q", directCaller)
	}

	// 2. klog.V(1) fallback path (SetLogger without ContextualLogger)
	buf.Reset()
	klog.SetLogger(zapr.NewLogger(zap.New(core, zap.AddCaller())))
	pt := newPullTracker()
	pt.trackAction(r, "4bf92f3577b34da6a3ce929d0e0e4736", "s3", ipInfo, "pause", "blobs", "sha256:abc")
	var fallbackEntry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &fallbackEntry); err != nil {
		t.Fatalf("unmarshal klog fallback log %q: %v", buf.String(), err)
	}
	if fallbackEntry["message"] != "image_pull" || fallbackEntry["image"] != "pause" || fallbackEntry["type"] != "blob" ||
		fallbackEntry["reference"] != "sha256:abc" || fallbackEntry["userAgent"] != "test-ua" || fallbackEntry["asn"] != "16509" ||
		fallbackEntry["cloud"] != cloudcidrs.AWS || fallbackEntry["region"] != "us-west-2" || fallbackEntry["backend"] != "s3" ||
		fallbackEntry["traceID"] != "4bf92f3577b34da6a3ce929d0e0e4736" || fallbackEntry["service"] != "test-svc" {
		t.Fatalf("unexpected klog fallback log entry: %v", fallbackEntry)
	}
	if fallbackCaller, _ := fallbackEntry["caller"].(string); fallbackCaller != "app/analytics.go:131" {
		t.Fatalf("expected klog fallback caller app/analytics.go:131 (InfoS call), got %q", fallbackCaller)
	}
	pt.trackAction(r, "4bf92f3577b34da6a3ce929d0e0e4736", "upstream", ipInfo, "", "blobs", "sha256:abc")
	pt.trackAction(r, "4bf92f3577b34da6a3ce929d0e0e4736", "upstream", ipInfo, "pause", "unknown", "x")
	pt.trackAction(r, "4bf92f3577b34da6a3ce929d0e0e4736", "s3", &cloudcidrs.IPInfo{Cloud: cloudcidrs.GCP, Region: "custom-region"}, "pause", "blobs", "sha256:abc")
	pt.trackAction(r, "4bf92f3577b34da6a3ce929d0e0e4736", "upstream", &cloudcidrs.IPInfo{Cloud: cloudcidrs.Azure, Region: "eastus"}, "pause", "manifests", "latest")
	pt.trackAction(r, "4bf92f3577b34da6a3ce929d0e0e4736", "custom-backend", ipInfo, "pause", "tags", "list")
	rNoHeaders := httptest.NewRequest("GET", "http://localhost:8080/v2/pause/referrers/sha256:abc", nil)
	pt.trackAction(rNoHeaders, "4bf92f3577b34da6a3ce929d0e0e4736", "signature-upstream", nil, "pause", "referrers", "sha256:abc")
}

func TestParsePullEvent(t *testing.T) {
	testCases := []struct {
		Name              string
		Path              string
		ExpectedImage     string
		ExpectedKind      string
		ExpectedReference string
		ExpectOK          bool
	}{
		{
			Name:              "manifest by tag",
			Path:              "/v2/pause/manifests/latest",
			ExpectedImage:     "pause",
			ExpectedKind:      "manifest",
			ExpectedReference: "latest",
			ExpectOK:          true,
		},
		{
			Name:              "manifest for nested image by digest",
			Path:              "/v2/kubernetes/pause/manifests/sha256:da86e6ba6ca197bf6bc5e9d900febd906b133eaa4750e6bed647b0fbe50ed43e",
			ExpectedImage:     "kubernetes/pause",
			ExpectedKind:      "manifest",
			ExpectedReference: "sha256:da86e6ba6ca197bf6bc5e9d900febd906b133eaa4750e6bed647b0fbe50ed43e",
			ExpectOK:          true,
		},
		{
			Name:              "blob",
			Path:              "/v2/pause/blobs/sha256:da86e6ba6ca197bf6bc5e9d900febd906b133eaa4750e6bed647b0fbe50ed43e",
			ExpectedImage:     "pause",
			ExpectedKind:      "blob",
			ExpectedReference: "sha256:da86e6ba6ca197bf6bc5e9d900febd906b133eaa4750e6bed647b0fbe50ed43e",
			ExpectOK:          true,
		},
		{
			Name:              "tags list",
			Path:              "/v2/pause/tags/list",
			ExpectedImage:     "pause",
			ExpectedKind:      "tag",
			ExpectedReference: "list",
			ExpectOK:          true,
		},
		{
			Name:              "referrers",
			Path:              "/v2/kubernetes/pause/referrers/sha256:da86e6ba6ca197bf6bc5e9d900febd906b133eaa4750e6bed647b0fbe50ed43e",
			ExpectedImage:     "kubernetes/pause",
			ExpectedKind:      "referrers",
			ExpectedReference: "sha256:da86e6ba6ca197bf6bc5e9d900febd906b133eaa4750e6bed647b0fbe50ed43e",
			ExpectOK:          true,
		},
		{
			Name:     "v2 check",
			Path:     "/v2/",
			ExpectOK: false,
		},
		{
			Name:     "catalog",
			Path:     "/v2/_catalog",
			ExpectOK: false,
		},
	}
	for i := range testCases {
		tc := testCases[i]
		t.Run(tc.Name, func(t *testing.T) {
			t.Parallel()
			image, action, reference, ok := parseV2Path(tc.Path)
			var kind string
			if ok && image != "" {
				kind, ok = pullEventKind(action)
			} else {
				ok = false
			}
			if ok != tc.ExpectOK {
				t.Fatalf("expected ok: %v, got: %v", tc.ExpectOK, ok)
			}
			if !ok {
				return
			}
			if image != tc.ExpectedImage {
				t.Fatalf("expected image: %q, got: %q", tc.ExpectedImage, image)
			}
			if kind != tc.ExpectedKind {
				t.Fatalf("expected kind: %q, got: %q", tc.ExpectedKind, kind)
			}
			if reference != tc.ExpectedReference {
				t.Fatalf("expected reference: %q, got: %q", tc.ExpectedReference, reference)
			}
		})
	}
}
