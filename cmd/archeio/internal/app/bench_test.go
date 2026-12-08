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
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-logr/zapr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"k8s.io/klog/v2"

	"k8s.io/registry.k8s.io/pkg/net/cloudcidrs"
)

const (
	benchDigestA   = "sha256:da86e6ba6ca197bf6bc5e9d900febd906b133eaa4750e6bed647b0fbe50ed43e"
	benchDigestB   = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	benchDigestC   = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	benchDigestSig = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	benchCosignHex = "da86e6ba6ca197bf6bc5e9d900febd906b133eaa4750e6bed647b0fbe50ed43e"
	benchTraceID   = "4bf92f3577b34da6a3ce929d0e0e4736"
	benchTraceID2  = "0af7651916cd43dd8448eb211c80319c"
)

var benchRegistryConfig = RegistryConfig{
	UpstreamRegistryEndpoint:  "https://us-central1-docker.pkg.dev",
	UpstreamRegistryPath:      "k8s-artifacts-prod/images",
	SignatureUpstreamEndpoint: "https://registry-sig.k8s.io",
	InfoURL:                   "https://github.com/kubernetes/registry.k8s.io",
	PrivacyURL:                "https://www.linuxfoundation.org/privacy-policy/",
	DefaultAWSBaseURL:         "https://cdn.registry.k8s.io",
}

const benchRepoListJSON = `{"child":[` +
	`"pause","kube-apiserver","kube-controller-manager","kube-scheduler","kube-proxy",` +
	`"coredns","etcd","sig-storage","ingress-nginx","metrics-server","e2e-test-images",` +
	`"build-image","cloud-provider-gcp","autoscaling","dns","networking","node-problem-detector",` +
	`"provider-aws","provider-os","sig-auth","sig-instrumentation","sig-network","sig-node",` +
	`"sig-scheduling","sig-windows","capi-kubeadm","cluster-api","descheduler","external-dns",` +
	`"gateway-api","karpenter","kops","kube-state-metrics","nfd","secrets-store-csi"` +
	`]}`

type benchRoundTripper struct {
	strict     atomic.Bool
	unexpected atomic.Int64
}

func (rt *benchRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt.strict.Load() {
		rt.unexpected.Add(1)
	}
	if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/tags/list") {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(benchRepoListJSON)),
			Request:    req,
		}, nil
	}
	status := http.StatusOK
	if strings.Contains(req.URL.Path, benchDigestSig) {
		status = http.StatusNotFound
	}
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       http.NoBody,
		Request:    req,
	}, nil
}

type benchResponseWriter struct {
	header http.Header
	code   int
}

func (w *benchResponseWriter) Header() http.Header {
	return w.header
}

func (w *benchResponseWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return len(p), nil
}

func (w *benchResponseWriter) WriteHeader(statusCode int) {
	if w.code == 0 {
		w.code = statusCode
	}
}

func setupBenchLogger(b *testing.B) {
	b.Helper()
	if flag.Lookup("v") == nil {
		klog.InitFlags(nil)
	}
	prevV := flag.Lookup("v").Value.String()
	if err := flag.Set("v", "1"); err != nil {
		b.Fatalf("failed to set klog -v=1: %v", err)
	}

	encCfg := zap.NewProductionEncoderConfig()
	encCfg.MessageKey = "message"
	encCfg.LevelKey = "severity"
	encCfg.TimeKey = "timestamp"
	encCfg.EncodeTime = zapcore.RFC3339NanoTimeEncoder
	encCfg.EncodeLevel = func(l zapcore.Level, enc zapcore.PrimitiveArrayEncoder) {
		if l < zapcore.InfoLevel {
			enc.AppendString("DEBUG")
			return
		}
		zapcore.CapitalLevelEncoder(l, enc)
	}
	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(encCfg),
		zapcore.AddSync(io.Discard),
		zapcore.Level(-1),
	)
	klog.SetLoggerWithOptions(zapr.NewLogger(zap.New(core, zap.AddCaller())), klog.ContextualLogger(true))
	b.Setenv("K_SERVICE", "archeio-us-central1")
	b.Cleanup(func() {
		klog.ClearLogger()
		_ = flag.Set("v", prevV)
	})
}

type benchCase struct {
	req             *http.Request
	wantStatus      int
	wantLocationPfx string
}

func newBenchReq(method, target, xff, auth, ua, asn, traceparent, xctc string) *http.Request {
	r := httptest.NewRequest(method, "https://registry.k8s.io"+target, nil)
	r.Host = "registry.k8s.io"
	r.Header.Set("X-Forwarded-Proto", "https")
	if xff != "" {
		r.Header.Set("X-Forwarded-For", xff)
	}
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	if ua != "" {
		r.Header.Set("User-Agent", ua)
	}
	if asn != "" {
		r.Header.Set("X-Client-ASN", asn)
	}
	if traceparent != "" {
		r.Header.Set("traceparent", traceparent)
	}
	if xctc != "" {
		r.Header.Set("X-Cloud-Trace-Context", xctc)
	}
	return r
}

func buildBenchWorkload() []benchCase {
	const (
		uaContainerd = "containerd/1.7.20+unknown"
		uaCrio       = "cri-o/1.30.2"
		uaDocker     = "docker/27.1.1"
		bearer       = "Bearer " + benchTraceID
		tp           = "00-" + benchTraceID2 + "-b7ad6b7169203331-01"
		xctc         = benchTraceID2 + "/123456789;o=1"
	)

	cases := []benchCase{
		// 13 AWS blob pulls (9 IPv4 + 4 IPv6 across regions)
		{newBenchReq("GET", "/v2/pause/blobs/"+benchDigestA, "35.180.1.1, 34.117.1.1", bearer, uaContainerd, "16509", "", ""), http.StatusTemporaryRedirect, "https://prod-registry-k8s-io-eu-west-3.s3.dualstack.eu-west-3.amazonaws.com/containers/images/" + benchDigestA},
		{newBenchReq("GET", "/v2/kube-apiserver/blobs/"+benchDigestB, "52.94.76.1, 34.117.1.1", bearer, uaContainerd, "16509", "", ""), http.StatusTemporaryRedirect, "https://prod-registry-k8s-io-us-west-2.s3.dualstack.us-west-2.amazonaws.com/containers/images/" + benchDigestB},
		{newBenchReq("GET", "/v2/coredns/coredns/blobs/"+benchDigestC, "52.93.127.172, 34.117.1.1", bearer, uaContainerd, "16509", "", ""), http.StatusTemporaryRedirect, "https://prod-registry-k8s-io-us-east-1.s3.dualstack.us-east-1.amazonaws.com/containers/images/" + benchDigestC},
		{newBenchReq("GET", "/v2/sig-storage/csi-provisioner/blobs/"+benchDigestA, "52.94.77.1, 34.117.1.1", bearer, uaCrio, "16509", "", ""), http.StatusTemporaryRedirect, "https://prod-registry-k8s-io-us-west-2.s3.dualstack.us-west-2.amazonaws.com/containers/images/" + benchDigestA},
		{newBenchReq("HEAD", "/v2/etcd/blobs/"+benchDigestB, "35.180.1.1, 34.117.1.1", bearer, uaContainerd, "16509", "", ""), http.StatusTemporaryRedirect, "https://prod-registry-k8s-io-eu-west-3.s3.dualstack.eu-west-3.amazonaws.com/containers/images/" + benchDigestB},
		{newBenchReq("GET", "/v2/kube-proxy/blobs/"+benchDigestC, "52.93.127.172, 34.117.1.1", bearer, uaContainerd, "16509", "", ""), http.StatusTemporaryRedirect, "https://prod-registry-k8s-io-us-east-1.s3.dualstack.us-east-1.amazonaws.com/containers/images/" + benchDigestC},
		{newBenchReq("GET", "/v2/ingress-nginx/controller/blobs/"+benchDigestA, "52.94.76.1, 34.117.1.1", bearer, uaContainerd, "16509", "", ""), http.StatusTemporaryRedirect, "https://prod-registry-k8s-io-us-west-2.s3.dualstack.us-west-2.amazonaws.com/containers/images/" + benchDigestA},
		{newBenchReq("GET", "/v2/metrics-server/metrics-server/blobs/"+benchDigestB, "35.180.1.1, 34.117.1.1", bearer, uaDocker, "16509", "", ""), http.StatusTemporaryRedirect, "https://prod-registry-k8s-io-eu-west-3.s3.dualstack.eu-west-3.amazonaws.com/containers/images/" + benchDigestB},
		{newBenchReq("GET", "/v2/kube-scheduler/blobs/"+benchDigestC, "52.94.77.1, 34.117.1.1", "", uaContainerd, "16509", "", xctc), http.StatusTemporaryRedirect, "https://prod-registry-k8s-io-us-west-2.s3.dualstack.us-west-2.amazonaws.com/containers/images/" + benchDigestC},
		{newBenchReq("GET", "/v2/pause/blobs/"+benchDigestA, "2600:1f01:4874::47, 2600:1901::1", bearer, uaContainerd, "16509", "", ""), http.StatusTemporaryRedirect, "https://prod-registry-k8s-io-us-west-2.s3.dualstack.us-west-2.amazonaws.com/containers/images/" + benchDigestA},
		{newBenchReq("GET", "/v2/kube-apiserver/blobs/"+benchDigestB, "2400:6500:0:9::1, 2600:1901::1", bearer, uaContainerd, "16509", "", ""), http.StatusTemporaryRedirect, "https://prod-registry-k8s-io-ap-southeast-3.s3.dualstack.ap-southeast-3.amazonaws.com/containers/images/" + benchDigestB},
		{newBenchReq("GET", "/v2/coredns/coredns/blobs/"+benchDigestC, "2600:1f01:4874::47, 2600:1901::1", bearer, uaCrio, "16509", "", ""), http.StatusTemporaryRedirect, "https://prod-registry-k8s-io-us-west-2.s3.dualstack.us-west-2.amazonaws.com/containers/images/" + benchDigestC},
		{newBenchReq("GET", "/v2/sig-storage/csi-node-driver-registrar/blobs/"+benchDigestA, "2400:6500:0:9::2, 2600:1901::1", bearer, uaContainerd, "16509", "", ""), http.StatusTemporaryRedirect, "https://prod-registry-k8s-io-ap-southeast-3.s3.dualstack.ap-southeast-3.amazonaws.com/containers/images/" + benchDigestA},

		// 4 External / non-cloud blob pulls (2 IPv4 + 2 IPv6, multi-hop XFF)
		{newBenchReq("GET", "/v2/pause/blobs/"+benchDigestA, "10.0.0.1, 203.0.113.42, 34.117.1.1", bearer, uaDocker, "3356", "", ""), http.StatusTemporaryRedirect, "https://cdn.registry.k8s.io/containers/images/" + benchDigestA},
		{newBenchReq("GET", "/v2/kube-controller-manager/blobs/"+benchDigestB, "198.51.100.7, 34.117.1.1", bearer, uaContainerd, "13335", "", ""), http.StatusTemporaryRedirect, "https://cdn.registry.k8s.io/containers/images/" + benchDigestB},
		{newBenchReq("GET", "/v2/etcd/blobs/"+benchDigestC, "2001:db8::42, 2600:1901::1", bearer, uaContainerd, "3356", "", ""), http.StatusTemporaryRedirect, "https://cdn.registry.k8s.io/containers/images/" + benchDigestC},
		{newBenchReq("GET", "/v2/coredns/coredns/blobs/"+benchDigestA, "2001:db8:1::9, 2001:db8::42, 2600:1901::1", "", uaDocker, "13335", tp, ""), http.StatusTemporaryRedirect, "https://cdn.registry.k8s.io/containers/images/" + benchDigestA},

		// 3 GCP blob pulls (2 IPv4 + 1 IPv6)
		{newBenchReq("GET", "/v2/pause/blobs/"+benchDigestA, "35.220.26.1, 34.117.1.1", bearer, uaContainerd, "15169", "", ""), http.StatusTemporaryRedirect, "https://us-central1-docker.pkg.dev/v2/k8s-artifacts-prod/images/pause/blobs/" + benchDigestA},
		{newBenchReq("GET", "/v2/kube-apiserver/blobs/"+benchDigestB, "34.121.0.1, 34.117.1.1", bearer, uaContainerd, "15169", "", ""), http.StatusTemporaryRedirect, "https://us-central1-docker.pkg.dev/v2/k8s-artifacts-prod/images/kube-apiserver/blobs/" + benchDigestB},
		{newBenchReq("GET", "/v2/coredns/coredns/blobs/"+benchDigestC, "2600:1900:4000::1, 2600:1901::1", bearer, uaContainerd, "15169", "", ""), http.StatusTemporaryRedirect, "https://us-central1-docker.pkg.dev/v2/k8s-artifacts-prod/images/coredns/coredns/blobs/" + benchDigestC},

		// 4 Manifest pulls by tag (GET & HEAD, different trace headers)
		{newBenchReq("GET", "/v2/kube-apiserver/manifests/v1.31.0", "52.94.76.1, 34.117.1.1", bearer, uaContainerd, "16509", "", ""), http.StatusTemporaryRedirect, "https://us-central1-docker.pkg.dev/v2/k8s-artifacts-prod/images/kube-apiserver/manifests/v1.31.0"},
		{newBenchReq("HEAD", "/v2/coredns/coredns/manifests/v1.11.3", "35.180.1.1, 34.117.1.1", bearer, uaContainerd, "16509", "", ""), http.StatusTemporaryRedirect, "https://us-central1-docker.pkg.dev/v2/k8s-artifacts-prod/images/coredns/coredns/manifests/v1.11.3"},
		{newBenchReq("GET", "/v2/sig-storage/csi-provisioner/manifests/v5.0.1", "34.121.0.1, 34.117.1.1", "", uaCrio, "15169", tp, ""), http.StatusTemporaryRedirect, "https://us-central1-docker.pkg.dev/v2/k8s-artifacts-prod/images/sig-storage/csi-provisioner/manifests/v5.0.1"},
		{newBenchReq("GET", "/v2/pause/manifests/3.10", "203.0.113.42, 34.117.1.1", "", uaDocker, "3356", "", xctc), http.StatusTemporaryRedirect, "https://us-central1-docker.pkg.dev/v2/k8s-artifacts-prod/images/pause/manifests/3.10"},

		// 2 Manifest pulls by digest (1 found in regional upstream, 1 missing -> signature upstream)
		{newBenchReq("GET", "/v2/kube-apiserver/manifests/"+benchDigestA, "52.94.76.1, 34.117.1.1", bearer, uaContainerd, "16509", "", ""), http.StatusTemporaryRedirect, "https://us-central1-docker.pkg.dev/v2/k8s-artifacts-prod/images/kube-apiserver/manifests/" + benchDigestA},
		{newBenchReq("GET", "/v2/kube-apiserver/manifests/"+benchDigestSig, "52.94.76.1, 34.117.1.1", bearer, uaContainerd, "16509", "", ""), http.StatusTemporaryRedirect, "https://registry-sig.k8s.io/v2/k8s-artifacts-prod/images/kube-apiserver/manifests/" + benchDigestSig},

		// 1 Cosign signature tag + 1 OCI referrers with query
		{newBenchReq("GET", "/v2/kube-apiserver/manifests/sha256-"+benchCosignHex+".sig", "52.94.76.1, 34.117.1.1", bearer, "cosign/2.4.0", "16509", "", ""), http.StatusTemporaryRedirect, "https://registry-sig.k8s.io/v2/k8s-artifacts-prod/images/kube-apiserver/manifests/sha256-" + benchCosignHex + ".sig"},
		{newBenchReq("GET", "/v2/kube-apiserver/referrers/"+benchDigestA+"?artifactType=application/vnd.dev.cosign.artifact.sig.v1+json", "52.94.76.1, 34.117.1.1", bearer, "oras/1.2.0", "16509", "", ""), http.StatusTemporaryRedirect, "https://registry-sig.k8s.io/v2/k8s-artifacts-prod/images/kube-apiserver/referrers/" + benchDigestA + "?artifactType=application/vnd.dev.cosign.artifact.sig.v1+json"},

		// 3 Handshake & token requests
		{newBenchReq("GET", "/v2/", "52.94.76.1, 34.117.1.1", "", uaContainerd, "16509", "", xctc), http.StatusUnauthorized, ""},
		{newBenchReq("GET", "/v2/", "52.94.76.1, 34.117.1.1", bearer, uaContainerd, "16509", "", ""), http.StatusOK, ""},
		{newBenchReq("GET", "/token?service=registry.k8s.io&scope=repository:pause:pull", "52.94.76.1, 34.117.1.1", "", uaContainerd, "16509", "", ""), http.StatusOK, ""},

		// 1 Unknown repository fast-fail 404
		{newBenchReq("GET", "/v2/does-not-exist/manifests/latest", "203.0.113.42, 34.117.1.1", bearer, uaDocker, "3356", "", ""), http.StatusNotFound, ""},
	}
	if len(cases) != 32 {
		panic("bench workload must have exactly 32 cases")
	}
	return cases
}

func setupBenchHandler(b *testing.B) (http.Handler, []benchCase, *benchRoundTripper) {
	b.Helper()
	setupBenchLogger(b)

	rt := &benchRoundTripper{}
	origTransport := http.DefaultTransport
	http.DefaultTransport = rt
	b.Cleanup(func() {
		http.DefaultTransport = origTransport
	})

	known := &KnownRepositories{}
	if err := known.Refresh(benchRegistryConfig); err != nil {
		b.Fatalf("failed to refresh known repositories: %v", err)
	}
	handler := MakeHandler(benchRegistryConfig, known)
	cases := buildBenchWorkload()

	// Warm caches and assert every case behaves as expected.
	rw := benchResponseWriter{header: make(http.Header, 8)}
	for i, tc := range cases {
		clear(rw.header)
		rw.code = 0
		handler.ServeHTTP(&rw, tc.req)
		if rw.code != tc.wantStatus {
			b.Fatalf("case %d (%s %s): got status %d, want %d", i, tc.req.Method, tc.req.URL.RequestURI(), rw.code, tc.wantStatus)
		}
		if tc.wantLocationPfx != "" {
			loc := rw.header.Get("Location")
			if !strings.HasPrefix(loc, tc.wantLocationPfx) {
				b.Fatalf("case %d (%s): got Location %q, want prefix %q", i, tc.req.URL.Path, loc, tc.wantLocationPfx)
			}
			if !strings.Contains(loc, "rid=") {
				b.Fatalf("case %d (%s): Location %q missing rid query param", i, tc.req.URL.Path, loc)
			}
		}
		if reqID := rw.header.Get(traceIDHeader); len(reqID) != 32 {
			b.Fatalf("case %d (%s): expected 32-char %s, got %q", i, tc.req.URL.Path, traceIDHeader, reqID)
		}
	}

	rt.strict.Store(true)
	return handler, cases, rt
}

// BenchmarkBlobCacheInsert measures cold-cache fill cost, which the steady-state workload never hits.
func BenchmarkBlobCacheInsert(b *testing.B) {
	const hexDigits = "0123456789abcdef"
	for _, tc := range []struct {
		name string
		n    int
	}{{"n=10000", 10_000}, {"n=100000", 100_000}} {
		keys := make([]blobKey, tc.n)
		for i := range keys {
			d := []byte(benchDigestB)
			for j, v := 0, i; j < 8; j, v = j+1, v>>4 {
				d[len(d)-1-j] = hexDigits[v&15]
			}
			keys[i] = blobKey{bucketID: 1, digest: string(d)}
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var s syncSet[blobKey]
				for _, k := range keys {
					s.Put(k)
				}
			}
		})
	}
}

func BenchmarkArcheioWorkload(b *testing.B) {
	handler, cases, rt := setupBenchHandler(b)
	rw := benchResponseWriter{header: make(http.Header, 8)}

	b.ReportAllocs()
	i := 0
	for b.Loop() {
		clear(rw.header)
		rw.code = 0
		handler.ServeHTTP(&rw, cases[i&31].req)
		i++
	}
	if n := rt.unexpected.Load(); n != 0 {
		b.Fatalf("unexpected %d outbound HTTP roundtrips during steady-state benchmark", n)
	}
}

func BenchmarkArcheioWorkloadParallel(b *testing.B) {
	handler, cases, rt := setupBenchHandler(b)

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		rw := benchResponseWriter{header: make(http.Header, 8)}
		i := 0
		for pb.Next() {
			clear(rw.header)
			rw.code = 0
			handler.ServeHTTP(&rw, cases[i&31].req)
			i++
		}
	})
	b.StopTimer()
	if n := rt.unexpected.Load(); n != 0 {
		b.Fatalf("unexpected %d outbound HTTP roundtrips during parallel benchmark", n)
	}
}

var benchIPAddrs = []netip.Addr{
	netip.MustParseAddr("35.180.1.1"),         // AWS eu-west-3
	netip.MustParseAddr("52.94.76.1"),         // AWS us-west-2
	netip.MustParseAddr("52.93.127.172"),      // AWS us-east-1
	netip.MustParseAddr("35.220.26.1"),        // GCP
	netip.MustParseAddr("34.121.0.1"),         // GCP us-central1
	netip.MustParseAddr("203.0.113.42"),       // External IPv4
	netip.MustParseAddr("35.250.1.1"),         // External IPv4 near cloud range
	netip.MustParseAddr("2600:1f01:4874::47"), // AWS IPv6 us-west-2
	netip.MustParseAddr("2400:6500:0:9::1"),   // AWS IPv6 ap-southeast-3
	netip.MustParseAddr("2600:1900:4000::1"),  // GCP IPv6 us-central1
	netip.MustParseAddr("2001:db8::42"),       // External IPv6
	netip.MustParseAddr("2400:6500:0:9::100"), // External IPv6 near cloud range
}

func BenchmarkIPMapperMixed(b *testing.B) {
	mapper := cloudcidrs.NewIPMapper()
	n := len(benchIPAddrs)

	b.ReportAllocs()
	i := 0
	for b.Loop() {
		_, _ = mapper.GetIP(benchIPAddrs[i%n])
		i++
	}
}

func BenchmarkMakeHandlerInit(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = MakeHandler(benchRegistryConfig, nil)
	}
}
