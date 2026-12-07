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

package cidrs

import (
	"net/netip"
	"testing"
)

func TestTrieMap(t *testing.T) {
	trieMap := NewTrieMap[string]()
	for value, cidrs := range testCIDRS {
		for _, cidr := range cidrs {
			trieMap.Insert(cidr, value)
		}
	}
	for i := range testCases {
		tc := testCases[i]
		t.Run(tc.Addr.String(), func(t *testing.T) {
			t.Parallel()
			// NOTE: we set region == "" for no-contains
			expectedContains := tc.ExpectedRegion != ""
			ip := tc.Addr
			region, contains := trieMap.GetIP(ip)
			if contains != expectedContains || region != tc.ExpectedRegion {
				t.Fatalf(
					"result does not match for %v, got: (%q, %t) expected: (%q, %t)",
					ip, region, contains, tc.ExpectedRegion, expectedContains,
				)
			}
		})
	}
}

func TestTrieMapEmpty(t *testing.T) {
	trieMap := NewTrieMap[string]()
	v, contains := trieMap.GetIP(netip.MustParseAddr("127.0.0.1"))
	if contains || v != "" {
		t.Fatalf("empty TrieMap should not contain anything")
	}
	v, contains = trieMap.GetIP(netip.MustParseAddr("::1"))
	if contains || v != "" {
		t.Fatalf("empty TrieMap should not contain anything")
	}
}

func TestTrieMapSlashZero(t *testing.T) {
	// test the ??? case that we insert into the root with a /0
	trieMap := NewTrieMap[string]()
	trieMap.Insert(netip.MustParsePrefix("0.0.0.0/0"), "all-ipv4")
	trieMap.Insert(netip.MustParsePrefix("::/0"), "all-ipv6")
	v, contains := trieMap.GetIP(netip.MustParseAddr("127.0.0.1"))
	if !contains || v != "all-ipv4" {
		t.Fatalf("TrieMap failed to match IPv4 with all IPs in one /0")
	}
	v, contains = trieMap.GetIP(netip.MustParseAddr("::1"))
	if !contains || v != "all-ipv6" {
		t.Fatalf("TrieMap failed to match IPv6 with all IPs in one /0")
	}
}

func TestTrieMapIPv6AndOverlappingPrefixes(t *testing.T) {
	trieMap := NewTrieMap[string]()
	// Shorter IPv4 prefix before longer within same nibble and across nibbles
	trieMap.Insert(netip.MustParsePrefix("10.0.0.0/21"), "short-v4")
	trieMap.Insert(netip.MustParsePrefix("10.0.0.0/24"), "long-same-nibble-v4")
	trieMap.Insert(netip.MustParsePrefix("10.0.0.1/32"), "long-cross-nibble-v4")
	// Longer before shorter within same nibble
	trieMap.Insert(netip.MustParsePrefix("10.1.0.0/24"), "long-first-v4")
	trieMap.Insert(netip.MustParsePrefix("10.1.0.0/21"), "short-second-v4")
	// Short prefixes landing directly in the 12-bit IPv4 and 8-bit IPv6 root tables
	trieMap.Insert(netip.MustParsePrefix("20.0.0.0/8"), "root-v4")
	trieMap.Insert(netip.MustParsePrefix("20.1.0.0/16"), "under-root-v4")
	trieMap.Insert(netip.MustParsePrefix("2400::/8"), "root-v6")
	trieMap.Insert(netip.MustParsePrefix("2400:1::/32"), "under-root-v6")
	// Shorter IPv6 prefix before longer in both ipHi and ipLo (> /64)
	trieMap.Insert(netip.MustParsePrefix("2001:db8:1::/48"), "short-v6-hi")
	trieMap.Insert(netip.MustParsePrefix("2001:db8:1::1/128"), "long-v6-hi")
	trieMap.Insert(netip.MustParsePrefix("2001:db8:2::/96"), "short-v6-lo")
	trieMap.Insert(netip.MustParsePrefix("2001:db8:2::1/128"), "long-v6-lo")

	checks := []struct {
		ip   string
		want string
		ok   bool
	}{
		{"10.0.0.1", "short-v4", true},
		{"10.1.0.1", "short-second-v4", true},
		{"20.1.2.3", "root-v4", true},
		{"2400:1::1", "root-v6", true},
		{"2001:db8:1::1", "short-v6-hi", true},
		{"2001:db8:2::1", "short-v6-lo", true},
		{"2001:db9::1", "", false},  // miss in ipHi after root hit
		{"2600::1", "", false},      // miss directly in ipv6Root
		{"198.51.100.1", "", false}, // miss directly in ipv4Root
	}
	for _, tc := range checks {
		got, ok := trieMap.GetIP(netip.MustParseAddr(tc.ip))
		if ok != tc.ok || got != tc.want {
			t.Fatalf("GetIP(%s) = (%q, %t), want (%q, %t)", tc.ip, got, ok, tc.want, tc.ok)
		}
	}
}

func TestTrieMapZeroValueAndInvalidPrefix(t *testing.T) {
	var zero TrieMap[string]
	if _, ok := zero.GetIP(netip.MustParseAddr("192.0.2.1")); ok {
		t.Fatal("expected zero-value TrieMap IPv4 lookup to return false")
	}
	if _, ok := zero.GetIP(netip.MustParseAddr("2001:db8::1")); ok {
		t.Fatal("expected zero-value TrieMap IPv6 lookup to return false")
	}
	zero.Insert(netip.Prefix{}, "ignored")
	if _, ok := zero.GetIP(netip.MustParseAddr("192.0.2.1")); ok {
		t.Fatal("expected invalid prefix insert to be ignored")
	}
}

func TestTrieMapRejectsInvalidAndZonedAddresses(t *testing.T) {
	trie := NewTrieMap[string]()
	trie.Insert(netip.MustParsePrefix("::/0"), "all-v6")
	trie.Insert(netip.MustParsePrefix("2001:db8::/32"), "doc-v6")

	if got, ok := trie.GetIP(netip.Addr{}); ok {
		t.Fatalf("GetIP(netip.Addr{}) = (%q, true), want false", got)
	}
	zoned := netip.MustParseAddr("2001:db8::1%eth0")
	if got, ok := trie.GetIP(zoned); ok {
		t.Fatalf("GetIP(%s) = (%q, true), want false", zoned, got)
	}
}
