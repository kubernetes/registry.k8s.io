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

package clientip

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
)

// Get gets the client IP for an http.Request
//
// NOTE: currently these scenarios are supported:
// 1. no loadbalancer, local testing
// 2. behind Google Cloud LoadBalancer (as in cloudrun)
// 3. direct access to the Cloud Run endpoint (single X-Forwarded-For value)
func Get(r *http.Request) (netip.Addr, error) {
	// Upstream docs:
	// https://cloud.google.com/load-balancing/docs/https#x-forwarded-for_header
	//
	// If there is no X-Forwarded-For header on the incoming request,
	// these two IP addresses are the entire header value:
	// X-Forwarded-For: <client-ip>,<load-balancer-ip>
	//
	// If the request includes an X-Forwarded-For header, the load balancer
	// preserves the supplied value before the <client-ip>,<load-balancer-ip>:
	// X-Forwarded-For: [<supplied-value>,]<client-ip>,<load-balancer-ip>
	//
	// Caution: The load balancer does not verify any IP addresses that
	// precede <client-ip>,<load-balancer-ip> in this header.
	// The preceding IP addresses might contain other characters, including spaces.
	var rawXFwdFor string
	if vals := r.Header["X-Forwarded-For"]; len(vals) > 0 {
		rawXFwdFor = vals[0]
	}
	// clearly we are not in cloud if this header is not set, we can use
	// r.RemoteAddr in that case to support local testing
	// Go http server will always set this value for us
	if rawXFwdFor == "" {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			return netip.Addr{}, err
		}
		return parseAddrFast(host)
	}
	// assume we are in cloud run, get <client-ip> from load balancer header
	// local tests with direct connection to the server can also fake this
	// header which is fine + useful
	//
	// we want the second-to-last token (separated by ',' or ' '),
	// or the only token if there is just one (direct Cloud Run access)
	end := len(rawXFwdFor)
	for end > 0 && (rawXFwdFor[end-1] == ',' || rawXFwdFor[end-1] == ' ') {
		end--
	}
	if end == 0 {
		return netip.Addr{}, fmt.Errorf("invalid X-Forwarded-For value: %s", rawXFwdFor)
	}
	start := end
	for start > 0 && rawXFwdFor[start-1] != ',' && rawXFwdFor[start-1] != ' ' {
		start--
	}
	last := rawXFwdFor[start:end]
	end = start
	for end > 0 && (rawXFwdFor[end-1] == ',' || rawXFwdFor[end-1] == ' ') {
		end--
	}
	if end == 0 {
		// direct access to the Cloud Run endpoint (no GCLB in front):
		// Cloud Run's frontend sets X-Forwarded-For to just <client-ip>
		return parseAddrFast(last)
	}
	start = end
	for start > 0 && rawXFwdFor[start-1] != ',' && rawXFwdFor[start-1] != ' ' {
		start--
	}
	// behind GCLB: <client-ip>,<load-balancer-ip> so the client-ip is
	// 2 from the end
	return parseAddrFast(rawXFwdFor[start:end])
}

// parseAddrFast parses strict dotted-quad IPv4 addresses in a single pass and
// falls back to netip.ParseAddr for IPv6 or malformed inputs.
func parseAddrFast(s string) (netip.Addr, error) {
	n := len(s)
	if n >= 7 && n <= 15 {
		var octets [4]byte
		var octet, part int
		digits := 0
		valid := true
		for i := range n {
			c := s[i]
			if d := c - '0'; d <= 9 {
				if digits == 1 && octet == 0 {
					valid = false
					break
				}
				octet = octet*10 + int(d)
				digits++
				if octet > 255 {
					valid = false
					break
				}
			} else if c == '.' && digits > 0 && part < 3 {
				octets[part] = byte(octet)
				part++
				octet = 0
				digits = 0
			} else {
				valid = false
				break
			}
		}
		if valid && part == 3 && digits > 0 {
			octets[3] = byte(octet)
			return netip.AddrFrom4(octets), nil
		}
	}
	return netip.ParseAddr(s)
}
