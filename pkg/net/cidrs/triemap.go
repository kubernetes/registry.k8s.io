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
	"encoding/binary"
	"net/netip"
)

// TrieMap contains an efficient trie structure of netip.Prefix that can
// match a netip.Addr to the associated Prefix if any and return the value
// associated with it of type V.
//
// # Use NewTrieMap to instantiate
//
// NOTE: This is insert-only (no delete) and insertion is *not* thread-safe.
//
// See: https://vincent.bernat.ch/en/blog/2017-ipv4-route-lookup-linux
//
// For benchmarks with real data see ./aws/mapper_test.go
type TrieMap[V comparable] struct {
	// This is the real triemap, storing netip.Prefix -> int32 index into values.
	// Keeping the inner trie non-generic and pointer-free avoids GC scanning
	// overhead and improves cache locality.
	trieMap trieMap

	// values maps uint32 trie keys to V values via direct slice indexing.
	// valueToKey deduplicates repeated V insertions; lastValue avoids repeated
	// map hashing when inserting batches of CIDRs for the same value.
	values     []V
	valueToKey map[V]uint32
	lastValue  V
	lastKey    uint32
	hasLast    bool
}

// NewTrieMap[V] returns a new, properly allocated TrieMap[V]
func NewTrieMap[V comparable]() *TrieMap[V] {
	return &TrieMap[V]{}
}

// Reserve preallocates internal node arenas to reduce slice growth during bulk insertion.
func (t *TrieMap[V]) Reserve(ipv4Nodes, ipv6Nodes int) {
	if len(t.trieMap.ipv4Nodes) == 0 && ipv4Nodes > 0 {
		t.trieMap.ipv4Nodes = make([]nibbleNode, 1, ipv4Nodes+1)
	}
	if len(t.trieMap.ipv6Nodes) == 0 && ipv6Nodes > 0 {
		t.trieMap.ipv6Nodes = make([]nibbleNode, 1, ipv6Nodes+1)
	}
	if len(t.values) == 0 {
		t.values = make([]V, 0, 256)
		t.valueToKey = make(map[V]uint32, 256)
	}
}

func (t *TrieMap[V]) valueKey(value V) uint32 {
	if t.hasLast && value == t.lastValue {
		return t.lastKey
	}
	if t.valueToKey == nil {
		t.valueToKey = make(map[V]uint32)
	}
	key, alreadyHave := t.valueToKey[value]
	if !alreadyHave {
		// next key = length of values slice (insert-only, bounded well below 2^27)
		key = uint32(len(t.values)) //nolint:gosec // distinct values count fits in 27-bit leafKeyMask
		t.valueToKey[value] = key
		t.values = append(t.values, value)
	}
	t.lastValue = value
	t.lastKey = key
	t.hasLast = true
	return key
}

// Insert inserts value into TrieMap by index cidr
// You can later match a netip.Addr to value with GetIP
func (t *TrieMap[V]) Insert(cidr netip.Prefix, value V) {
	t.trieMap.Insert(cidr, t.valueKey(value))
}

// InsertBatch inserts all cidrs with the same value, resolving the value key once.
func (t *TrieMap[V]) InsertBatch(cidrs []netip.Prefix, value V) {
	key := t.valueKey(value)
	for _, cidr := range cidrs {
		t.trieMap.Insert(cidr, key)
	}
}

// GetIP returns the associated value for the matching cidr if any with contains=true,
// or else the default value of V and contains=false
func (t *TrieMap[V]) GetIP(ip netip.Addr) (value V, contains bool) {
	if !ip.IsValid() || ip.Zone() != "" {
		return
	}
	var key uint32
	if ip.Is4() {
		key, contains = t.trieMap.getIPv4(ip)
	} else {
		key, contains = t.trieMap.getIPv6(ip)
	}
	if !contains {
		return
	}
	value = t.values[key]
	return
}

const (
	// leafFlag marks a trie slot as a terminal match rather than a child node index.
	// Bits 27..30 hold the remaining prefix length within the table/nibble (1..12, smaller = shorter prefix);
	// bits 0..26 hold the value key index.
	leafFlag     = uint32(1) << 31
	leafRemShift = 27
	leafRemMask  = uint32(0xf) << leafRemShift
	leafKeyMask  = uint32(0x07ffffff)
)

// nibbleNode is a 64-byte (one cache line) pointer-free 16-way trie node.
// Slot value 0 means absent; top bit 1 means leaf match; otherwise child node index (>= 1).
type nibbleNode [16]uint32

// trieMap is the core implementation, storing netip.Prefix -> uint32 key.
// IPv4 uses a 12-bit root table followed by 4-bit nibble nodes; IPv6 uses an
// 8-bit root table followed by 4-bit nibble nodes. Index 0 in node slices is unused.
type trieMap struct {
	ipv4Root    [4096]uint32
	ipv6Root    [256]uint32
	ipv4Nodes   []nibbleNode
	ipv6Nodes   []nibbleNode
	ipv4RootKey uint32
	ipv6RootKey uint32
	hasIPv4Root bool
	hasIPv6Root bool
}

func (t *trieMap) Insert(cidr netip.Prefix, key uint32) {
	if !cidr.IsValid() {
		return
	}
	if cidr.Addr().Is4() {
		t.insertIPV4(cidr, key)
	} else {
		t.insertIPV6(cidr, key)
	}
}

// setLeaf writes a terminal prefix match into slots [base, base+count),
// preserving shorter (smaller rem) prefixes already present in any slot.
func setLeaf(slots []uint32, base, count, rem, key uint32) {
	remBits := rem << leafRemShift
	entry := leafFlag | remBits | key
	for i := base; i < base+count; i++ {
		cur := slots[i]
		if cur&leafFlag != 0 && (cur&leafRemMask) < remBits {
			continue
		}
		slots[i] = entry
	}
}

// allocNode returns the index of the next zeroed nibbleNode, avoiding a 64-byte
// zero copy when preallocated capacity is available.
func allocNode(nodes *[]nibbleNode) uint32 {
	s := *nodes
	idx := uint32(len(s)) //nolint:gosec // trie node arena index fits well within uint32
	if len(s) < cap(s) {
		*nodes = s[:idx+1]
	} else {
		*nodes = append(s, nibbleNode{})
	}
	return idx
}

func (t *trieMap) insertIPV4(cidr netip.Prefix, key uint32) {
	bits := cidr.Bits()
	if bits == 0 {
		t.ipv4RootKey = key
		t.hasIPv4Root = true
		return
	}
	ip := cidr.Addr().As4()
	ipInt := binary.BigEndian.Uint32(ip[:])
	if bits <= 12 {
		shift := uint32(12 - bits) //nolint:gosec // bits is in [1, 12]
		base := (ipInt >> (20 + shift)) << shift
		setLeaf(t.ipv4Root[:], base, uint32(1)<<shift, uint32(bits), key) //nolint:gosec // bits is in [1, 12]
		return
	}
	if len(t.ipv4Nodes) == 0 {
		t.ipv4Nodes = make([]nibbleNode, 1, 16)
	}
	rootIdx := ipInt >> 20
	curr := t.ipv4Root[rootIdx]
	if curr&leafFlag != 0 {
		return
	}
	if curr == 0 {
		curr = allocNode(&t.ipv4Nodes)
		t.ipv4Root[rootIdx] = curr
	}
	ipInt <<= 12
	bits -= 12
	for bits > 4 {
		nib := ipInt >> 28
		next := t.ipv4Nodes[curr][nib]
		if next&leafFlag != 0 {
			return
		}
		if next == 0 {
			next = allocNode(&t.ipv4Nodes)
			t.ipv4Nodes[curr][nib] = next
		}
		curr = next
		ipInt <<= 4
		bits -= 4
	}
	if bits == 4 {
		nib := ipInt >> 28
		cur := t.ipv4Nodes[curr][nib]
		if cur&leafFlag == 0 || (cur&leafRemMask) >= 4<<leafRemShift {
			t.ipv4Nodes[curr][nib] = leafFlag | (4 << leafRemShift) | key
		}
		return
	}
	shift := uint32(4 - bits) //nolint:gosec // bits is in [1, 3]
	base := (ipInt >> (28 + shift)) << shift
	setLeaf(t.ipv4Nodes[curr][:], base, uint32(1)<<shift, uint32(bits), key) //nolint:gosec // bits is in [1, 3]
}

func (t *trieMap) insertIPV6(cidr netip.Prefix, key uint32) {
	bits := cidr.Bits()
	if bits == 0 {
		t.ipv6RootKey = key
		t.hasIPv6Root = true
		return
	}
	ip := cidr.Addr().As16()
	ipHi := binary.BigEndian.Uint64(ip[:8])
	if bits <= 8 {
		shift := uint32(8 - bits)                                         //nolint:gosec // bits is in [1, 8]
		base := uint32(ipHi>>(56+shift)) << shift                         //nolint:gosec // shifted value is in [0, 255]
		setLeaf(t.ipv6Root[:], base, uint32(1)<<shift, uint32(bits), key) //nolint:gosec // bits is in [1, 8]
		return
	}
	if len(t.ipv6Nodes) == 0 {
		t.ipv6Nodes = make([]nibbleNode, 1, 16)
	}
	rootIdx := ipHi >> 56
	curr := t.ipv6Root[rootIdx]
	if curr&leafFlag != 0 {
		return
	}
	if curr == 0 {
		curr = allocNode(&t.ipv6Nodes)
		t.ipv6Root[rootIdx] = curr
	}
	ipHi <<= 8
	bits -= 8
	for i := 0; i < 14 && bits > 4; i++ {
		nib := ipHi >> 60
		next := t.ipv6Nodes[curr][nib]
		if next&leafFlag != 0 {
			return
		}
		if next == 0 {
			next = allocNode(&t.ipv6Nodes)
			t.ipv6Nodes[curr][nib] = next
		}
		curr = next
		ipHi <<= 4
		bits -= 4
	}
	if bits <= 4 && cidr.Bits() <= 64 {
		if bits == 4 {
			nib := ipHi >> 60
			cur := t.ipv6Nodes[curr][nib]
			if cur&leafFlag == 0 || (cur&leafRemMask) >= 4<<leafRemShift {
				t.ipv6Nodes[curr][nib] = leafFlag | (4 << leafRemShift) | key
			}
			return
		}
		shift := uint32(4 - bits)                                                //nolint:gosec // bits is in [1, 3]
		base := uint32(ipHi>>(60+shift)) << shift                                //nolint:gosec // shifted value is in [0, 15]
		setLeaf(t.ipv6Nodes[curr][:], base, uint32(1)<<shift, uint32(bits), key) //nolint:gosec // bits is in [1, 3]
		return
	}
	ipLo := binary.BigEndian.Uint64(ip[8:])
	for bits > 4 {
		nib := ipLo >> 60
		next := t.ipv6Nodes[curr][nib]
		if next&leafFlag != 0 {
			return
		}
		if next == 0 {
			next = allocNode(&t.ipv6Nodes)
			t.ipv6Nodes[curr][nib] = next
		}
		curr = next
		ipLo <<= 4
		bits -= 4
	}
	shift := uint32(4 - bits)                                                //nolint:gosec // bits is in [1, 4]
	base := uint32(ipLo>>(60+shift)) << shift                                //nolint:gosec // shifted value is in [0, 15]
	setLeaf(t.ipv6Nodes[curr][:], base, uint32(1)<<shift, uint32(bits), key) //nolint:gosec // bits is in [1, 4]
}

func (t *trieMap) getIPv4(addr netip.Addr) (uint32, bool) {
	if t.hasIPv4Root {
		return t.ipv4RootKey, true
	}
	ip := addr.As4()
	ipInt := binary.BigEndian.Uint32(ip[:])
	entry := t.ipv4Root[ipInt>>20]
	if entry == 0 {
		return 0, false
	}
	if entry&leafFlag != 0 {
		return entry & leafKeyMask, true
	}
	nodes := t.ipv4Nodes
	curr := entry
	ipInt <<= 12
	for range 5 {
		entry = nodes[curr][ipInt>>28]
		if entry == 0 {
			break
		}
		if entry&leafFlag != 0 {
			return entry & leafKeyMask, true
		}
		curr = entry
		ipInt <<= 4
	}
	return 0, false
}

func (t *trieMap) getIPv6(addr netip.Addr) (uint32, bool) {
	if t.hasIPv6Root {
		return t.ipv6RootKey, true
	}
	ip := addr.As16()
	ipHi := binary.BigEndian.Uint64(ip[:8])
	entry := t.ipv6Root[ipHi>>56]
	if entry == 0 {
		return 0, false
	}
	if entry&leafFlag != 0 {
		return entry & leafKeyMask, true
	}
	nodes := t.ipv6Nodes
	curr := entry
	ipHi <<= 8
	for range 14 {
		entry = nodes[curr][ipHi>>60]
		if entry == 0 {
			return 0, false
		}
		if entry&leafFlag != 0 {
			return entry & leafKeyMask, true
		}
		curr = entry
		ipHi <<= 4
	}
	ipLo := binary.BigEndian.Uint64(ip[8:])
	for range 16 {
		entry = nodes[curr][ipLo>>60]
		if entry == 0 {
			break
		}
		if entry&leafFlag != 0 {
			return entry & leafKeyMask, true
		}
		curr = entry
		ipLo <<= 4
	}
	return 0, false
}
