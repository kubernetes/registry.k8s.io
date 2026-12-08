//go:build !race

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
	"flag"
	"io"
	"net/http/httptest"
	"testing"

	"github.com/go-logr/zapr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"k8s.io/klog/v2"

	"k8s.io/registry.k8s.io/pkg/net/cloudcidrs"
)

// TestTrackPullEventDirectZapZeroAllocs verifies the production ContextualLogger
// direct-zap path allocates 0 objects/op into a real JSON encoder core.
// Skipped under -race because Go's sync.Pool intentionally drops entries under -race.
func TestTrackPullEventDirectZapZeroAllocs(t *testing.T) {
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

	encCfg := zap.NewProductionEncoderConfig()
	encCfg.MessageKey = "message"
	core := zapcore.NewCore(zapcore.NewJSONEncoder(encCfg), zapcore.AddSync(io.Discard), zapcore.Level(-1))
	klog.SetLoggerWithOptions(zapr.NewLogger(zap.New(core)), klog.ContextualLogger(true))

	r := httptest.NewRequest("GET", "http://localhost:8080/v2/pause/blobs/sha256:abc", nil)
	r.Header.Set("User-Agent", "test-ua")
	r.Header.Set("X-Client-Asn", "16509")
	ipInfo := &cloudcidrs.IPInfo{Cloud: cloudcidrs.AWS, Region: "us-west-2"}

	pt := newPullTracker()
	if allocs := testing.AllocsPerRun(50, func() {
		pt.trackAction(r, "4bf92f3577b34da6a3ce929d0e0e4736", "s3", ipInfo, "pause", "blobs", "sha256:abc")
	}); allocs != 0 {
		t.Fatalf("expected 0 allocs/op on direct-zap analytics path, got %v", allocs)
	}
}
