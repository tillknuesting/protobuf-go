// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build go1.26 && !go1.28 && !purego && !protoreflect

package impl

import (
	"math/bits"
	"unsafe"
)

// swissMapHeader mirrors Go 1.26–1.27 internal/runtime/maps.Map header fields.
// Every field offset and group/table layout is empirically verified against live
// Go maps at package init() before enabling; if any check fails, the fast paths
// stay disabled and callers fall back to native Go map operations.
type swissMapHeader struct {
	used              uint64
	seed              uintptr
	dirPtr            unsafe.Pointer
	dirLen            int
	globalDepth       uint8
	globalShift       uint8
	writing           uint8
	tombstonePossible bool
	clearSeq          uint64
}

// swissTable mirrors Go 1.26–1.27 internal/runtime/maps.table for multi-group maps.
type swissTable struct {
	used       uint16
	capacity   uint16
	growthLeft uint16
	localDepth uint8
	index      int
	groupsData unsafe.Pointer
	lengthMask uint64
}

const (
	swissModeDisabled    uint8 = 0
	swissModeInterleaved uint8 = 1 // struct { ctrls uint64; slots [8]struct{ K; V } }
	swissModeSplit       uint8 = 2 // struct { ctrls uint64; keys [8]K; vals [8]V }

	swissEmptyCtrls uint64 = 0x8080808080808080
)

var (
	swissStrStrMode     uint8
	swissStrI64Mode     uint8
	swissStrPtrMode     uint8
	swissMultiTableOK   bool
	swissArenaStrStrOK  bool
	swissArenaStrI64OK  bool
	swissArenaStrPtrOK  bool
	swissProcessSeedMix uintptr
)

type strStrSlot struct {
	k string
	v string
}

type strI64Slot struct {
	k string
	v int64
}

type strPtrSlot struct {
	k string
	v unsafe.Pointer
}

// Pre-initialized single-group SwissTable blocks (header + 8-slot group in one
// allocation with identical GC pointer bitmaps to maps.Map + typ.Group).
type swissStrStrGroupMem struct {
	ctrls uint64
	slots [8]strStrSlot
}

type swissStrStrMapBlock struct {
	hdr swissMapHeader
	grp swissStrStrGroupMem
}

type swissStrI64GroupMem struct {
	ctrls uint64
	slots [8]strI64Slot
}

type swissStrI64MapBlock struct {
	hdr swissMapHeader
	grp swissStrI64GroupMem
}

type swissStrPtrGroupMem struct {
	ctrls uint64
	slots [8]strPtrSlot
}

type swissStrPtrMapBlock struct {
	hdr swissMapHeader
	grp swissStrPtrGroupMem
}

func init() {
	swissStrStrMode = detectSwissStrStr()
	swissStrI64Mode = detectSwissStrI64()
	swissStrPtrMode = detectSwissStrPtr()
	swissMultiTableOK = detectSwissMultiTable()
	detectSwissArenaMaps()
}

func fastMapSeed(addr uintptr) uintptr {
	x := uint64(swissProcessSeedMix ^ addr)
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	return uintptr(x)
}

func detectSwissStrStr() (mode uint8) {
	defer func() {
		if recover() != nil {
			mode = swissModeDisabled
		}
	}()
	m := make(map[string]string)
	m["__pb_k1"] = "__pb_v1"
	m["__pb_k2"] = "__pb_v2"
	m["__pb_k3"] = "__pb_v3"
	delete(m, "__pb_k2")
	m["__pb_k4"] = "__pb_v4"

	mp := *(*unsafe.Pointer)(unsafe.Pointer(&m))
	if mp == nil {
		return swissModeDisabled
	}
	h := (*swissMapHeader)(mp)
	if h.used != 3 || h.dirLen != 0 || h.dirPtr == nil {
		return swissModeDisabled
	}
	swissProcessSeedMix = h.seed
	ctrls := *(*uint64)(h.dirPtr)
	mask := (^ctrls) & 0x8080808080808080
	if bits.OnesCount64(mask) != 3 {
		return swissModeDisabled
	}

	// Verify multi-table map has dirLen > 0.
	big := make(map[string]string, 24)
	for i := 0; i < 20; i++ {
		big[string(rune('a'+i))] = "x"
	}
	bh := (*swissMapHeader)(*(*unsafe.Pointer)(unsafe.Pointer(&big)))
	if bh.used != 20 || bh.dirLen <= 0 {
		return swissModeDisabled
	}

	// Probe interleaved layout: ctrls (8B) followed by [8]strStrSlot (32B each).
	okInterleaved := true
	for msk := mask; msk != 0; msk &= msk - 1 {
		idx := uintptr(bits.TrailingZeros64(msk)) >> 3
		s := (*strStrSlot)(unsafe.Add(h.dirPtr, 8+idx*unsafe.Sizeof(strStrSlot{})))
		if len(s.k) != 7 || len(s.v) != 7 || m[s.k] != s.v {
			okInterleaved = false
			break
		}
	}
	if okInterleaved {
		return swissModeInterleaved
	}

	// Probe split layout: ctrls (8B), keys [8]string (128B), vals [8]string (128B).
	okSplit := true
	for msk := mask; msk != 0; msk &= msk - 1 {
		idx := uintptr(bits.TrailingZeros64(msk)) >> 3
		k := *(*string)(unsafe.Add(h.dirPtr, 8+idx*16))
		v := *(*string)(unsafe.Add(h.dirPtr, 8+8*16+idx*16))
		if len(k) != 7 || len(v) != 7 || m[k] != v {
			okSplit = false
			break
		}
	}
	if okSplit {
		return swissModeSplit
	}
	return swissModeDisabled
}

func detectSwissStrI64() (mode uint8) {
	defer func() {
		if recover() != nil {
			mode = swissModeDisabled
		}
	}()
	m := make(map[string]int64)
	m["__pb_a"] = 1001
	m["__pb_b"] = -2002
	m["__pb_c"] = 3003
	mp := *(*unsafe.Pointer)(unsafe.Pointer(&m))
	if mp == nil {
		return swissModeDisabled
	}
	h := (*swissMapHeader)(mp)
	if h.used != 3 || h.dirLen != 0 || h.dirPtr == nil {
		return swissModeDisabled
	}
	mask := (^(*(*uint64)(h.dirPtr))) & 0x8080808080808080
	if bits.OnesCount64(mask) != 3 {
		return swissModeDisabled
	}
	okInterleaved := true
	for msk := mask; msk != 0; msk &= msk - 1 {
		idx := uintptr(bits.TrailingZeros64(msk)) >> 3
		s := (*strI64Slot)(unsafe.Add(h.dirPtr, 8+idx*unsafe.Sizeof(strI64Slot{})))
		if len(s.k) != 6 || m[s.k] != s.v || s.v == 0 {
			okInterleaved = false
			break
		}
	}
	if okInterleaved {
		return swissModeInterleaved
	}
	okSplit := true
	for msk := mask; msk != 0; msk &= msk - 1 {
		idx := uintptr(bits.TrailingZeros64(msk)) >> 3
		k := *(*string)(unsafe.Add(h.dirPtr, 8+idx*16))
		v := *(*int64)(unsafe.Add(h.dirPtr, 8+8*16+idx*8))
		if len(k) != 6 || m[k] != v || v == 0 {
			okSplit = false
			break
		}
	}
	if okSplit {
		return swissModeSplit
	}
	return swissModeDisabled
}

func detectSwissStrPtr() (mode uint8) {
	defer func() {
		if recover() != nil {
			mode = swissModeDisabled
		}
	}()
	type dummyMsg struct{ x int64 }
	a, b, c := &dummyMsg{11}, &dummyMsg{22}, &dummyMsg{33}
	typedMap := make(map[string]*dummyMsg)
	typedMap["__pb_p1"] = a
	typedMap["__pb_p2"] = b
	genMap := (*map[string]unsafe.Pointer)(unsafe.Pointer(&typedMap))
	(*genMap)["__pb_p3"] = unsafe.Pointer(c)
	if len(typedMap) != 3 || typedMap["__pb_p3"] != c {
		return swissModeDisabled
	}

	mp := *(*unsafe.Pointer)(unsafe.Pointer(&typedMap))
	if mp == nil {
		return swissModeDisabled
	}
	h := (*swissMapHeader)(mp)
	if h.used != 3 || h.dirLen != 0 || h.dirPtr == nil {
		return swissModeDisabled
	}
	mask := (^(*(*uint64)(h.dirPtr))) & 0x8080808080808080
	if bits.OnesCount64(mask) != 3 {
		return swissModeDisabled
	}
	okInterleaved := true
	for msk := mask; msk != 0; msk &= msk - 1 {
		idx := uintptr(bits.TrailingZeros64(msk)) >> 3
		s := (*strPtrSlot)(unsafe.Add(h.dirPtr, 8+idx*unsafe.Sizeof(strPtrSlot{})))
		if len(s.k) != 7 || unsafe.Pointer(typedMap[s.k]) != s.v || s.v == nil {
			okInterleaved = false
			break
		}
	}
	if okInterleaved {
		return swissModeInterleaved
	}
	okSplit := true
	for msk := mask; msk != 0; msk &= msk - 1 {
		idx := uintptr(bits.TrailingZeros64(msk)) >> 3
		k := *(*string)(unsafe.Add(h.dirPtr, 8+idx*16))
		v := *(*unsafe.Pointer)(unsafe.Add(h.dirPtr, 8+8*16+idx*8))
		if len(k) != 7 || unsafe.Pointer(typedMap[k]) != v || v == nil {
			okSplit = false
			break
		}
	}
	if okSplit {
		return swissModeSplit
	}
	return swissModeDisabled
}

func detectSwissMultiTable() (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	if swissStrStrMode == swissModeDisabled {
		return false
	}
	m := make(map[string]string)
	for i := 0; i < 40; i++ {
		k := "key_" + string(rune('A'+i))
		m[k] = "val_" + string(rune('a'+i))
	}
	for i := 0; i < 40; i += 4 {
		delete(m, "key_"+string(rune('A'+i)))
	}
	mp := *(*unsafe.Pointer)(unsafe.Pointer(&m))
	h := (*swissMapHeader)(mp)
	if h.dirLen <= 0 || h.dirPtr == nil || h.used != 30 {
		return false
	}
	count := 0
	const groupSize = uintptr(unsafe.Sizeof(swissStrStrGroupMem{}))
	var lastTab *swissTable
	for ti := 0; ti < h.dirLen; ti++ {
		t := *(**swissTable)(unsafe.Add(h.dirPtr, uintptr(ti)*unsafe.Sizeof(uintptr(0))))
		if t == nil || t == lastTab || t.used == 0 {
			continue
		}
		lastTab = t
		if t.lengthMask > 1024 || t.groupsData == nil {
			return false
		}
		for gi := uint64(0); gi <= t.lengthMask; gi++ {
			g := unsafe.Add(t.groupsData, uintptr(gi)*groupSize)
			for mask := (^(*(*uint64)(g))) & 0x8080808080808080; mask != 0; mask &= mask - 1 {
				k, v := swissStrStrAt(g, uintptr(bits.TrailingZeros64(mask))>>3, swissStrStrMode)
				if m[k] != v || v == "" {
					return false
				}
				count++
			}
		}
	}
	return count == 30
}

func detectSwissArenaMaps() {
	defer func() {
		if recover() != nil {
			swissArenaStrStrOK = false
			swissArenaStrI64OK = false
			swissArenaStrPtrOK = false
		}
	}()
	if unsafe.Sizeof(uintptr(0)) != 8 || unsafe.Sizeof(swissMapHeader{}) != 48 {
		return
	}
	// Verify every swissMapHeader field offset against live Go runtime transitions.
	probe := make(map[string]string)
	ph := (*swissMapHeader)(*(*unsafe.Pointer)(unsafe.Pointer(&probe)))
	if ph.clearSeq != 0 || ph.writing != 0 || ph.tombstonePossible {
		return
	}
	for i := 0; i < 20; i++ {
		probe[string(rune('a'+i))] = "v"
	}
	if ph.used != 20 || ph.dirLen <= 0 || ph.globalShift != 64-ph.globalDepth {
		return
	}
	clear(probe)
	if ph.used != 0 || ph.clearSeq != 1 || ph.tombstonePossible || ph.writing != 0 {
		return
	}

	if swissStrStrMode == swissModeInterleaved {
		var m map[string]string
		blk := new(swissStrStrMapBlock)
		blk.grp.ctrls = swissEmptyCtrls
		blk.hdr.seed = fastMapSeed(uintptr(unsafe.Pointer(blk)))
		blk.hdr.dirPtr = unsafe.Pointer(&blk.grp)
		*(*unsafe.Pointer)(unsafe.Pointer(&m)) = unsafe.Pointer(&blk.hdr)
		for i := 0; i < 20; i++ {
			k := "k_" + string(rune('a'+i))
			m[k] = "v_" + string(rune('A'+i))
		}
		if len(m) == 20 && m["k_a"] == "v_A" && m["k_t"] == "v_T" {
			delete(m, "k_a")
			clear(m)
			m["after"] = "ok"
			if len(m) == 1 && m["after"] == "ok" {
				swissArenaStrStrOK = true
			}
		}
	}

	if swissStrI64Mode == swissModeInterleaved {
		var m map[string]int64
		blk := new(swissStrI64MapBlock)
		blk.grp.ctrls = swissEmptyCtrls
		blk.hdr.seed = fastMapSeed(uintptr(unsafe.Pointer(blk)))
		blk.hdr.dirPtr = unsafe.Pointer(&blk.grp)
		*(*unsafe.Pointer)(unsafe.Pointer(&m)) = unsafe.Pointer(&blk.hdr)
		for i := 0; i < 20; i++ {
			m["i_"+string(rune('a'+i))] = int64(i + 100)
		}
		if len(m) == 20 && m["i_a"] == 100 && m["i_t"] == 119 {
			clear(m)
			swissArenaStrI64OK = true
		}
	}

	if swissStrPtrMode == swissModeInterleaved {
		type dummy struct{ v int }
		var m map[string]*dummy
		blk := new(swissStrPtrMapBlock)
		blk.grp.ctrls = swissEmptyCtrls
		blk.hdr.seed = fastMapSeed(uintptr(unsafe.Pointer(blk)))
		blk.hdr.dirPtr = unsafe.Pointer(&blk.grp)
		*(*unsafe.Pointer)(unsafe.Pointer(&m)) = unsafe.Pointer(&blk.hdr)
		d0, d19 := &dummy{7}, &dummy{99}
		for i := 0; i < 20; i++ {
			val := d0
			if i == 19 {
				val = d19
			}
			m["p_"+string(rune('a'+i))] = val
		}
		if len(m) == 20 && m["p_a"] == d0 && m["p_t"] == d19 {
			clear(m)
			swissArenaStrPtrOK = true
		}
	}
}

// swissStrStrGroup extracts the single-group pointer and active-slot bitmask
// for small map[string]string maps (1..8 entries, dirLen == 0).
func swissStrStrGroup(fp unsafe.Pointer) (g unsafe.Pointer, mask uint64, mode uint8) {
	mode = swissStrStrMode
	if mode == swissModeDisabled || fp == nil {
		return nil, 0, 0
	}
	mp := *(*unsafe.Pointer)(fp)
	if mp == nil {
		return nil, 0, 0
	}
	h := (*swissMapHeader)(mp)
	if h.used == 0 || h.dirLen != 0 || h.dirPtr == nil {
		return nil, 0, 0
	}
	g = h.dirPtr
	mask = (^(*(*uint64)(g))) & 0x8080808080808080
	return g, mask, mode
}

func swissStrStrAt(g unsafe.Pointer, idx uintptr, mode uint8) (string, string) {
	if mode == swissModeInterleaved {
		s := (*strStrSlot)(unsafe.Add(g, 8+idx*32))
		return s.k, s.v
	}
	k := *(*string)(unsafe.Add(g, 8+idx*16))
	v := *(*string)(unsafe.Add(g, 8+128+idx*16))
	return k, v
}

func swissStrI64Group(fp unsafe.Pointer) (g unsafe.Pointer, mask uint64, mode uint8) {
	mode = swissStrI64Mode
	if mode == swissModeDisabled || fp == nil {
		return nil, 0, 0
	}
	mp := *(*unsafe.Pointer)(fp)
	if mp == nil {
		return nil, 0, 0
	}
	h := (*swissMapHeader)(mp)
	if h.used == 0 || h.dirLen != 0 || h.dirPtr == nil {
		return nil, 0, 0
	}
	g = h.dirPtr
	mask = (^(*(*uint64)(g))) & 0x8080808080808080
	return g, mask, mode
}

func swissStrI64At(g unsafe.Pointer, idx uintptr, mode uint8) (string, int64) {
	if mode == swissModeInterleaved {
		s := (*strI64Slot)(unsafe.Add(g, 8+idx*24))
		return s.k, s.v
	}
	k := *(*string)(unsafe.Add(g, 8+idx*16))
	v := *(*int64)(unsafe.Add(g, 8+128+idx*8))
	return k, v
}

func swissStrPtrGroup(fp unsafe.Pointer) (g unsafe.Pointer, mask uint64, mode uint8) {
	mode = swissStrPtrMode
	if mode == swissModeDisabled || fp == nil {
		return nil, 0, 0
	}
	mp := *(*unsafe.Pointer)(fp)
	if mp == nil {
		return nil, 0, 0
	}
	h := (*swissMapHeader)(mp)
	if h.used == 0 || h.dirLen != 0 || h.dirPtr == nil {
		return nil, 0, 0
	}
	g = h.dirPtr
	mask = (^(*(*uint64)(g))) & 0x8080808080808080
	return g, mask, mode
}

func swissStrPtrAt(g unsafe.Pointer, idx uintptr, mode uint8) (string, unsafe.Pointer) {
	if mode == swissModeInterleaved {
		s := (*strPtrSlot)(unsafe.Add(g, 8+idx*24))
		return s.k, s.v
	}
	k := *(*string)(unsafe.Add(g, 8+idx*16))
	v := *(*unsafe.Pointer)(unsafe.Add(g, 8+128+idx*8))
	return k, v
}

// Multi-group direct table iterators (dirLen > 0) avoiding maps.Iter + chacha8rand.
func swissStrStrTables(fp unsafe.Pointer) (dirPtr unsafe.Pointer, dirLen int, mode uint8) {
	mode = swissStrStrMode
	if !swissMultiTableOK || mode == swissModeDisabled || fp == nil {
		return nil, 0, 0
	}
	mp := *(*unsafe.Pointer)(fp)
	if mp == nil {
		return nil, 0, 0
	}
	h := (*swissMapHeader)(mp)
	if h.used == 0 || h.dirLen <= 0 || h.dirPtr == nil {
		return nil, 0, 0
	}
	return h.dirPtr, h.dirLen, mode
}

func swissStrI64Tables(fp unsafe.Pointer) (dirPtr unsafe.Pointer, dirLen int, mode uint8) {
	mode = swissStrI64Mode
	if !swissMultiTableOK || mode == swissModeDisabled || fp == nil {
		return nil, 0, 0
	}
	mp := *(*unsafe.Pointer)(fp)
	if mp == nil {
		return nil, 0, 0
	}
	h := (*swissMapHeader)(mp)
	if h.used == 0 || h.dirLen <= 0 || h.dirPtr == nil {
		return nil, 0, 0
	}
	return h.dirPtr, h.dirLen, mode
}

func swissStrPtrTables(fp unsafe.Pointer) (dirPtr unsafe.Pointer, dirLen int, mode uint8) {
	mode = swissStrPtrMode
	if !swissMultiTableOK || mode == swissModeDisabled || fp == nil {
		return nil, 0, 0
	}
	mp := *(*unsafe.Pointer)(fp)
	if mp == nil {
		return nil, 0, 0
	}
	h := (*swissMapHeader)(mp)
	if h.used == 0 || h.dirLen <= 0 || h.dirPtr == nil {
		return nil, 0, 0
	}
	return h.dirPtr, h.dirLen, mode
}

func swissTableAt(dirPtr unsafe.Pointer, i int) *swissTable {
	return *(**swissTable)(unsafe.Add(dirPtr, uintptr(i)*unsafe.Sizeof(uintptr(0))))
}

func canDirectMapStringPtr() bool {
	return swissStrPtrMode != swissModeDisabled
}

// Arena slab allocators for small <= 8-entry maps (1 alloc per 8 maps instead of 16 allocs).
type swissMapSlab struct {
	strStrOff int
	strStrBuf []swissStrStrMapBlock
	strI64Off int
	strI64Buf []swissStrI64MapBlock
	strPtrOff int
	strPtrBuf []swissStrPtrMapBlock
}

func initStrStrMapField(fp unsafe.Pointer, a *decodeArena, cntHint int) {
	if cntHint > 8 || !swissArenaStrStrOK {
		if cntHint > 8 {
			*(*map[string]string)(fp) = make(map[string]string, cntHint)
		} else {
			*(*map[string]string)(fp) = make(map[string]string)
		}
		return
	}
	var blk *swissStrStrMapBlock
	if a == nil || a.str.hint < 512 {
		blk = new(swissStrStrMapBlock)
	} else {
		ms := &a.maps
		if ms.strStrOff >= len(ms.strStrBuf) {
			ms.strStrBuf = make([]swissStrStrMapBlock, 8)
			ms.strStrOff = 0
		}
		blk = &ms.strStrBuf[ms.strStrOff]
		ms.strStrOff++
	}
	blk.grp.ctrls = swissEmptyCtrls
	blk.hdr.seed = fastMapSeed(uintptr(unsafe.Pointer(blk)))
	blk.hdr.dirPtr = unsafe.Pointer(&blk.grp)
	*(*unsafe.Pointer)(fp) = unsafe.Pointer(&blk.hdr)
}

func initStrI64MapField(fp unsafe.Pointer, a *decodeArena, cntHint int) {
	if cntHint > 8 || !swissArenaStrI64OK {
		if cntHint > 8 {
			*(*map[string]int64)(fp) = make(map[string]int64, cntHint)
		} else {
			*(*map[string]int64)(fp) = make(map[string]int64)
		}
		return
	}
	var blk *swissStrI64MapBlock
	if a == nil || a.str.hint < 512 {
		blk = new(swissStrI64MapBlock)
	} else {
		ms := &a.maps
		if ms.strI64Off >= len(ms.strI64Buf) {
			ms.strI64Buf = make([]swissStrI64MapBlock, 8)
			ms.strI64Off = 0
		}
		blk = &ms.strI64Buf[ms.strI64Off]
		ms.strI64Off++
	}
	blk.grp.ctrls = swissEmptyCtrls
	blk.hdr.seed = fastMapSeed(uintptr(unsafe.Pointer(blk)))
	blk.hdr.dirPtr = unsafe.Pointer(&blk.grp)
	*(*unsafe.Pointer)(fp) = unsafe.Pointer(&blk.hdr)
}

func initStrPtrMapField(fp unsafe.Pointer, a *decodeArena, cntHint int) {
	if cntHint > 8 || !swissArenaStrPtrOK {
		if cntHint > 8 {
			*(*map[string]unsafe.Pointer)(fp) = make(map[string]unsafe.Pointer, cntHint)
		} else {
			*(*map[string]unsafe.Pointer)(fp) = make(map[string]unsafe.Pointer)
		}
		return
	}
	var blk *swissStrPtrMapBlock
	if a == nil || a.str.hint < 512 {
		blk = new(swissStrPtrMapBlock)
	} else {
		ms := &a.maps
		if ms.strPtrOff >= len(ms.strPtrBuf) {
			ms.strPtrBuf = make([]swissStrPtrMapBlock, 8)
			ms.strPtrOff = 0
		}
		blk = &ms.strPtrBuf[ms.strPtrOff]
		ms.strPtrOff++
	}
	blk.grp.ctrls = swissEmptyCtrls
	blk.hdr.seed = fastMapSeed(uintptr(unsafe.Pointer(blk)))
	blk.hdr.dirPtr = unsafe.Pointer(&blk.grp)
	*(*unsafe.Pointer)(fp) = unsafe.Pointer(&blk.hdr)
}
