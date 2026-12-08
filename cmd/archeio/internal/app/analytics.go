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
	"os"
	"sync"

	"github.com/go-logr/zapr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"k8s.io/klog/v2"

	"k8s.io/registry.k8s.io/pkg/net/cloudcidrs"
)

// analyticsZapPool holds pre-keyed [10]zap.Field arrays so the direct-zap
// production path emits image_pull events with zero slice allocations.
var analyticsZapPool = sync.Pool{
	New: func() any {
		return &[10]zap.Field{
			{Key: "image", Type: zapcore.StringType},
			{Key: "type", Type: zapcore.StringType},
			{Key: "reference", Type: zapcore.StringType},
			{Key: "userAgent", Type: zapcore.StringType},
			{Key: "cloud", Type: zapcore.StringType},
			{Key: "region", Type: zapcore.StringType},
			{Key: "backend", Type: zapcore.StringType},
			{Key: "asn", Type: zapcore.StringType},
			{Key: "traceID", Type: zapcore.StringType},
			{Key: "service", Type: zapcore.StringType},
		}
	},
}

// pullTracker caches immutable logging configuration for image_pull analytics events.
type pullTracker struct {
	service string
	zLogger *zap.Logger
	v1      klog.Verbose
}

func newPullTracker() pullTracker {
	var zl *zap.Logger
	if u, ok := klog.Background().GetSink().(zapr.Underlier); ok {
		// zapr adds CallerSkip(1) in NewLogger and another in Init (logr's CallDepth);
		// undo both since we call Check/Write directly.
		zl = u.GetUnderlying().WithOptions(zap.AddCallerSkip(-2))
	}
	return pullTracker{
		service: os.Getenv("K_SERVICE"),
		zLogger: zl,
		v1:      klog.V(1),
	}
}

// pullEventKind normalizes a /v2/<image>/<action>/<ref> action segment into
// the singular analytics event type.
func pullEventKind(action string) (string, bool) {
	switch action {
	case "blobs":
		return "blob", true
	case "manifests":
		return "manifest", true
	case "tags":
		return "tag", true
	case "referrers":
		return "referrers", true
	default:
		return "", false
	}
}

// trackAction emits one structured "image_pull" log event per image request
// using already-parsed path segments from makeV2Handler.
//
// Events are routed by log sink to Log Analytics / BigQuery for querying,
// see docs/request-handling.md.
//
// NOTE: intentionally no client IP or other PII, only the derived
// cloud/region info, per the project privacy policy.
func (pt pullTracker) trackAction(r *http.Request, traceID, backend string, ipInfo *cloudcidrs.IPInfo, image, action, reference string) {
	if image == "" {
		return
	}
	kind, ok := pullEventKind(action)
	if !ok {
		return
	}
	if !pt.v1.Enabled() {
		return
	}
	cloud, region := "external", "external"
	if ipInfo != nil {
		cloud, region = ipInfo.Cloud, ipInfo.Region
	}
	if pt.zLogger != nil {
		if ce := pt.zLogger.Check(zapcore.Level(-1), "image_pull"); ce != nil {
			fp := analyticsZapPool.Get().(*[10]zap.Field)
			fp[0].String = image
			fp[1].String = kind
			fp[2].String = reference
			fp[3].String = headerGet(r.Header, "User-Agent")
			fp[4].String = cloud
			fp[5].String = region
			fp[6].String = backend
			fp[7].String = headerGet(r.Header, "X-Client-Asn")
			fp[8].String = traceID
			fp[9].String = pt.service
			ce.Write(fp[:]...)
			fp[0].String, fp[2].String, fp[3].String, fp[7].String, fp[8].String = "", "", "", "", ""
			analyticsZapPool.Put(fp)
		}
		return
	}
	pt.v1.InfoS("image_pull",
		"image", image,
		"type", kind,
		"reference", reference,
		"userAgent", headerGet(r.Header, "User-Agent"),
		"cloud", cloud,
		"region", region,
		"backend", backend,
		"asn", headerGet(r.Header, "X-Client-Asn"),
		"traceID", traceID,
		"service", pt.service,
	)
}
