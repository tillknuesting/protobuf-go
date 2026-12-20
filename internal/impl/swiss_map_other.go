// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !go1.26 || go1.28 || purego || protoreflect

package impl

import "unsafe"

const (
	swissModeDisabled    uint8 = 0
	swissModeInterleaved uint8 = 1
	swissModeSplit       uint8 = 2
	swissMultiTableOK          = false
	swissArenaStrStrOK         = false
	swissArenaStrI64OK         = false
	swissArenaStrPtrOK         = false
)

type swissTable struct {
	used       uint16
	capacity   uint16
	growthLeft uint16
	localDepth uint8
	index      int
	groupsData unsafe.Pointer
	lengthMask uint64
}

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

type swissStrStrGroupMem struct {
	ctrls uint64
	slots [8]strStrSlot
}

type swissStrI64GroupMem struct {
	ctrls uint64
	slots [8]strI64Slot
}

type swissStrPtrGroupMem struct {
	ctrls uint64
	slots [8]strPtrSlot
}

type swissMapSlab struct{}

func swissStrStrGroup(unsafe.Pointer) (unsafe.Pointer, uint64, uint8) { return nil, 0, 0 }
func swissStrStrAt(unsafe.Pointer, uintptr, uint8) (string, string)   { return "", "" }
func swissStrI64Group(unsafe.Pointer) (unsafe.Pointer, uint64, uint8) { return nil, 0, 0 }
func swissStrI64At(unsafe.Pointer, uintptr, uint8) (string, int64)    { return "", 0 }
func swissStrPtrGroup(unsafe.Pointer) (unsafe.Pointer, uint64, uint8) { return nil, 0, 0 }
func swissStrPtrAt(unsafe.Pointer, uintptr, uint8) (string, unsafe.Pointer) {
	return "", nil
}
func swissStrStrTables(unsafe.Pointer) (unsafe.Pointer, int, uint8) { return nil, 0, 0 }
func swissStrI64Tables(unsafe.Pointer) (unsafe.Pointer, int, uint8) { return nil, 0, 0 }
func swissStrPtrTables(unsafe.Pointer) (unsafe.Pointer, int, uint8) { return nil, 0, 0 }
func swissTableAt(unsafe.Pointer, int) *swissTable                  { return nil }
func canDirectMapStringPtr() bool                                   { return false }

func initStrStrMapField(fp unsafe.Pointer, _ *decodeArena, cntHint int) {
	if cntHint > 8 {
		*(*map[string]string)(fp) = make(map[string]string, cntHint)
	} else {
		*(*map[string]string)(fp) = make(map[string]string)
	}
}

func initStrI64MapField(fp unsafe.Pointer, _ *decodeArena, cntHint int) {
	if cntHint > 8 {
		*(*map[string]int64)(fp) = make(map[string]int64, cntHint)
	} else {
		*(*map[string]int64)(fp) = make(map[string]int64)
	}
}

func initStrPtrMapField(fp unsafe.Pointer, _ *decodeArena, cntHint int) {
	if cntHint > 8 {
		*(*map[string]unsafe.Pointer)(fp) = make(map[string]unsafe.Pointer, cntHint)
	} else {
		*(*map[string]unsafe.Pointer)(fp) = make(map[string]unsafe.Pointer)
	}
}
