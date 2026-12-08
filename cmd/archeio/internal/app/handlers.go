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
	"encoding/binary"
	"encoding/hex"
	"math/rand/v2"
	"net/http"
	"path"
	"strings"
	"sync"

	"k8s.io/klog/v2"

	"k8s.io/registry.k8s.io/pkg/net/clientip"
	"k8s.io/registry.k8s.io/pkg/net/cloudcidrs"
)

type RegistryConfig struct {
	UpstreamRegistryEndpoint  string
	UpstreamRegistryPath      string
	SignatureUpstreamEndpoint string
	InfoURL                   string
	PrivacyURL                string
	DefaultAWSBaseURL         string
}

const (
	// traceIDHeader is the canonical MIME form of the response header echoing the trace ID to the client
	traceIDHeader = "X-Request-Id"
	// traceIDQueryParam is appended to redirect Location URLs so access logs
	// at the redirect target (S3 / CloudFront / upstream registry) can be
	// joined back to archeio's logs. Backends must be configured to exclude
	// this parameter from cache keys.
	traceIDQueryParam = "rid"
	// rootTagsListPath lists the repositories themselves, not an image
	rootTagsListPath = "/v2/tags/list"
)

var (
	headerDockerAPIVersion = []string{"registry/2.0"}
	headerJSONContentType  = []string{"application/json"}
	headerHTMLContentType  = []string{"text/html; charset=utf-8"}
	headerPlainTextType    = []string{"text/plain; charset=utf-8"}
	headerNoSniff          = []string{"nosniff"}
	bodyMethodNotAllowed   = []byte("Only GET and HEAD are allowed.\n")
	bodyAuthRequired       = []byte("authentication required\n")
	bodyCatalogUnsupported = []byte("_catalog is not supported\n")
	bodyRepoNotFound       = []byte("repository does not exist\n")
	bodyInternal           = []byte("internal error\n")
	redirectBufPool        = sync.Pool{
		New: func() any {
			var b [512]byte
			copy(b[:], `<a href="`)
			return &b
		},
	}
	// cleanRedirectChar marks printable ASCII URL bytes safe to emit without
	// net/url parsing or HTML escaping.
	cleanRedirectChar = func() [256]bool {
		var t [256]bool
		for c := 0x21; c < 0x7f; c++ {
			if c != '<' && c != '>' && c != '"' && c != '\'' && c != '%' && c != '&' {
				t[c] = true
			}
		}
		return t
	}()
	// hexInvalid uses bit 0 for non-hex bytes and bit 1 for non-lowercase-hex bytes,
	// enabling branchless validation for both trace IDs and lowercase cosign tags.
	hexInvalid = func() [256]byte {
		var t [256]byte
		for i := range t {
			t[i] = 3
		}
		for c := '0'; c <= '9'; c++ {
			t[c] = 0
		}
		for c := 'a'; c <= 'f'; c++ {
			t[c] = 0
		}
		for c := 'A'; c <= 'F'; c++ {
			t[c] = 2
		}
		return t
	}()
	// digestInvalid marks bytes outside [a-zA-Z0-9=_-] as 1 for branchless validation.
	digestInvalid = func() [256]byte {
		var t [256]byte
		for i := range t {
			t[i] = 1
		}
		for c := 'a'; c <= 'z'; c++ {
			t[c] = 0
		}
		for c := 'A'; c <= 'Z'; c++ {
			t[c] = 0
		}
		for c := '0'; c <= '9'; c++ {
			t[c] = 0
		}
		t['='] = 0
		t['_'] = 0
		t['-'] = 0
		return t
	}()
)

// MakeHandler returns the root archeio HTTP handler
//
// upstream registry should be the url to the primary registry
// archeio is fronting.
//
// knownRepositories is the set of top level repositories available upstream,
// see KnownRepositories. Requests for anything else are served 404.
// Pass nil / empty to serve without this check.
//
// Note: klog verbosity levels and the configured logger sink are captured at
// handler construction time.
//
// Exact behavior should be documented in docs/request-handling.md
func MakeHandler(rc RegistryConfig, knownRepositories *KnownRepositories) http.Handler {
	blobs := newCachedBlobChecker()
	v2 := klog.V(2)
	upstreamBase := rc.UpstreamRegistryEndpoint + path.Join("/v2/", rc.UpstreamRegistryPath)
	doV2 := makeV2Handler(rc, blobs, newCachedUpstreamCheckerWithBase(upstreamBase), knownRepositories)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// only allow GET, HEAD
		// this is all a client needs to pull images
		// we do *not* support mutation
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writePlainError(w, bodyMethodNotAllowed, http.StatusMethodNotAllowed)
			return
		}
		reqPath := r.URL.Path
		switch {
		case strings.HasPrefix(reqPath, "/v2"):
			doV2(w, r)
		case reqPath == "/token":
			serveToken(w, r, v2)
		case reqPath == "/":
			http.Redirect(w, r, rc.InfoURL, http.StatusTemporaryRedirect)
		case strings.HasPrefix(reqPath, "/privacy"):
			http.Redirect(w, r, rc.PrivacyURL, http.StatusTemporaryRedirect)
		default:
			if v2.Enabled() {
				v2.InfoS("unknown request", "path", reqPath)
			}
			http.NotFound(w, r)
		}
	})
}

func makeV2Handler(rc RegistryConfig, blobs blobChecker, upstream upstreamChecker, knownRepositories *KnownRepositories) func(w http.ResponseWriter, r *http.Request) {
	// signatures, attestations and their blobs are only pushed to the
	// canonical registry, so they are missing in the regional upstream
	checkUpstream := rc.SignatureUpstreamEndpoint != "" && rc.SignatureUpstreamEndpoint != rc.UpstreamRegistryEndpoint
	// precompute cleaned registry path prefixes once to avoid path.Join per request
	cleanedBasePath := path.Join("/v2/", rc.UpstreamRegistryPath)
	upstreamBase := rc.UpstreamRegistryEndpoint + cleanedBasePath
	signatureBase := rc.SignatureUpstreamEndpoint + cleanedBasePath
	upstreamBaseClean := isCleanRedirectURL(upstreamBase)
	signatureBaseClean := isCleanRedirectURL(signatureBase)
	defaultAWSBlobBase := rc.DefaultAWSBaseURL + "/containers/images/"
	defaultAWSBaseClean := isCleanRedirectURL(rc.DefaultAWSBaseURL)
	joinTarget := func(endpoint, base string, baseClean bool, rPath, rawQuery, traceID string) (string, bool) {
		suffix := strings.TrimPrefix(rPath, "/v2")
		if suffixClean, redirectClean := checkSuffix(suffix); suffixClean {
			targetURL := buildTargetURL(base, suffix, rawQuery, traceID)
			clean := baseClean && redirectClean && (rawQuery == "" || isCleanRedirectChars(rawQuery))
			return targetURL, clean
		}
		redirectURL := endpoint + path.Join("/v2/", rc.UpstreamRegistryPath, suffix)
		if rawQuery != "" {
			redirectURL += "?" + rawQuery
		}
		return withTraceID(redirectURL, traceID), false
	}
	// upstreamOrSignatureTarget returns the final redirect URL (including traceID),
	// the backend source name, and whether targetURL is already validated clean ASCII.
	upstreamOrSignatureTarget := func(rPath, traceID string) (string, string, bool) {
		suffix := strings.TrimPrefix(rPath, "/v2")
		if suffixClean, redirectClean := checkSuffix(suffix); suffixClean {
			if checkUpstream && upstream.MissingParts(upstreamBase, suffix, traceID) {
				return buildTargetURL(signatureBase, suffix, "", traceID), "signature-upstream", signatureBaseClean && redirectClean
			}
			return buildTargetURL(upstreamBase, suffix, "", traceID), "upstream", upstreamBaseClean && redirectClean
		}
		redirectURL := rc.UpstreamRegistryEndpoint + path.Join("/v2/", rc.UpstreamRegistryPath, suffix)
		if checkUpstream && upstream.Missing(redirectURL, traceID) {
			sigURL := rc.SignatureUpstreamEndpoint + path.Join("/v2/", rc.UpstreamRegistryPath, suffix)
			return withTraceID(sigURL, traceID), "signature-upstream", false
		}
		return withTraceID(redirectURL, traceID), "upstream", false
	}
	// initialize map of clientIP to AWS region
	regionMapper := cloudcidrs.NewIPMapper()
	tracker := newPullTracker()
	v2 := klog.V(2)
	return func(w http.ResponseWriter, r *http.Request) {
		rPath := r.URL.Path

		// correlation ID for tracing this request across redirects
		// a Bearer token issued by /token identifies the whole pull session,
		// falling back to a per-request ID when no token is presented
		// echoed back to the client and appended to redirect targets so
		// backend / CDN access logs can be joined with archeio's own logs
		traceID := bearerPullID(r)
		hasBearer := traceID != ""
		if !hasBearer {
			traceID = traceIDForRequest(r)
		}
		// we only care about publicly readable GCR as the backing registry
		// or publicly readable blob storage, no real authentication is needed
		//
		// however, we use the standard registry token flow purely for trace
		// correlation: challenging the client on /v2/ makes it fetch a
		// "token" from /token (a trace ID), which the client then presents
		// on every subsequent request of the pull, giving us one consistent
		// correlation ID for the entire image pull session
		//
		// it turns out publicly readable GCR repos do not actually care about
		// the presence of a token for any API calls, and standard clients
		// strip the Authorization header when following redirects to other
		// hosts, so the correlation token never leaks to backends
		if len(rPath) <= 4 && (rPath == "/v2/" || rPath == "/v2") {
			h := w.Header()
			if traceID != "" {
				h[traceIDHeader] = []string{traceID}
			}
			// NOTE: OCI does not require this, but the docker v2 spec include it, and GCR sets this
			// Docker distribution v2 clients may fallback to an older version if this is not set.
			h["Docker-Distribution-Api-Version"] = headerDockerAPIVersion
			if hasBearer {
				if v2.Enabled() {
					v2.InfoS("serving 200 OK for /v2/ check", "path", rPath, "traceID", traceID)
				}
				w.WriteHeader(http.StatusOK)
				return
			}
			// challenge the client to fetch a pull correlation token
			if v2.Enabled() {
				v2.InfoS("serving 401 challenge for /v2/ check", "path", rPath, "traceID", traceID)
			}
			h["Www-Authenticate"] = []string{`Bearer realm="` + requestScheme(r) + `://` + r.Host + `/token",service="` + r.Host + `"`}
			writePlainError(w, bodyAuthRequired, http.StatusUnauthorized)
			return
		}
		// we don't support the non-standard _catalog API
		// https://github.com/kubernetes/registry.k8s.io/issues/162
		if rPath == "/v2/_catalog" {
			if traceID != "" {
				w.Header()[traceIDHeader] = []string{traceID}
			}
			writePlainError(w, bodyCatalogUnsupported, http.StatusNotFound)
			return
		}

		// fail fast for images that did not exist upstream at the last refresh
		// instead of sending the client on a redirect that can only end in a 404
		if known := knownRepositories.Get(); len(known) > 0 && rPath != rootTagsListPath {
			repository := topLevelRepository(rPath)
			if _, ok := known[repository]; !ok {
				if traceID != "" {
					w.Header()[traceIDHeader] = []string{traceID}
				}
				if v2.Enabled() {
					v2.InfoS("serving 404 for unknown repository", "path", rPath, "repository", repository, "traceID", traceID)
				}
				writePlainError(w, bodyRepoNotFound, http.StatusNotFound)
				return
			}
		}

		// resolve the client IP and cloud/region info once, used for backend
		// selection on blob requests and for analytics events
		// failure to resolve is only fatal for blob requests, see below
		var ipInfo *cloudcidrs.IPInfo
		clientIP, clientIPErr := clientip.Get(r)
		if clientIPErr == nil {
			if info, ipIsKnown := regionMapper.GetIP(clientIP); ipIsKnown {
				ipInfo = &info
			}
		}

		// parse /v2/<name>/<kind>/<ref> once without regex
		image, seg, ref, hasV2Action := parseV2Path(rPath)
		// check if blob request
		digestColon, refIsDigest := -1, false
		if hasV2Action && (seg == "blobs" || seg == "referrers" || seg == "manifests") {
			digestColon, refIsDigest = parseDigest(ref)
		}
		if !hasV2Action || seg != "blobs" || !refIsDigest {
			// cosign signature/attestation tags and referrers only exist
			// where the signatures and attestations were pushed
			if rc.SignatureUpstreamEndpoint != "" && hasV2Action {
				isReferrers := seg == "referrers" && refIsDigest
				if isReferrers || (seg == "manifests" && isCosignTag(ref)) {
					rawQuery := ""
					if isReferrers {
						rawQuery = r.URL.RawQuery
					}
					targetURL, clean := joinTarget(rc.SignatureUpstreamEndpoint, signatureBase, signatureBaseClean, rPath, rawQuery, traceID)
					if v2.Enabled() {
						v2.InfoS("redirecting signature request to canonical upstream", "path", rPath, "redirect", targetURL, "traceID", traceID)
					}
					tracker.trackAction(r, traceID, "signature-upstream", ipInfo, image, seg, ref)
					redirectV2(w, r, traceID, targetURL, clean)
					return
				}
			}
			// manifests by digest may only exist at the signature upstream
			if checkUpstream && hasV2Action && seg == "manifests" && refIsDigest {
				targetURL, source, clean := upstreamOrSignatureTarget(rPath, traceID)
				if v2.Enabled() {
					v2.InfoS("redirecting manifest request by digest", "path", rPath, "redirect", targetURL, "source", source, "traceID", traceID)
				}
				tracker.trackAction(r, traceID, source, ipInfo, image, seg, ref)
				redirectV2(w, r, traceID, targetURL, clean)
				return
			}
			// not a blob request so forward it to the main upstream registry
			targetURL, clean := joinTarget(rc.UpstreamRegistryEndpoint, upstreamBase, upstreamBaseClean, rPath, "", traceID)
			if v2.Enabled() {
				v2.InfoS("redirecting manifest request to upstream registry", "path", rPath, "redirect", targetURL, "traceID", traceID)
			}
			if hasV2Action {
				tracker.trackAction(r, traceID, "upstream", ipInfo, image, seg, ref)
			}
			redirectV2(w, r, traceID, targetURL, clean)
			return
		}
		// it is a blob request, grab the hash for later
		digest := ref
		// for blob requests we must know the client IP to determine the best backend
		if clientIPErr != nil {
			if traceID != "" {
				w.Header()[traceIDHeader] = []string{traceID}
			}
			// this should not happen
			klog.ErrorS(clientIPErr, "failed to get client IP")
			http.Error(w, clientIPErr.Error(), http.StatusBadRequest)
			return
		}

		// if client is coming from GCP, stay in GCP
		if ipInfo != nil && ipInfo.Cloud == cloudcidrs.GCP {
			targetURL, source, clean := upstreamOrSignatureTarget(rPath, traceID)
			if v2.Enabled() {
				v2.InfoS("redirecting GCP blob request to upstream registry", "path", rPath, "redirect", targetURL, "source", source, "traceID", traceID)
			}
			tracker.trackAction(r, traceID, source, ipInfo, image, seg, ref)
			redirectV2(w, r, traceID, targetURL, clean)
			return
		}

		// check if blob is available in our AWS layer storage for the region
		region := ""
		if ipInfo != nil {
			region = ipInfo.Region
		}
		blobBase, bucketID := awsRegionToBlobBase(region, defaultAWSBlobBase)
		// this matches GCR's GCS layout, which we will use for other buckets
		if blobs.BlobExistsBucket(bucketID, blobBase, digest, traceID) {
			// blob known to be available in AWS, redirect client there
			// NOTE: the trace ID is appended only after the existence check
			// so cached existence keys remain stable
			if v2.Enabled() {
				v2.InfoS("redirecting blob request to AWS", "path", rPath, "digest", digest, "traceID", traceID)
			}
			tracker.trackAction(r, traceID, "s3", ipInfo, image, seg, ref)
			var targetURL string
			if traceID == "" {
				targetURL = blobBase + digest
			} else {
				targetURL = blobBase + digest + "?" + traceIDQueryParam + "=" + traceID
			}
			clean := (bucketID != 0 || defaultAWSBaseClean) && ((digestColon == 6 && digest[:6] == "sha256") || isCleanRedirectChars(digest[:digestColon]))
			redirectV2(w, r, traceID, targetURL, clean)
			return
		}

		// fall back to redirect to upstream
		targetURL, source, clean := upstreamOrSignatureTarget(rPath, traceID)
		if v2.Enabled() {
			v2.InfoS("redirecting blob request to upstream registry", "path", rPath, "redirect", targetURL, "source", source, "traceID", traceID)
		}
		tracker.trackAction(r, traceID, source, ipInfo, image, seg, ref)
		redirectV2(w, r, traceID, targetURL, clean)
	}
}

// checkSuffix checks in one pass whether s is a normalized path suffix (no cleaning
// needed by path.Join) and whether all bytes are safe redirect URL characters.
func checkSuffix(s string) (cleanPath, cleanRedirect bool) {
	if len(s) < 2 || s[0] != '/' || s[len(s)-1] == '/' {
		return false, false
	}
	cleanRedirect = true
	prev := byte('/')
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == '?' {
			return false, false
		}
		if !cleanRedirectChar[c] {
			cleanRedirect = false
		}
		if prev == '/' {
			if c == '/' {
				return false, false
			}
			if c == '.' && (i+1 == len(s) || s[i+1] == '/' || (s[i+1] == '.' && (i+2 == len(s) || s[i+2] == '/'))) {
				return false, false
			}
		}
		prev = c
	}
	return true, cleanRedirect
}

// buildTargetURL builds base+suffix with optional rawQuery and traceID in a single concatenation.
func buildTargetURL(base, suffix, rawQuery, traceID string) string {
	if rawQuery != "" {
		if traceID != "" {
			return base + suffix + "?" + rawQuery + "&" + traceIDQueryParam + "=" + traceID
		}
		return base + suffix + "?" + rawQuery
	}
	if traceID != "" {
		return base + suffix + "?" + traceIDQueryParam + "=" + traceID
	}
	return base + suffix
}

// isCleanRedirectChars reports whether every byte of s is in cleanRedirectChar.
func isCleanRedirectChars(s string) bool {
	for i := range len(s) {
		if !cleanRedirectChar[s[i]] {
			return false
		}
	}
	return true
}

// isCleanRedirectURL reports whether u is an absolute ASCII HTTP(S) URL
// safe to emit directly without net/url parsing or HTML escaping beyond '&'.
func isCleanRedirectURL(u string) bool {
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		return false
	}
	return isCleanRedirectChars(u)
}

// redirectV2 sets X-Request-Id (when non-empty) and writes an HTTP 307 redirect,
// packing both header slices into a single [2]string allocation on the clean fast path.
func redirectV2(w http.ResponseWriter, r *http.Request, traceID, targetURL string, clean bool) {
	if !clean && !isCleanRedirectURL(targetURL) {
		if traceID != "" {
			w.Header()[traceIDHeader] = []string{traceID}
		}
		http.Redirect(w, r, targetURL, http.StatusTemporaryRedirect)
		return
	}
	redirectTemporaryClean(w, r, traceID, targetURL, r.URL.RawQuery != "")
}

// writePlainError matches net/http.Error for static ASCII messages without header canonicalization or fmt allocations.
func writePlainError(w http.ResponseWriter, body []byte, code int) {
	h := w.Header()
	delete(h, "Content-Length")
	h["Content-Type"] = headerPlainTextType
	h["X-Content-Type-Options"] = headerNoSniff
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

// redirectTemporaryClean writes an HTTP 307 redirect for a pre-validated clean ASCII URL.
// mayHaveAmp is false only when the caller verified targetURL contains no '&'.
func redirectTemporaryClean(w http.ResponseWriter, r *http.Request, traceID, targetURL string, mayHaveAmp bool) {
	h := w.Header()
	if traceID != "" {
		pair := [2]string{traceID, targetURL}
		h[traceIDHeader] = pair[0:1:1]
		h["Location"] = pair[1:2:2]
	} else {
		h["Location"] = []string{targetURL}
	}
	h["Content-Type"] = headerHTMLContentType
	w.WriteHeader(http.StatusTemporaryRedirect)
	if r.Method == http.MethodHead {
		return
	}
	const htmlSuffix = `">Temporary Redirect</a>.` + "\n\n"
	bp := redirectBufPool.Get().(*[512]byte)
	if (!mayHaveAmp || strings.IndexByte(targetURL, '&') < 0) && len(targetURL) <= len(bp)-9-len(htmlSuffix) {
		n := 9 + copy(bp[9:], targetURL)
		n += copy(bp[n:], htmlSuffix)
		_, _ = w.Write(bp[:n])
		redirectBufPool.Put(bp)
		return
	}
	buf := bp[:9]
	for i := range len(targetURL) {
		if targetURL[i] == '&' {
			buf = append(buf, "&amp;"...)
		} else {
			buf = append(buf, targetURL[i])
		}
	}
	buf = append(buf, htmlSuffix...)
	_, _ = w.Write(buf)
	redirectBufPool.Put(bp)
}

// randRead may be overridden in tests to inject a failure path; nil uses
// Go's runtime OS-seeded ChaCha8 CSPRNG via math/rand/v2.Uint64.
var randRead func([]byte) (int, error)

// GenerateTraceID creates a compliant 128-bit trace ID
func GenerateTraceID() (string, error) {
	var out [32]byte
	if randRead == nil {
		var raw [16]byte
		binary.LittleEndian.PutUint64(raw[:8], rand.Uint64()) //nolint:gosec // non-auth trace correlation ID; Go runtime ChaCha8 is OS-seeded
		binary.LittleEndian.PutUint64(raw[8:], rand.Uint64()) //nolint:gosec // non-auth trace correlation ID; Go runtime ChaCha8 is OS-seeded
		hex.Encode(out[:], raw[:])
		return string(out[:]), nil
	}
	var raw [16]byte // 16 bytes = 128 bits
	if _, err := randRead(raw[:]); err != nil {
		return "", err
	}
	hex.Encode(out[:], raw[:])
	return string(out[:]), nil
}

// traceIDForRequest returns the trace ID used to correlate this request's
// logs with the follow-up request the client makes to the redirect target.
//
// It prefers trace IDs already assigned by tracing infrastructure in front
// of archeio: W3C traceparent, then X-Cloud-Trace-Context (set by Cloud Run's
// HTTPS frontend even when the client sends nothing), falling back to
// generating a fresh ID.
//
// The returned value is either empty or guaranteed to be 32 hex characters,
// safe to embed in URLs and headers.
func traceIDForRequest(r *http.Request) string {
	// W3C trace-context: traceparent: <version>-<trace-id>-<parent-id>-<flags>
	if tp := headerGet(r.Header, "Traceparent"); tp != "" {
		if _, rest, ok := strings.Cut(tp, "-"); ok {
			if id, rest2, ok := strings.Cut(rest, "-"); ok && strings.IndexByte(rest2, '-') >= 0 && isValidTraceID(id) {
				return id
			}
		}
	}
	// X-Cloud-Trace-Context: TRACE_ID/SPAN_ID;o=OPTIONS
	if xctc := headerGet(r.Header, "X-Cloud-Trace-Context"); xctc != "" {
		id, _, _ := strings.Cut(xctc, "/")
		if isValidTraceID(id) {
			return id
		}
	}
	id, err := GenerateTraceID()
	if err != nil {
		// trace correlation is best-effort, don't fail serving
		klog.ErrorS(err, "failed to generate trace ID")
		return ""
	}
	return id
}

// isValidTraceID reports whether s is a 32-character ASCII hex trace ID.
func isValidTraceID(s string) bool {
	if len(s) != 32 {
		return false
	}
	_ = s[31]
	var bad byte
	for i := 0; i < 32; i += 4 {
		bad |= hexInvalid[s[i]] | hexInvalid[s[i+1]] | hexInvalid[s[i+2]] | hexInvalid[s[i+3]]
	}
	return (bad & 1) == 0
}

// parseV2Path splits a /v2/<name>/<action>/<ref> path into image, action, and ref.
func parseV2Path(rPath string) (image, action, ref string, ok bool) {
	if !strings.HasPrefix(rPath, "/v2/") {
		return "", "", "", false
	}
	lastSlash := strings.LastIndexByte(rPath, '/')
	if lastSlash <= 4 || lastSlash+1 >= len(rPath) {
		return "", "", "", false
	}
	prevSlash := strings.LastIndexByte(rPath[:lastSlash], '/')
	if prevSlash < 4 {
		return "", "", "", false
	}
	return rPath[4:prevSlash], rPath[prevSlash+1 : lastSlash], rPath[lastSlash+1:], true
}

// parseDigest validates OCI digests per the OCI image-spec grammar
// (https://github.com/opencontainers/image-spec/blob/main/descriptor.md#digests)
// of the form <algo>:<encoded> where encoded uses [a-zA-Z0-9=_-],
// returning the index of the separating ':' and true on match.
func parseDigest(s string) (int, bool) {
	colon := 6
	if len(s) <= 7 || s[6] != ':' {
		colon = strings.IndexByte(s, ':')
		if colon <= 0 || colon+1 >= len(s) {
			return -1, false
		}
	} else if strings.IndexByte(s[:colon], ':') >= 0 {
		return -1, false
	}
	tail := s[colon+1:]
	var bad byte
	i := 0
	for ; i+3 < len(tail); i += 4 {
		bad |= digestInvalid[tail[i]] | digestInvalid[tail[i+1]] | digestInvalid[tail[i+2]] | digestInvalid[tail[i+3]]
	}
	for ; i < len(tail); i++ {
		bad |= digestInvalid[tail[i]]
	}
	if bad != 0 {
		return -1, false
	}
	return colon, true
}

// isCosignTag matches cosign signature/attestation tags (sha256-<64 lowercase hex>.(sig|att)),
// see https://github.com/sigstore/cosign/blob/main/specs/SIGNATURE_SPEC.md
func isCosignTag(s string) bool {
	if len(s) != 75 || !strings.HasPrefix(s, "sha256-") {
		return false
	}
	suffix := s[71:]
	if suffix != ".sig" && suffix != ".att" {
		return false
	}
	var bad byte
	for i := 7; i < 71; i += 4 {
		bad |= hexInvalid[s[i]] | hexInvalid[s[i+1]] | hexInvalid[s[i+2]] | hexInvalid[s[i+3]]
	}
	return bad == 0
}

// withTraceID appends traceID to redirectURL as a query parameter
// traceID must be pre-validated (see traceIDForRequest), empty is a no-op
func withTraceID(redirectURL, traceID string) string {
	if traceID == "" {
		return redirectURL
	}
	sep := "?"
	if strings.Contains(redirectURL, "?") {
		sep = "&"
	}
	return redirectURL + sep + traceIDQueryParam + "=" + traceID
}

// serveToken implements a minimal docker/distribution token endpoint
// https://distribution.github.io/distribution/spec/auth/token/
//
// The "token" is NOT authentication: it is a pull-session correlation ID.
// Clients present it as `Authorization: Bearer <id>` on every subsequent
// request of the pull, which lets us correlate all requests in one image
// pull without any client changes.
func serveToken(w http.ResponseWriter, r *http.Request, v2 klog.Verbose) {
	pullID := traceIDForRequest(r)
	if pullID == "" {
		writePlainError(w, bodyInternal, http.StatusInternalServerError)
		return
	}
	// scope ties the pull ID to the repository being pulled in our logs
	if v2.Enabled() {
		q := r.URL.Query()
		v2.InfoS("issuing pull correlation token",
			"traceID", pullID,
			"scope", q.Get("scope"),
			"service", q.Get("service"),
		)
	}
	h := w.Header()
	h[traceIDHeader] = []string{pullID}
	h["Content-Type"] = headerJSONContentType
	// pullID is validated 32-hex (see traceIDForRequest), safe to embed;
	// reuse redirectBufPool slice past the pre-filled 9-byte "<a href=\"" prefix.
	bp := redirectBufPool.Get().(*[512]byte)
	buf := append(bp[9:9], `{"token":"`...)
	buf = append(buf, pullID...)
	buf = append(buf, `","expires_in":3600}`...)
	_, _ = w.Write(buf)
	redirectBufPool.Put(bp)
}

// headerGet returns the first value for an already-canonical HTTP header key.
func headerGet(h http.Header, canonicalKey string) string {
	if v := h[canonicalKey]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// bearerPullID extracts and validates a pull correlation ID from the
// Authorization header, returning "" if absent or invalid
//
// NOTE: the value is client-controlled, it MUST be strictly validated
func bearerPullID(r *http.Request) string {
	token, ok := strings.CutPrefix(headerGet(r.Header, "Authorization"), "Bearer ")
	if !ok || !isValidTraceID(token) {
		return ""
	}
	return token
}

// requestScheme returns the external scheme for the request, respecting
// the X-Forwarded-Proto header set by Cloud Run / load balancers
func requestScheme(r *http.Request) string {
	if proto := headerGet(r.Header, "X-Forwarded-Proto"); proto == "http" || proto == "https" {
		return proto
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}
