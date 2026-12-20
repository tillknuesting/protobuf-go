// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package impl

import (
	"math"
	"slices"
	"testing"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestSwissModes(t *testing.T) {
	m1 := map[string]string{"a": "1", "b": "2"}
	m2 := map[string]int64{"a": 1, "b": 2}
	_, msk1, mode1 := swissStrStrGroup(unsafe.Pointer(&m1))
	_, msk2, mode2 := swissStrI64Group(unsafe.Pointer(&m2))
	t.Logf("swiss modes: strStr=%d(mask=%x) strI64=%d(mask=%x) canDirectMapStrPtr=%v multiTable=%v arena=(%v,%v,%v) canZeroAllocGt1024=%v",
		mode1, msk1, mode2, msk2, canDirectMapStringPtr(), swissMultiTableOK,
		swissArenaStrStrOK, swissArenaStrI64OK, swissArenaStrPtrOK, canZeroAllocGt1024)
}

func TestCountAndDecodePackedInt64(t *testing.T) {
	vals := []int64{
		0, 1, 127,
		128, 16383,
		16384, (1 << 21) - 1,
		1 << 21, (1 << 28) - 1,
		1 << 28, (1 << 35) - 1,
		1 << 35, 1735689600123, (1 << 42) - 1,
		1 << 42, (1 << 49) - 1,
		1 << 49, (1 << 56) - 1,
		1 << 56, (1 << 62) - 1, math.MaxInt64,
		-1, -2, -128, -1000000, math.MinInt64,
	}
	// Repeat to exceed multiple 28-word SWAR batches (> 300 elements).
	var all []int64
	for i := 0; i < 20; i++ {
		all = append(all, vals...)
	}

	var vb []byte
	for _, v := range all {
		vb = protowire.AppendVarint(vb, uint64(v))
	}

	if got := countPackedVarints(vb); got != len(all) {
		t.Fatalf("countPackedVarints = %d, want %d", got, len(all))
	}
	dst := make([]int64, len(all))
	if !decodePackedInt64(dst, vb) {
		t.Fatalf("decodePackedInt64 returned false on valid input")
	}
	if !slices.Equal(dst, all) {
		t.Fatalf("decodePackedInt64 mismatch:\ngot  %v\nwant %v", dst[:26], all[:26])
	}

	// Non-canonical 10-byte varint with b9 == 0 (valid per protobuf spec).
	nonCanon := []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00, 0x2a}
	dst2 := make([]int64, countPackedVarints(nonCanon))
	if len(dst2) != 2 || !decodePackedInt64(dst2, nonCanon) || dst2[0] != 0 || dst2[1] != 42 {
		t.Fatalf("non-canonical 10-byte varint failed: dst=%v", dst2)
	}

	// Malformed inputs that must be rejected.
	badCases := [][]byte{
		{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x02},             // overflow (b9=2)
		{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00},       // 11-byte varint
		{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01, 0x05}, // 11-byte varint followed by valid
	}
	for i, bad := range badCases {
		cnt := countPackedVarints(bad)
		d := make([]int64, cnt)
		if decodePackedInt64(d, bad) {
			t.Errorf("badCase %d unexpectedly succeeded: %v", i, d)
		}
	}
}

func TestUTF8FastAllLengthsAndAlignments(t *testing.T) {
	// Exercise every length 0..80 at every misalignment offset 0..7 under -race / -d=checkptr.
	base := make([]byte, 128)
	for i := range base {
		base[i] = byte('a' + (i % 26))
	}
	dstBuf := make([]byte, 128)

	for off := 0; off < 8; off++ {
		for n := 0; n <= 80; n++ {
			src := base[off : off+n]
			dst := dstBuf[off : off+n]
			if !validUTF8Bytes(src) || !validUTF8String(string(src)) {
				t.Fatalf("valid ASCII failed at off=%d n=%d", off, n)
			}
			clear(dst)
			if !copyAndValidateUTF8Bytes(dst, src) || !slices.Equal(dst, src) {
				t.Fatalf("copyAndValidateUTF8Bytes ASCII failed at off=%d n=%d", off, n)
			}
			clear(dst)
			if !copyAndValidateUTF8String(dst, string(src)) || !slices.Equal(dst, src) {
				t.Fatalf("copyAndValidateUTF8String ASCII failed at off=%d n=%d", off, n)
			}

			// Test non-ASCII valid UTF-8 and invalid UTF-8 when n >= 2.
			if n >= 2 {
				validMulti := slices.Clone(src)
				validMulti[n-2] = 0xc3
				validMulti[n-1] = 0xa9 // 'é'
				if !validUTF8Bytes(validMulti) || !copyAndValidateUTF8Bytes(dst, validMulti) || !slices.Equal(dst, validMulti) {
					t.Fatalf("valid multi-byte UTF-8 failed at off=%d n=%d", off, n)
				}
				invalid := slices.Clone(src)
				invalid[n-1] = 0xff
				if validUTF8Bytes(invalid) || copyAndValidateUTF8Bytes(dst, invalid) {
					t.Fatalf("invalid UTF-8 accepted at off=%d n=%d", off, n)
				}
			}
		}
	}
}
