// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package impl

import (
	"encoding/binary"
	"math"
	"math/bits"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/internal/errors"
	"google.golang.org/protobuf/internal/flags"
	"google.golang.org/protobuf/internal/genid"
	"google.golang.org/protobuf/internal/protolazy"
	"google.golang.org/protobuf/internal/strs"
	"google.golang.org/protobuf/reflect/protoreflect"
	piface "google.golang.org/protobuf/runtime/protoiface"
)

type fastOp uint8

const (
	opFallback fastOp = iota
	opBoolNoZero
	opInt32NoZero
	opSint32NoZero
	opUint32NoZero
	opInt64NoZero
	opSint64NoZero
	opUint64NoZero
	opSfixed32NoZero
	opFixed32NoZero
	opFloatNoZero
	opSfixed64NoZero
	opFixed64NoZero
	opDoubleNoZero
	opStringNoZeroUTF8
	opStringNoZero
	opBytesNoZero
	opMessage
	opMessageSlice
	opOpaqueMessageSlice
	opStringSliceUTF8
	opStringSlice
	opMapStringStringUTF8
	opMapStringStringNoUTF8
	opMapStringInt64UTF8
	opMapStringInt64NoUTF8
	opDoublePackedSlice
	opFloatPackedSlice
	opInt64PackedSlice
	opUint64PackedSlice
	opFixed64PackedSlice
	opSfixed64PackedSlice
	opFixed32PackedSlice
	opSfixed32PackedSlice
)

var isLittleEndian = func() bool {
	var x uint16 = 0x0102
	return *(*byte)(unsafe.Pointer(&x)) == 0x02
}()

// stringSlab coalesces many small decoded string allocations into contiguous
// noscan byte chunks (adaptively sized 2 KiB -> 4 KiB -> 8 KiB max), eliminating
// per-string mallocgc calls and keeping worst-case memory retention strictly
// bounded (<= 8 KiB) while never aliasing wire input.
type stringSlab struct {
	buf    []byte
	off    int
	hint   int
	chunks uint8
	seen   bool
}

func (s *stringSlab) allocUTF8String(sb []byte) (string, bool) {
	n := len(sb)
	off := s.off
	if n > 0 && n <= 32 && len(s.buf)-off >= n {
		dst := s.buf[off : off+n]
		if n >= 8 {
			if n <= 16 {
				w0 := binary.LittleEndian.Uint64(sb)
				w1 := binary.LittleEndian.Uint64(sb[n-8:])
				if (w0|w1)&asciiMask64 == 0 {
					binary.LittleEndian.PutUint64(dst, w0)
					binary.LittleEndian.PutUint64(dst[n-8:], w1)
					s.off = off + n
					return unsafe.String(&dst[0], n), true
				}
			} else {
				w0 := binary.LittleEndian.Uint64(sb)
				w1 := binary.LittleEndian.Uint64(sb[8:])
				w2 := binary.LittleEndian.Uint64(sb[n-16:])
				w3 := binary.LittleEndian.Uint64(sb[n-8:])
				if (w0|w1|w2|w3)&asciiMask64 == 0 {
					binary.LittleEndian.PutUint64(dst, w0)
					binary.LittleEndian.PutUint64(dst[8:], w1)
					binary.LittleEndian.PutUint64(dst[n-16:], w2)
					binary.LittleEndian.PutUint64(dst[n-8:], w3)
					s.off = off + n
					return unsafe.String(&dst[0], n), true
				}
			}
		} else if n >= 4 {
			w0 := binary.LittleEndian.Uint32(sb)
			w1 := binary.LittleEndian.Uint32(sb[n-4:])
			if (w0|w1)&asciiMask32 == 0 {
				binary.LittleEndian.PutUint32(dst, w0)
				binary.LittleEndian.PutUint32(dst[n-4:], w1)
				s.off = off + n
				return unsafe.String(&dst[0], n), true
			}
		} else {
			b0 := sb[0]
			acc := b0
			if n >= 2 {
				acc |= sb[1]
				if n == 3 {
					acc |= sb[2]
				}
			}
			if acc < 0x80 {
				dst[0] = b0
				if n >= 2 {
					dst[1] = sb[1]
					if n == 3 {
						dst[2] = sb[2]
					}
				}
				s.off = off + n
				return unsafe.String(&dst[0], n), true
			}
		}
	}
	return s.allocUTF8StringSlow(sb)
}

//go:noinline
func (s *stringSlab) allocUTF8StringSlow(sb []byte) (string, bool) {
	n := len(sb)
	if n == 0 {
		return "", true
	}
	if len(s.buf)-s.off >= n {
		off := s.off
		if !copyAndValidateUTF8Bytes(s.buf[off:], sb) {
			return "", false
		}
		s.off = off + n
		return unsafe.String(&s.buf[off], n), true
	}
	if n > 512 || s.hint < 256 {
		if !validUTF8Bytes(sb) {
			return "", false
		}
		return string(sb), true
	}
	if s.buf == nil && s.hint > 1024 && !s.seen {
		s.seen = true
		if !validUTF8Bytes(sb) {
			return "", false
		}
		return string(sb), true
	}
	var maxCap int
	if s.hint < 16384 {
		maxCap = 1024 << s.chunks // 1 KiB -> 2 KiB -> 4 KiB -> 8 KiB
		if s.chunks < 3 {
			s.chunks++
		}
	} else {
		maxCap = 2048 << s.chunks // 2 KiB -> 4 KiB -> 8 KiB
		if s.chunks < 2 {
			s.chunks++
		}
	}
	capSz := s.hint
	if capSz > maxCap {
		capSz = maxCap
	}
	if capSz < n {
		capSz = n
	}
	buf := make([]byte, capSz)
	if !copyAndValidateUTF8Bytes(buf, sb) {
		return "", false
	}
	s.buf = buf
	s.off = n
	return unsafe.String(&buf[0], n), true
}

func (s *stringSlab) allocString(sb []byte) string {
	n := len(sb)
	if n > 0 && len(s.buf)-s.off >= n {
		off := s.off
		copy(s.buf[off:], sb)
		s.off = off + n
		return unsafe.String(&s.buf[off], n)
	}
	return s.allocStringSlow(sb)
}

//go:noinline
func (s *stringSlab) allocStringSlow(sb []byte) string {
	n := len(sb)
	if n == 0 {
		return ""
	}
	if n > 512 || s.hint < 256 {
		return string(sb)
	}
	if s.buf == nil && s.hint > 1024 && !s.seen {
		s.seen = true
		return string(sb)
	}
	var maxCap int
	if s.hint < 16384 {
		maxCap = 1024 << s.chunks
		if s.chunks < 3 {
			s.chunks++
		}
	} else {
		maxCap = 2048 << s.chunks
		if s.chunks < 2 {
			s.chunks++
		}
	}
	capSz := s.hint
	if capSz > maxCap {
		capSz = maxCap
	}
	if capSz < n {
		capSz = n
	}
	buf := make([]byte, capSz)
	copy(buf, sb)
	s.buf = buf
	s.off = n
	return unsafe.String(&buf[0], n)
}

// slabArrayType returns a lazily-cached reflect.Type for [4<<bucket]T (4, 8, 16, or 32).
// Allocating [N]T via reflect.New avoids reflect.MakeSlice's extra SliceHeader allocation
// and provides exact GC pointer metadata for every struct element.
func (mi *MessageInfo) slabArrayType(bucket int) reflect.Type {
	if p := mi.slabTypes[bucket].Load(); p != nil {
		return *p
	}
	t := reflect.ArrayOf(4<<bucket, mi.elemType)
	mi.slabTypes[bucket].Store(&t)
	return t
}

type structSlabEntry struct {
	mi     *MessageInfo
	base   unsafe.Pointer // always points to element 0 of [cap]T (never past-the-end!)
	idx    int
	cap    int
	bucket int8
}

// decodeArena is a stack-allocated, per-Unmarshal bounded slab allocator.
// Every slab is a normal GC-managed object of strictly bounded size (<= 8 KiB
// for strings and structs, <= 2 KiB for []string, <= 1 KiB for []*T), never
// pooled across Unmarshal calls, and slice slabs use 3-index slicing (cap == len)
// so caller appends never overwrite neighboring slices.
type decodeArena struct {
	str          stringSlab
	aliasStrings bool
	ptrBuf       []pointer
	ptrOff       int
	ptrSeen      bool
	ptrBucket    uint8
	strBuf       []string
	strOff       int
	strSeen      bool
	strBucket    uint8
	nStruct      int
	structs      [8]structSlabEntry
}

func (a *decodeArena) allocStruct(cmi *MessageInfo) pointer {
	if a == nil || cmi.maxSlabBucket < 0 || a.str.hint < 512 || (a.str.hint < 1024 && cmi.elemSize > 96) {
		return pointerOfValue(reflect.New(cmi.elemType))
	}
	for i := 0; i < a.nStruct; i++ {
		e := &a.structs[i]
		if e.mi == cmi {
			if e.idx < e.cap {
				p := unsafe.Add(e.base, uintptr(e.idx)*cmi.elemSize)
				e.idx++
				return pointer{p: p}
			}
			return a.refillStructSlab(e, cmi, 0)
		}
	}
	return a.firstStructAlloc(cmi)
}

//go:noinline
func (a *decodeArena) firstStructAlloc(cmi *MessageInfo) pointer {
	if a.nStruct < len(a.structs) {
		initBucket := int8(0)
		if a.str.hint >= 16384 && cmi.maxSlabBucket >= 1 {
			initBucket = 1 // 8 -> 16 -> 32 for large messages
		}
		a.structs[a.nStruct] = structSlabEntry{
			mi:     cmi,
			bucket: initBucket,
		}
		a.nStruct++
	}
	return pointerOfValue(reflect.New(cmi.elemType))
}

//go:noinline
func (a *decodeArena) refillStructSlab(e *structSlabEntry, cmi *MessageInfo, rem int) pointer {
	// Avoid over-allocating a large tail slab when only 1-2 structs remain in a repeated slice.
	if rem == 1 || (rem > 0 && rem <= 2 && cmi.elemSize >= 128) {
		return pointerOfValue(reflect.New(cmi.elemType))
	}
	b := e.bucket
	if b > cmi.maxSlabBucket {
		b = cmi.maxSlabBucket
	}
	if rem > 0 && rem < (4<<b) {
		b = 0
		for b < cmi.maxSlabBucket && (4<<b) < rem {
			b++
		}
	}
	n := 4 << b
	base := pointerOfValue(reflect.New(cmi.slabArrayType(int(b)))).p
	e.base = base
	e.idx = 1
	e.cap = n
	if (rem == 0 || rem >= n) && e.bucket < cmi.maxSlabBucket {
		e.bucket++
	}
	return pointer{p: base}
}

// getStructSlab returns the structSlabEntry for cmi so repeated-message loops can
// bump-allocate inline without per-element linear scans or function calls.
// Returns nil on the very first 1-element occurrence (recording cmi for subsequent calls)
// or if the inline table is full.
func (a *decodeArena) getStructSlab(cmi *MessageInfo, count int) *structSlabEntry {
	if (a.str.hint < 512 && count <= 2) || (count == 2 && cmi.elemSize > 96 && a.str.hint < 4096) {
		return nil
	}
	var target int8
	if count >= 4 {
		for b := int8(1); b <= cmi.maxSlabBucket; b++ {
			if (4 << b) <= count {
				target = b
			}
		}
	}
	for i := 0; i < a.nStruct; i++ {
		e := &a.structs[i]
		if e.mi == cmi {
			if e.bucket < target {
				e.bucket = target
			}
			return e
		}
	}
	if a.nStruct >= len(a.structs) {
		return nil
	}
	idx := a.nStruct
	a.nStruct++
	if count <= 1 {
		initBucket := int8(0)
		if a.str.hint >= 16384 && cmi.maxSlabBucket >= 1 {
			initBucket = 1
		}
		a.structs[idx] = structSlabEntry{mi: cmi, bucket: initBucket}
		return nil // allocate single element on first occurrence
	}
	a.structs[idx] = structSlabEntry{mi: cmi, bucket: target}
	return &a.structs[idx]
}

func (a *decodeArena) allocPtrSlice(n int) []pointer {
	if a == nil || n > 16 || a.str.hint < 512 {
		return make([]pointer, 0, n)
	}
	if !a.ptrSeen {
		a.ptrSeen = true
		return make([]pointer, 0, n)
	}
	if len(a.ptrBuf)-a.ptrOff < n {
		sz := 64
		if a.str.hint < 8192 {
			sz = 16 << a.ptrBucket // 16 -> 32 -> 64 (128 B -> 256 B -> 512 B)
			if a.ptrBucket < 2 {
				a.ptrBucket++
			}
		}
		a.ptrBuf = make([]pointer, sz)
		a.ptrOff = 0
	}
	off := a.ptrOff
	a.ptrOff = off + n
	return a.ptrBuf[off : off : off+n]
}

func (a *decodeArena) allocStrSlice(n int) []string {
	if a == nil || n > 16 || a.str.hint < 512 {
		return make([]string, 0, n)
	}
	if !a.strSeen {
		a.strSeen = true
		return make([]string, 0, n)
	}
	if len(a.strBuf)-a.strOff < n {
		sz := 64
		if a.str.hint < 8192 {
			sz = 16 << a.strBucket // 16 -> 32 -> 64 (256 B -> 512 B -> 1 KiB)
			if a.strBucket < 2 {
				a.strBucket++
			}
		}
		a.strBuf = make([]string, sz)
		a.strOff = 0
	}
	off := a.strOff
	a.strOff = off + n
	return a.strBuf[off : off : off+n]
}

// countPackedVarints counts bytes with MSB==0 in vb using 4x8-byte unrolled SWAR batching.
// Each outer batch sums at most 7*4 = 28 words (max 28*8 = 224 <= 255) so no byte lane overflows.
func countPackedVarints(vb []byte) int {
	cnt := 0
	for len(vb) >= 32 {
		var acc uint64
		for k := 0; k < 7 && len(vb) >= 32; k++ {
			w0 := binary.LittleEndian.Uint64(vb)
			w1 := binary.LittleEndian.Uint64(vb[8:])
			w2 := binary.LittleEndian.Uint64(vb[16:])
			w3 := binary.LittleEndian.Uint64(vb[24:])
			acc += ((^w0 >> 7) & 0x0101010101010101) +
				((^w1 >> 7) & 0x0101010101010101) +
				((^w2 >> 7) & 0x0101010101010101) +
				((^w3 >> 7) & 0x0101010101010101)
			vb = vb[32:]
		}
		cnt += int((acc * 0x0101010101010101) >> 56)
	}
	var acc uint64
	for len(vb) >= 8 {
		w := binary.LittleEndian.Uint64(vb)
		acc += (^w >> 7) & 0x0101010101010101
		vb = vb[8:]
	}
	if acc != 0 {
		cnt += int((acc * 0x0101010101010101) >> 56)
	}
	for _, c := range vb {
		if c < 0x80 {
			cnt++
		}
	}
	return cnt
}

// decodePackedInt64 decodes packed varint int64 values into dst (len(dst) == countPackedVarints(vb)).
// Pure leaf function (zero nested calls -> zero stack spills in the hot loop).
// Caller must verify len(vb) > 0 && vb[len(vb)-1] < 0x80 before calling.
func decodePackedInt64(dst []int64, vb []byte) bool {
	for idx := range dst {
		if len(vb) >= 10 {
			w := binary.LittleEndian.Uint64(vb)
			if w&0x80 == 0 {
				dst[idx] = int64(w & 0x7f)
				vb = vb[1:]
				continue
			}
			m := ^w & 0x8080808080808080
			if m != 0 {
				lowMask := m ^ (m - 1)
				x := w & lowMask
				x = (x & 0x007f007f007f007f) | ((x & 0x7f007f007f007f00) >> 1)
				x = (x & 0x00003fff00003fff) | ((x & 0x3fff00003fff0000) >> 2)
				x = (x & 0x000000000fffffff) | ((x & 0x0fffffff00000000) >> 4)
				dst[idx] = int64(x)
				step := (bits.TrailingZeros64(m) >> 3) + 1
				vb = vb[step:]
				continue
			}
			// 9- or 10-byte varint (all 8 bytes in w have MSB==1).
			x := (w & 0x007f007f007f007f) | ((w & 0x7f007f007f007f00) >> 1)
			x = (x & 0x00003fff00003fff) | ((x & 0x3fff00003fff0000) >> 2)
			x = (x & 0x000000000fffffff) | ((x & 0x0fffffff00000000) >> 4)
			b8 := vb[8]
			if b8 < 0x80 {
				dst[idx] = int64(x | uint64(b8)<<56)
				vb = vb[9:]
				continue
			}
			b9 := vb[9]
			if b9 > 1 {
				return false
			}
			dst[idx] = int64(x | uint64(b8&0x7f)<<56 | uint64(b9)<<63)
			vb = vb[10:]
			continue
		}
		if len(vb) == 0 {
			return false
		}
		if vb[0] < 0x80 {
			dst[idx] = int64(vb[0])
			vb = vb[1:]
			continue
		}
		var v uint64
		var shift uint
		found := false
		for k := 0; k < len(vb); k++ {
			c := vb[k]
			if shift >= 64 || (shift == 63 && c > 1) {
				return false
			}
			v |= uint64(c&0x7f) << shift
			if c < 0x80 {
				dst[idx] = int64(v)
				vb = vb[k+1:]
				found = true
				break
			}
			shift += 7
		}
		if !found {
			return false
		}
	}
	return len(vb) == 0
}

// countConsecutiveLenDelim counts how many consecutive length-delimited fields
// with the same 1-byte tagByte start at b (where the first tagByte was already consumed).
func countConsecutiveLenDelim(b []byte, tagByte byte) int {
	count := 1
	i := uint(0)
	blen := uint(len(b))
	for i < blen {
		var l uint64
		c := b[i]
		if c < 0x80 {
			l = uint64(c)
			i++
		} else {
			var n int
			l, n = protowire.ConsumeVarint(b[i:])
			if n < 0 {
				return count
			}
			i += uint(n)
		}
		if l > uint64(blen-i) {
			return count
		}
		i += uint(l)
		if i >= blen || b[i] != tagByte {
			return count
		}
		i++
		count++
	}
	return count
}

const (
	fastFlagHasInitCheck uint8 = 1 << 0
	fastFlagIsPointer    uint8 = 1 << 1
	fastFlagHasPresence  uint8 = 1 << 2
	fastFlagIsLazy       uint8 = 1 << 3
)

// fastField is a compact 32-byte field descriptor packed contiguously in memory
// (2 fields per 64-byte cache line) so the table-driven VM loop avoids pointer
// chasing and indirect function calls for common field types while keeping a
// single tiny L1i-resident interpreter loop shared across all message types.
type fastField struct {
	offset  uint32          // byte offset into message struct
	wiretag uint32          // pre-encoded varint tag (max proto field number fits in uint32)
	tagsize uint8           // varint byte length of wiretag
	op      fastOp          // inline VM opcode
	flags   uint8           // fastFlag* bits
	_       uint8           // padding
	mi      *MessageInfo    // child MessageInfo (for opMessage / opMessageSlice)
	cf      *coderFieldInfo // fallback coderFieldInfo
}

var errSizeMismatch = errors.New("size mismatch")
var errFallbackTwoPass = errors.New("fallback two pass")

func classifyFastOp(fd protoreflect.FieldDescriptor, ft reflect.Type, childMI *MessageInfo) fastOp {
	if ft == nil {
		return opFallback
	}
	if fd.ContainingOneof() != nil && !fd.ContainingOneof().IsSynthetic() {
		return opFallback
	}
	switch {
	case fd.IsMap():
		if ft == typeMapStringString && fd.MapKey().Kind() == protoreflect.StringKind && fd.MapValue().Kind() == protoreflect.StringKind {
			keyUTF8 := strs.EnforceUTF8(fd.MapKey())
			valUTF8 := strs.EnforceUTF8(fd.MapValue())
			if keyUTF8 && valUTF8 {
				return opMapStringStringUTF8
			}
			if !keyUTF8 && !valUTF8 {
				return opMapStringStringNoUTF8
			}
		}
		if ft == typeMapStringInt64 && fd.MapKey().Kind() == protoreflect.StringKind && fd.MapValue().Kind() == protoreflect.Int64Kind {
			if strs.EnforceUTF8(fd.MapKey()) {
				return opMapStringInt64UTF8
			}
			return opMapStringInt64NoUTF8
		}
		return opFallback
	case fd.Cardinality() == protoreflect.Repeated:
		if ft.Kind() == reflect.Ptr && ft.Elem().Kind() == reflect.Slice && fd.Kind() == protoreflect.MessageKind && childMI != nil {
			return opOpaqueMessageSlice
		}
		if ft.Kind() != reflect.Slice {
			return opFallback
		}
		et := ft.Elem()
		switch fd.Kind() {
		case protoreflect.MessageKind:
			if childMI != nil {
				return opMessageSlice
			}
		case protoreflect.StringKind:
			if et.Kind() == reflect.String {
				if strs.EnforceUTF8(fd) {
					return opStringSliceUTF8
				}
				return opStringSlice
			}
		case protoreflect.DoubleKind:
			if fd.IsPacked() && et.Kind() == reflect.Float64 {
				return opDoublePackedSlice
			}
		case protoreflect.FloatKind:
			if fd.IsPacked() && et.Kind() == reflect.Float32 {
				return opFloatPackedSlice
			}
		case protoreflect.Int64Kind:
			if fd.IsPacked() && et.Kind() == reflect.Int64 {
				return opInt64PackedSlice
			}
		case protoreflect.Uint64Kind:
			if fd.IsPacked() && et.Kind() == reflect.Uint64 {
				return opUint64PackedSlice
			}
		case protoreflect.Fixed64Kind:
			if fd.IsPacked() && et.Kind() == reflect.Uint64 {
				return opFixed64PackedSlice
			}
		case protoreflect.Sfixed64Kind:
			if fd.IsPacked() && et.Kind() == reflect.Int64 {
				return opSfixed64PackedSlice
			}
		case protoreflect.Fixed32Kind:
			if fd.IsPacked() && et.Kind() == reflect.Uint32 {
				return opFixed32PackedSlice
			}
		case protoreflect.Sfixed32Kind:
			if fd.IsPacked() && et.Kind() == reflect.Int32 {
				return opSfixed32PackedSlice
			}
		}
		return opFallback
	case fd.Kind() == protoreflect.MessageKind:
		if childMI != nil {
			return opMessage
		}
		return opFallback
	case !fd.HasPresence() && fd.ContainingOneof() == nil:
		switch fd.Kind() {
		case protoreflect.BoolKind:
			if ft.Kind() == reflect.Bool {
				return opBoolNoZero
			}
		case protoreflect.EnumKind, protoreflect.Int32Kind:
			if ft.Kind() == reflect.Int32 {
				return opInt32NoZero
			}
		case protoreflect.Sint32Kind:
			if ft.Kind() == reflect.Int32 {
				return opSint32NoZero
			}
		case protoreflect.Uint32Kind:
			if ft.Kind() == reflect.Uint32 {
				return opUint32NoZero
			}
		case protoreflect.Int64Kind:
			if ft.Kind() == reflect.Int64 {
				return opInt64NoZero
			}
		case protoreflect.Sint64Kind:
			if ft.Kind() == reflect.Int64 {
				return opSint64NoZero
			}
		case protoreflect.Uint64Kind:
			if ft.Kind() == reflect.Uint64 {
				return opUint64NoZero
			}
		case protoreflect.Sfixed32Kind:
			if ft.Kind() == reflect.Int32 {
				return opSfixed32NoZero
			}
		case protoreflect.Fixed32Kind:
			if ft.Kind() == reflect.Uint32 {
				return opFixed32NoZero
			}
		case protoreflect.FloatKind:
			if ft.Kind() == reflect.Float32 {
				return opFloatNoZero
			}
		case protoreflect.Sfixed64Kind:
			if ft.Kind() == reflect.Int64 {
				return opSfixed64NoZero
			}
		case protoreflect.Fixed64Kind:
			if ft.Kind() == reflect.Uint64 {
				return opFixed64NoZero
			}
		case protoreflect.DoubleKind:
			if ft.Kind() == reflect.Float64 {
				return opDoubleNoZero
			}
		case protoreflect.StringKind:
			if ft.Kind() == reflect.String {
				if strs.EnforceUTF8(fd) {
					return opStringNoZeroUTF8
				}
				return opStringNoZero
			}
		case protoreflect.BytesKind:
			if ft.Kind() == reflect.Slice && ft.Elem().Kind() == reflect.Uint8 {
				return opBytesNoZero
			}
		}
	}
	return opFallback
}

func (mi *MessageInfo) initFastTables() {
	mi.maxSlabBucket = -1
	if mi.GoReflectType != nil && mi.GoReflectType.Kind() == reflect.Ptr {
		mi.elemType = mi.GoReflectType.Elem()
		mi.elemSliceType = reflect.SliceOf(mi.elemType)
		mi.elemSize = mi.elemType.Size()
		if mi.elemSize > 0 {
			for b := int8(0); b < 4; b++ {
				if uintptr(4<<b)*mi.elemSize <= 8192 {
					mi.maxSlabBucket = b
				}
			}
		}
	}
	if mi.isMessageSet {
		return
	}
	hasPresOrLazy := mi.presenceOffset.IsValid() || mi.lazyOffset.IsValid()
	fields := mi.Desc.Fields()
	n := len(mi.orderedCoderFields)
	mi.fastFields = make([]fastField, n)
	strFieldScore := 0
	hasChildMsgs := false
	for i, cf := range mi.orderedCoderFields {
		fd := fields.ByNumber(cf.num)
		var op fastOp
		if fd != nil {
			op = classifyFastOp(fd, cf.ft, cf.mi)
		}
		if cf.funcs.marshal == nil || cf.funcs.size == nil || cf.funcs.unmarshal == nil {
			op = opFallback
		}
		switch op {
		case opStringNoZeroUTF8, opStringNoZero:
			strFieldScore++
		case opStringSliceUTF8, opStringSlice, opMapStringStringUTF8, opMapStringStringNoUTF8, opMapStringInt64UTF8, opMapStringInt64NoUTF8:
			strFieldScore += 2
		case opMessage, opMessageSlice, opOpaqueMessageSlice:
			strFieldScore += 2
			hasChildMsgs = true
		}
		var fl uint8
		if cf.funcs.isInit != nil {
			fl |= fastFlagHasInitCheck
		}
		if cf.isPointer {
			fl |= fastFlagIsPointer
		}
		if cf.presenceIndex != noPresence {
			fl |= fastFlagHasPresence
		}
		if cf.isLazy {
			fl |= fastFlagIsLazy
		}
		mi.fastFields[i] = fastField{
			offset:  uint32(cf.offset),
			wiretag: uint32(cf.wiretag),
			tagsize: uint8(cf.tagsize),
			op:      op,
			flags:   fl,
			mi:      cf.mi,
			cf:      cf,
		}
	}
	mi.canFastVM = !hasPresOrLazy
	mi.canFastBackward = !mi.extensionOffset.IsValid() && mi.sizecacheOffset.IsValid()
	mi.hasMultiStrings = strFieldScore >= 2
	mi.hasChildMessages = hasChildMsgs
	if !mi.needsInitCheck {
		mi.methods.Flags |= flags.SupportNoInitCheck
	}
	if mi.canFastBackward {
		mi.methods.Flags |= flags.SupportMarshalOnePass
	}
	if mi.elemType != nil &&
		mi.elemType.Kind() == reflect.Struct &&
		mi.elemType.NumField() > 0 &&
		mi.elemType.Field(0).Offset == 0 &&
		mi.elemType.Field(0).Type == reflect.TypeFor[MessageState]() &&
		mi.elemSize >= unsafe.Sizeof(MessageState{}) {
		mi.methods.Flags |= flags.SupportUnmarshalReset
	}

	// Build contiguous dense lookup table for Unmarshal.
	mi.denseFast = make([]fastField, len(mi.denseCoderFields))
	for i := range mi.fastFields {
		f := &mi.fastFields[i]
		num := int(f.cf.num)
		if num < len(mi.denseFast) {
			mi.denseFast[num] = *f
		}
	}
}

// sizeVarintFast computes varint encoded length in 2 instructions (CLZ + multiply/shift).
func sizeVarintFast(x uint64) int {
	return int(9*uint32(bits.Len64(x))+64) / 64
}

func (mi *MessageInfo) sizePointerFast(p pointer, opts marshalOptions) (size int) {
	if mi.extensionOffset.IsValid() {
		e := p.Apply(mi.extensionOffset).Extensions()
		size += mi.sizeExtensions(e, opts)
	}
	base := p.p
	ff := mi.fastFields
	var pres presence
	var presElem, presWord uint32
	var lazy **protolazy.XXX_lazyUnmarshalInfo
	if mi.presenceOffset.IsValid() {
		pres = p.Apply(mi.presenceOffset).PresenceInfo()
		presWord = pres.LoadPresenceCache()
		if mi.lazyOffset.IsValid() {
			lazy = p.Apply(mi.lazyOffset).LazyInfoPtr()
		}
	}
	for i := range ff {
		f := &ff[i]
		fp := unsafe.Add(base, uintptr(f.offset))
		if f.flags&fastFlagHasPresence != 0 {
			if !pres.PresentInCache(f.cf.presenceIndex, &presElem, &presWord) {
				continue
			}
			if f.flags&fastFlagIsLazy != 0 && lazy != nil && *lazy != nil && (pointer{p: fp}).AtomicGetPointer().IsNil() {
				if lazyFields(opts) {
					size += (*lazy).SizeField(uint32(f.cf.num))
					continue
				}
				mi.lazyUnmarshal(p, f.cf.num)
			}
		}
		switch f.op {
		case opStringNoZeroUTF8, opStringNoZero:
			v := *(*string)(fp)
			if lv := len(v); lv > 0 {
				if lv < 0x80 {
					size += int(f.tagsize) + 1 + lv
				} else {
					size += int(f.tagsize) + sizeVarintFast(uint64(lv)) + lv
				}
			}
		case opInt64NoZero:
			v := *(*int64)(fp)
			if v != 0 {
				size += int(f.tagsize) + sizeVarintFast(uint64(v))
			}
		case opUint64NoZero:
			v := *(*uint64)(fp)
			if v != 0 {
				size += int(f.tagsize) + sizeVarintFast(v)
			}
		case opInt32NoZero:
			v := *(*int32)(fp)
			if v != 0 {
				size += int(f.tagsize) + sizeVarintFast(uint64(v))
			}
		case opUint32NoZero:
			v := *(*uint32)(fp)
			if v != 0 {
				size += int(f.tagsize) + sizeVarintFast(uint64(v))
			}
		case opBoolNoZero:
			if *(*bool)(fp) {
				size += int(f.tagsize) + 1
			}
		case opDoubleNoZero, opFixed64NoZero, opSfixed64NoZero:
			if *(*uint64)(fp) != 0 {
				size += int(f.tagsize) + 8
			}
		case opFloatNoZero, opFixed32NoZero, opSfixed32NoZero:
			if *(*uint32)(fp) != 0 {
				size += int(f.tagsize) + 4
			}
		case opSint32NoZero:
			v := *(*int32)(fp)
			if v != 0 {
				size += int(f.tagsize) + sizeVarintFast(protowire.EncodeZigZag(int64(v)))
			}
		case opSint64NoZero:
			v := *(*int64)(fp)
			if v != 0 {
				size += int(f.tagsize) + sizeVarintFast(protowire.EncodeZigZag(v))
			}
		case opBytesNoZero:
			v := *(*[]byte)(fp)
			if len(v) > 0 {
				size += int(f.tagsize) + sizeVarintFast(uint64(len(v))) + len(v)
			}
		case opMessage:
			var cp unsafe.Pointer
			if f.flags&fastFlagIsLazy != 0 {
				cp = pointer{p: fp}.AtomicGetPointer().p
			} else {
				cp = *(*unsafe.Pointer)(fp)
			}
			if cp != nil {
				cs := f.mi.sizePointer(pointer{p: cp}, opts)
				size += int(f.tagsize) + sizeVarintFast(uint64(cs)) + cs
			} else if f.flags&fastFlagHasPresence != 0 {
				size += int(f.tagsize) + 1
			}
		case opMessageSlice, opOpaqueMessageSlice:
			var s []pointer
			if f.op == opOpaqueMessageSlice {
				var sp unsafe.Pointer
				if f.flags&fastFlagIsLazy != 0 {
					sp = pointer{p: fp}.AtomicGetPointer().p
				} else {
					sp = *(*unsafe.Pointer)(fp)
				}
				if sp == nil {
					continue
				}
				s = *(*[]pointer)(sp)
			} else {
				s = *(*[]pointer)(fp)
			}
			ts := int(f.tagsize)
			cmi := f.mi
			for _, v := range s {
				cs := cmi.sizePointer(v, opts)
				size += ts + sizeVarintFast(uint64(cs)) + cs
			}
		case opStringSliceUTF8, opStringSlice:
			s := *(*[]string)(fp)
			ts := int(f.tagsize)
			for _, v := range s {
				if lv := len(v); lv < 0x80 {
					size += ts + 1 + lv
				} else {
					size += ts + sizeVarintFast(uint64(lv)) + lv
				}
			}
		case opMapStringStringUTF8, opMapStringStringNoUTF8:
			m := *(*map[string]string)(fp)
			if len(m) > 0 {
				ts := int(f.tagsize)
				ts5 := ts + 5
				for k, v := range m {
					lk, lv := len(k), len(v)
					if lk+lv < 124 {
						size += ts5 + lk + lv
					} else {
						es := 1 + sizeVarintFast(uint64(lk)) + lk + 1 + sizeVarintFast(uint64(lv)) + lv
						size += ts + sizeVarintFast(uint64(es)) + es
					}
				}
			}
		case opMapStringInt64UTF8, opMapStringInt64NoUTF8:
			m := *(*map[string]int64)(fp)
			if len(m) > 0 {
				ts := int(f.tagsize)
				for k, v := range m {
					es := 1 + sizeVarintFast(uint64(len(k))) + len(k) + 1 + sizeVarintFast(uint64(v))
					size += ts + sizeVarintFast(uint64(es)) + es
				}
			}
		case opDoublePackedSlice, opFixed64PackedSlice, opSfixed64PackedSlice:
			s := *(*[]uint64)(fp)
			if len(s) > 0 {
				nb := len(s) * 8
				size += int(f.tagsize) + sizeVarintFast(uint64(nb)) + nb
			}
		case opFloatPackedSlice, opFixed32PackedSlice, opSfixed32PackedSlice:
			s := *(*[]uint32)(fp)
			if len(s) > 0 {
				nb := len(s) * 4
				size += int(f.tagsize) + sizeVarintFast(uint64(nb)) + nb
			}
		case opInt64PackedSlice, opUint64PackedSlice:
			s := *(*[]int64)(fp)
			if len(s) > 0 {
				nb := 0
				for _, v := range s {
					nb += sizeVarintFast(uint64(v))
				}
				size += int(f.tagsize) + sizeVarintFast(uint64(nb)) + nb
			}
		default:
			cf := f.cf
			if cf.funcs.size == nil {
				continue
			}
			fptr := pointer{p: fp}
			if f.flags&fastFlagIsPointer != 0 && f.flags&fastFlagIsLazy == 0 && fptr.Elem().IsNil() {
				continue
			}
			size += cf.funcs.size(fptr, cf, opts)
		}
	}
	if mi.unknownOffset.IsValid() {
		if u := mi.getUnknownBytes(p); u != nil {
			size += len(*u)
		}
	}
	if mi.sizecacheOffset.IsValid() {
		var want int32
		if size <= (math.MaxInt32 - 1) {
			want = int32(size + 1)
		}
		scPtr := p.Apply(mi.sizecacheOffset).Int32()
		// Avoid atomic store (MESI Exclusive invalidation) when cached size is unchanged.
		if atomic.LoadInt32(scPtr) != want {
			atomic.StoreInt32(scPtr, want)
		}
	}
	return size
}

// putVarintBackwardSlow encodes multi-byte (>= 128) varints backwards into buf ending at pos.
func putVarintBackwardSlow(buf []byte, pos int, v uint64) int {
	n := sizeVarintFast(v)
	if pos < n {
		return -1
	}
	pos -= n
	base := unsafe.Add(unsafe.Pointer(unsafe.SliceData(buf)), pos)
	i := uintptr(0)
	for v >= 0x80 {
		*(*byte)(unsafe.Add(base, i)) = byte(v) | 0x80
		v >>= 7
		i++
	}
	*(*byte)(unsafe.Add(base, i)) = byte(v)
	return pos
}

const (
	marshalPoolInitCap = 4096
	marshalPoolMaxCap  = 256 * 1024
)

var marshalBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, marshalPoolInitCap)
		return &b
	},
}

// marshalOnePassInto marshals backwards directly into a caller-provided empty
// buffer (len(dst)==0, cap(dst)>0) in a single pass with zero allocations.
func (mi *MessageInfo) marshalOnePassInto(dst []byte, p pointer, opts marshalOptions) ([]byte, error) {
	full := dst[:cap(dst)]
	pos, err := mi.marshalBackward(full, len(full), p, opts)
	if err == nil {
		n := len(full) - pos
		if n == 0 {
			return dst[:0], nil
		}
		if pos > 0 {
			copy(full[:n], full[pos:])
		}
		return full[:n], nil
	}
	if err != errSizeMismatch && err != errFallbackTwoPass {
		return dst[:0], err
	}
	totalSize := mi.sizePointerFast(p, opts)
	if totalSize == 0 {
		return dst[:0], nil
	}
	if err == errSizeMismatch {
		out := make([]byte, totalSize)
		pos, berr := mi.marshalBackward(out, totalSize, p, opts)
		if berr == nil && pos == 0 {
			return out, nil
		}
		if berr != nil && berr != errSizeMismatch && berr != errFallbackTwoPass {
			return dst[:0], berr
		}
	}
	out := make([]byte, 0, totalSize)
	opts.flags |= piface.MarshalUseCachedSize
	return mi.marshalAppendPointer(out, p, opts)
}

// marshalOnePass performs single-pass backward marshaling into a per-P pooled
// scratch buffer (zero stack memclr, zero Size() pass, zero second map iteration,
// and runtime.makeslicecopy allocates the exact output without zeroing).
func (mi *MessageInfo) marshalOnePass(p pointer, opts marshalOptions) ([]byte, error) {
	bp := marshalBufPool.Get().(*[]byte)
	buf := *bp
	pos, err := mi.marshalBackward(buf, len(buf), p, opts)
	if err == nil {
		src := buf[pos:]
		if len(src) == 0 {
			marshalBufPool.Put(bp)
			return nil, nil
		}
		// Syntactic len(src) triggers Go's runtime.makeslicecopy (allocates without zeroing).
		out := make([]byte, len(src))
		copy(out, src)
		marshalBufPool.Put(bp)
		return out, nil
	}
	if err != errSizeMismatch && err != errFallbackTwoPass {
		marshalBufPool.Put(bp)
		return nil, err
	}
	// Scratch buffer too small (or non-fast child): compute exact size once.
	totalSize := mi.sizePointerFast(p, opts)
	if totalSize == 0 {
		marshalBufPool.Put(bp)
		return nil, nil
	}
	if err == errSizeMismatch {
		// Grow the pooled buffer up to marshalPoolMaxCap so subsequent large
		// messages on this P also execute in a single pass.
		if totalSize <= marshalPoolMaxCap {
			grown := make([]byte, max(totalSize, len(buf)*2))
			*bp = grown
			pos, berr := mi.marshalBackward(grown, len(grown), p, opts)
			if berr == nil {
				src := grown[pos:]
				out := make([]byte, len(src))
				copy(out, src)
				marshalBufPool.Put(bp)
				return out, nil
			}
			marshalBufPool.Put(bp)
			if berr != errSizeMismatch && berr != errFallbackTwoPass {
				return nil, berr
			}
		} else {
			marshalBufPool.Put(bp)
			out := make([]byte, totalSize)
			pos, berr := mi.marshalBackward(out, totalSize, p, opts)
			if berr == nil && pos == 0 {
				return out, nil
			}
			if berr != nil && berr != errSizeMismatch && berr != errFallbackTwoPass {
				return nil, berr
			}
		}
	} else {
		marshalBufPool.Put(bp)
	}
	out := make([]byte, 0, totalSize)
	opts.flags |= piface.MarshalUseCachedSize
	return mi.marshalAppendPointer(out, p, opts)
}

// marshalBackward fills buf[..pos] backwards from the end of buf.
// Because every length-delimited submessage and map entry is written before its
// length prefix, it never needs to re-read sizecache or recompute nested sizes,
// and never executes append/growslice capacity checks.
func (mi *MessageInfo) marshalBackward(buf []byte, pos int, p pointer, opts marshalOptions) (int, error) {
	if p.IsNil() {
		return pos, nil
	}
	if mi.unknownOffset.IsValid() {
		if u := mi.getUnknownBytes(p); u != nil && len(*u) > 0 {
			ul := len(*u)
			if pos < ul {
				return 0, errSizeMismatch
			}
			pos -= ul
			copy(buf[pos:], *u)
		}
	}

	base := p.p
	ff := mi.fastFields
	var pres presence
	var presElem, presWord uint32
	var lazy **protolazy.XXX_lazyUnmarshalInfo
	if mi.presenceOffset.IsValid() {
		pres = p.Apply(mi.presenceOffset).PresenceInfo()
		presWord = pres.LoadPresenceCache()
		if mi.lazyOffset.IsValid() {
			lazy = p.Apply(mi.lazyOffset).LazyInfoPtr()
		}
	}
	var err error
	for i := len(ff) - 1; i >= 0; i-- {
		f := &ff[i]
		fp := unsafe.Add(base, uintptr(f.offset))
		if f.flags&fastFlagHasPresence != 0 {
			if !pres.PresentInCache(f.cf.presenceIndex, &presElem, &presWord) {
				continue
			}
			if f.flags&fastFlagIsLazy != 0 && lazy != nil && *lazy != nil && (pointer{p: fp}).AtomicGetPointer().IsNil() {
				if lazyFields(opts) {
					li := *lazy
					start, end, found, _, multi := li.FindFieldInProto(uint32(f.cf.num))
					if multi != nil {
						for k := len(multi) - 1; k >= 0; k-- {
							seg := li.Protobuf[multi[k].Start:multi[k].End]
							if pos < len(seg) {
								return 0, errSizeMismatch
							}
							pos -= len(seg)
							copy(buf[pos:], seg)
						}
						continue
					}
					if found {
						seg := li.Protobuf[start:end]
						if pos < len(seg) {
							return 0, errSizeMismatch
						}
						pos -= len(seg)
						copy(buf[pos:], seg)
					}
					continue
				}
				mi.lazyUnmarshal(p, f.cf.num)
			}
		}
		switch f.op {
		case opStringNoZeroUTF8:
			v := *(*string)(fp)
			lv := len(v)
			if lv == 0 {
				continue
			}
			if pos < lv {
				return 0, errSizeMismatch
			}
			pos -= lv
			if !copyAndValidateUTF8String(buf[pos:], v) {
				return 0, errInvalidUTF8{}
			}
			if lv < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(lv)
			} else if pos = putVarintBackwardSlow(buf, pos, uint64(lv)); pos < 0 {
				return 0, errSizeMismatch
			}
		case opStringNoZero:
			v := *(*string)(fp)
			lv := len(v)
			if lv == 0 {
				continue
			}
			if pos < lv {
				return 0, errSizeMismatch
			}
			pos -= lv
			copy(buf[pos:], v)
			if lv < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(lv)
			} else if pos = putVarintBackwardSlow(buf, pos, uint64(lv)); pos < 0 {
				return 0, errSizeMismatch
			}
		case opInt64NoZero, opUint64NoZero:
			v := *(*uint64)(fp)
			if v == 0 {
				continue
			}
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opInt32NoZero:
			v := uint64(*(*int32)(fp))
			if v == 0 {
				continue
			}
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opUint32NoZero:
			v := uint64(*(*uint32)(fp))
			if v == 0 {
				continue
			}
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opBoolNoZero:
			if !*(*bool)(fp) {
				continue
			}
			if pos < 1 {
				return 0, errSizeMismatch
			}
			pos--
			buf[pos] = 1
		case opDoubleNoZero, opFixed64NoZero, opSfixed64NoZero:
			v := *(*uint64)(fp)
			if v == 0 {
				continue
			}
			if pos < 8 {
				return 0, errSizeMismatch
			}
			pos -= 8
			binary.LittleEndian.PutUint64(buf[pos:], v)
		case opFloatNoZero, opFixed32NoZero, opSfixed32NoZero:
			v := *(*uint32)(fp)
			if v == 0 {
				continue
			}
			if pos < 4 {
				return 0, errSizeMismatch
			}
			pos -= 4
			binary.LittleEndian.PutUint32(buf[pos:], v)
		case opSint32NoZero:
			sv := *(*int32)(fp)
			if sv == 0 {
				continue
			}
			v := protowire.EncodeZigZag(int64(sv))
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opSint64NoZero:
			sv := *(*int64)(fp)
			if sv == 0 {
				continue
			}
			v := protowire.EncodeZigZag(sv)
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opBytesNoZero:
			v := *(*[]byte)(fp)
			lv := len(v)
			if lv == 0 {
				continue
			}
			if pos < lv {
				return 0, errSizeMismatch
			}
			pos -= lv
			copy(buf[pos:], v)
			if lv < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(lv)
			} else if pos = putVarintBackwardSlow(buf, pos, uint64(lv)); pos < 0 {
				return 0, errSizeMismatch
			}
		case opMessage:
			var cp unsafe.Pointer
			if f.flags&fastFlagIsLazy != 0 {
				cp = pointer{p: fp}.AtomicGetPointer().p
			} else {
				cp = *(*unsafe.Pointer)(fp)
			}
			if cp == nil {
				if f.flags&fastFlagHasPresence != 0 {
					if pos < 1 {
						return 0, errSizeMismatch
					}
					pos--
					buf[pos] = 0
					break // emit tag at loop tail
				}
				continue
			}
			cmi := f.mi
			cmi.init()
			end := pos
			if cmi.canFastBackward {
				pos, err = cmi.marshalBackward(buf, pos, pointer{p: cp}, opts)
				if err != nil {
					return 0, err
				}
			} else {
				cs := cmi.sizePointer(pointer{p: cp}, opts)
				if cs > 0 {
					if pos < cs {
						return 0, errSizeMismatch
					}
					pos -= cs
					mopts := opts
					mopts.flags |= piface.MarshalUseCachedSize
					res, merr := cmi.marshalAppendPointer(buf[pos:pos:pos+cs], pointer{p: cp}, mopts)
					if merr != nil {
						return 0, merr
					}
					if len(res) != cs {
						return 0, errFallbackTwoPass
					}
					if unsafe.SliceData(res) != &buf[pos] {
						copy(buf[pos:pos+cs], res)
					}
				}
			}
			ml := end - pos
			if ml < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(ml)
			} else if pos = putVarintBackwardSlow(buf, pos, uint64(ml)); pos < 0 {
				return 0, errSizeMismatch
			}
		case opMessageSlice, opOpaqueMessageSlice:
			var s []pointer
			if f.op == opOpaqueMessageSlice {
				var sp unsafe.Pointer
				if f.flags&fastFlagIsLazy != 0 {
					sp = pointer{p: fp}.AtomicGetPointer().p
				} else {
					sp = *(*unsafe.Pointer)(fp)
				}
				if sp == nil {
					continue
				}
				s = *(*[]pointer)(sp)
			} else {
				s = *(*[]pointer)(fp)
			}
			if len(s) == 0 {
				continue
			}
			// Fast bailout when slice clearly exceeds remaining scratch buffer.
			if len(s)*2 > pos {
				return 0, errSizeMismatch
			}
			cmi := f.mi
			cmi.init()
			childFast := cmi.canFastBackward
			wt := f.wiretag
			for j := len(s) - 1; j >= 0; j-- {
				end := pos
				if !s[j].IsNil() {
					if childFast {
						pos, err = cmi.marshalBackward(buf, pos, s[j], opts)
						if err != nil {
							return 0, err
						}
					} else {
						cs := cmi.sizePointer(s[j], opts)
						if cs > 0 {
							if pos < cs {
								return 0, errSizeMismatch
							}
							pos -= cs
							mopts := opts
							mopts.flags |= piface.MarshalUseCachedSize
							res, merr := cmi.marshalAppendPointer(buf[pos:pos:pos+cs], s[j], mopts)
							if merr != nil {
								return 0, merr
							}
							if len(res) != cs {
								return 0, errFallbackTwoPass
							}
							if unsafe.SliceData(res) != &buf[pos] {
								copy(buf[pos:pos+cs], res)
							}
						}
					}
				}
				ml := end - pos
				if ml < 0x80 {
					if pos < 1 {
						return 0, errSizeMismatch
					}
					pos--
					buf[pos] = byte(ml)
				} else if pos = putVarintBackwardSlow(buf, pos, uint64(ml)); pos < 0 {
					return 0, errSizeMismatch
				}
				if wt < 0x80 {
					if pos < 1 {
						return 0, errSizeMismatch
					}
					pos--
					buf[pos] = byte(wt)
				} else if pos = putVarintBackwardSlow(buf, pos, uint64(wt)); pos < 0 {
					return 0, errSizeMismatch
				}
			}
			continue
		case opStringSliceUTF8, opStringSlice:
			s := *(*[]string)(fp)
			checkUTF8 := f.op == opStringSliceUTF8
			wt := f.wiretag
			for j := len(s) - 1; j >= 0; j-- {
				v := s[j]
				lv := len(v)
				if pos < lv {
					return 0, errSizeMismatch
				}
				pos -= lv
				if checkUTF8 {
					if !copyAndValidateUTF8String(buf[pos:], v) {
						return 0, errInvalidUTF8{}
					}
				} else {
					copy(buf[pos:], v)
				}
				if lv < 0x80 {
					if pos < 1 {
						return 0, errSizeMismatch
					}
					pos--
					buf[pos] = byte(lv)
				} else if pos = putVarintBackwardSlow(buf, pos, uint64(lv)); pos < 0 {
					return 0, errSizeMismatch
				}
				if wt < 0x80 {
					if pos < 1 {
						return 0, errSizeMismatch
					}
					pos--
					buf[pos] = byte(wt)
				} else if pos = putVarintBackwardSlow(buf, pos, uint64(wt)); pos < 0 {
					return 0, errSizeMismatch
				}
			}
			continue
		case opMapStringStringUTF8, opMapStringStringNoUTF8:
			m := *(*map[string]string)(fp)
			if len(m) == 0 {
				continue
			}
			checkUTF8 := f.op == opMapStringStringUTF8
			wt := f.wiretag
			if opts.Deterministic() {
				keys := make([]string, 0, len(m))
				for k := range m {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				for j := len(keys) - 1; j >= 0; j-- {
					k := keys[j]
					v := m[k]
					if checkUTF8 && (!validUTF8String(k) || !validUTF8String(v)) {
						return 0, errInvalidUTF8{}
					}
					end := pos
					lv := len(v)
					if pos < lv {
						return 0, errSizeMismatch
					}
					pos -= lv
					copy(buf[pos:], v)
					if lv < 0x80 {
						if pos < 2 {
							return 0, errSizeMismatch
						}
						pos -= 2
						buf[pos] = 0x12
						buf[pos+1] = byte(lv)
					} else {
						if pos = putVarintBackwardSlow(buf, pos, uint64(lv)); pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = 0x12
					}
					lk := len(k)
					if pos < lk {
						return 0, errSizeMismatch
					}
					pos -= lk
					copy(buf[pos:], k)
					if lk < 0x80 {
						if pos < 2 {
							return 0, errSizeMismatch
						}
						pos -= 2
						buf[pos] = 0x0a
						buf[pos+1] = byte(lk)
					} else {
						if pos = putVarintBackwardSlow(buf, pos, uint64(lk)); pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = 0x0a
					}
					el := end - pos
					if el < 0x80 {
						if pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = byte(el)
					} else if pos = putVarintBackwardSlow(buf, pos, uint64(el)); pos < 0 {
						return 0, errSizeMismatch
					}
					if wt < 0x80 {
						if pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = byte(wt)
					} else if pos = putVarintBackwardSlow(buf, pos, uint64(wt)); pos < 0 {
						return 0, errSizeMismatch
					}
				}
			} else {
				for k, v := range m {
					lk, lv := len(k), len(v)
					if wt < 0x80 && lk+lv < 124 {
						total := lk + lv + 6
						if pos < total {
							return 0, errSizeMismatch
						}
						pos -= total
						dst := buf[pos : pos+total]
						dst[0] = byte(wt)
						dst[1] = byte(lk + lv + 4)
						dst[2] = 0x0a
						dst[3] = byte(lk)
						if checkUTF8 {
							if !copyAndValidateUTF8String(dst[4:], k) {
								return 0, errInvalidUTF8{}
							}
						} else {
							copy(dst[4:], k)
						}
						dst[4+lk] = 0x12
						dst[5+lk] = byte(lv)
						if checkUTF8 {
							if !copyAndValidateUTF8String(dst[6+lk:], v) {
								return 0, errInvalidUTF8{}
							}
						} else {
							copy(dst[6+lk:], v)
						}
						continue
					}
					end := pos
					if pos < lv {
						return 0, errSizeMismatch
					}
					pos -= lv
					if checkUTF8 {
						if !copyAndValidateUTF8String(buf[pos:], v) {
							return 0, errInvalidUTF8{}
						}
					} else {
						copy(buf[pos:], v)
					}
					if lv < 0x80 {
						if pos < 2 {
							return 0, errSizeMismatch
						}
						pos -= 2
						buf[pos] = 0x12
						buf[pos+1] = byte(lv)
					} else {
						if pos = putVarintBackwardSlow(buf, pos, uint64(lv)); pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = 0x12
					}
					if pos < lk {
						return 0, errSizeMismatch
					}
					pos -= lk
					if checkUTF8 {
						if !copyAndValidateUTF8String(buf[pos:], k) {
							return 0, errInvalidUTF8{}
						}
					} else {
						copy(buf[pos:], k)
					}
					if lk < 0x80 {
						if pos < 2 {
							return 0, errSizeMismatch
						}
						pos -= 2
						buf[pos] = 0x0a
						buf[pos+1] = byte(lk)
					} else {
						if pos = putVarintBackwardSlow(buf, pos, uint64(lk)); pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = 0x0a
					}
					el := end - pos
					if el < 0x80 {
						if pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = byte(el)
					} else if pos = putVarintBackwardSlow(buf, pos, uint64(el)); pos < 0 {
						return 0, errSizeMismatch
					}
					if wt < 0x80 {
						if pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = byte(wt)
					} else if pos = putVarintBackwardSlow(buf, pos, uint64(wt)); pos < 0 {
						return 0, errSizeMismatch
					}
				}
			}
			continue
		case opMapStringInt64UTF8, opMapStringInt64NoUTF8:
			m := *(*map[string]int64)(fp)
			if len(m) == 0 {
				continue
			}
			checkUTF8 := f.op == opMapStringInt64UTF8
			wt := f.wiretag
			if opts.Deterministic() {
				keys := make([]string, 0, len(m))
				for k := range m {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				for j := len(keys) - 1; j >= 0; j-- {
					k := keys[j]
					v := uint64(m[k])
					end := pos
					if v < 0x80 {
						if pos < 2 {
							return 0, errSizeMismatch
						}
						pos -= 2
						buf[pos] = 0x10
						buf[pos+1] = byte(v)
					} else {
						if pos = putVarintBackwardSlow(buf, pos, v); pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = 0x10
					}
					lk := len(k)
					if pos < lk {
						return 0, errSizeMismatch
					}
					pos -= lk
					if checkUTF8 {
						if !copyAndValidateUTF8String(buf[pos:], k) {
							return 0, errInvalidUTF8{}
						}
					} else {
						copy(buf[pos:], k)
					}
					if lk < 0x80 {
						if pos < 2 {
							return 0, errSizeMismatch
						}
						pos -= 2
						buf[pos] = 0x0a
						buf[pos+1] = byte(lk)
					} else {
						if pos = putVarintBackwardSlow(buf, pos, uint64(lk)); pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = 0x0a
					}
					el := end - pos
					if el < 0x80 {
						if pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = byte(el)
					} else if pos = putVarintBackwardSlow(buf, pos, uint64(el)); pos < 0 {
						return 0, errSizeMismatch
					}
					if wt < 0x80 {
						if pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = byte(wt)
					} else if pos = putVarintBackwardSlow(buf, pos, uint64(wt)); pos < 0 {
						return 0, errSizeMismatch
					}
				}
			} else {
				for k, sv := range m {
					v := uint64(sv)
					end := pos
					if v < 0x80 {
						if pos < 2 {
							return 0, errSizeMismatch
						}
						pos -= 2
						buf[pos] = 0x10
						buf[pos+1] = byte(v)
					} else {
						if pos = putVarintBackwardSlow(buf, pos, v); pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = 0x10
					}
					lk := len(k)
					if pos < lk {
						return 0, errSizeMismatch
					}
					pos -= lk
					if checkUTF8 {
						if !copyAndValidateUTF8String(buf[pos:], k) {
							return 0, errInvalidUTF8{}
						}
					} else {
						copy(buf[pos:], k)
					}
					if lk < 0x80 {
						if pos < 2 {
							return 0, errSizeMismatch
						}
						pos -= 2
						buf[pos] = 0x0a
						buf[pos+1] = byte(lk)
					} else {
						if pos = putVarintBackwardSlow(buf, pos, uint64(lk)); pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = 0x0a
					}
					el := end - pos
					if el < 0x80 {
						if pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = byte(el)
					} else if pos = putVarintBackwardSlow(buf, pos, uint64(el)); pos < 0 {
						return 0, errSizeMismatch
					}
					if wt < 0x80 {
						if pos < 1 {
							return 0, errSizeMismatch
						}
						pos--
						buf[pos] = byte(wt)
					} else if pos = putVarintBackwardSlow(buf, pos, uint64(wt)); pos < 0 {
						return 0, errSizeMismatch
					}
				}
			}
			continue
		case opDoublePackedSlice, opFixed64PackedSlice, opSfixed64PackedSlice:
			s := *(*[]uint64)(fp)
			if len(s) == 0 {
				continue
			}
			nb := len(s) * 8
			if pos < nb {
				return 0, errSizeMismatch
			}
			pos -= nb
			if isLittleEndian {
				src := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(s))), nb)
				copy(buf[pos:], src)
			} else {
				for j, v := range s {
					binary.LittleEndian.PutUint64(buf[pos+j*8:], v)
				}
			}
			if nb < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(nb)
			} else if pos = putVarintBackwardSlow(buf, pos, uint64(nb)); pos < 0 {
				return 0, errSizeMismatch
			}
		case opFloatPackedSlice, opFixed32PackedSlice, opSfixed32PackedSlice:
			s := *(*[]uint32)(fp)
			if len(s) == 0 {
				continue
			}
			nb := len(s) * 4
			if pos < nb {
				return 0, errSizeMismatch
			}
			pos -= nb
			if isLittleEndian {
				src := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(s))), nb)
				copy(buf[pos:], src)
			} else {
				for j, v := range s {
					binary.LittleEndian.PutUint32(buf[pos+j*4:], v)
				}
			}
			if nb < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(nb)
			} else if pos = putVarintBackwardSlow(buf, pos, uint64(nb)); pos < 0 {
				return 0, errSizeMismatch
			}
		case opInt64PackedSlice, opUint64PackedSlice:
			s := *(*[]int64)(fp)
			if len(s) == 0 {
				continue
			}
			if len(s) > pos {
				return 0, errSizeMismatch
			}
			end := pos
			for j := len(s) - 1; j >= 0; j-- {
				v := uint64(s[j])
				if v < 0x80 {
					if pos < 1 {
						return 0, errSizeMismatch
					}
					pos--
					buf[pos] = byte(v)
				} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
					return 0, errSizeMismatch
				}
			}
			nb := end - pos
			if nb < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(nb)
			} else if pos = putVarintBackwardSlow(buf, pos, uint64(nb)); pos < 0 {
				return 0, errSizeMismatch
			}
		case opFallback:
			cf := f.cf
			if cf.funcs.marshal == nil || cf.funcs.size == nil {
				continue
			}
			fptr := pointer{p: fp}
			if f.flags&fastFlagIsPointer != 0 && f.flags&fastFlagIsLazy == 0 && fptr.Elem().IsNil() {
				continue
			}
			sz := cf.funcs.size(fptr, cf, opts)
			if sz == 0 {
				continue
			}
			if pos < sz {
				return 0, errSizeMismatch
			}
			pos -= sz
			mopts := opts
			mopts.flags |= piface.MarshalUseCachedSize
			res, merr := cf.funcs.marshal(buf[pos:pos:pos+sz], fptr, cf, mopts)
			if merr != nil {
				return 0, merr
			}
			if len(res) != sz {
				return 0, errFallbackTwoPass
			}
			if unsafe.SliceData(res) != &buf[pos] {
				copy(buf[pos:pos+sz], res)
			}
			continue
		default:
			return 0, errFallbackTwoPass
		}
		// Shared tag emission for all non-repeated singular/message fields.
		wt := f.wiretag
		if wt < 0x80 {
			if pos < 1 {
				return 0, errSizeMismatch
			}
			pos--
			buf[pos] = byte(wt)
		} else if pos = putVarintBackwardSlow(buf, pos, uint64(wt)); pos < 0 {
			return 0, errSizeMismatch
		}
	}
	return pos, nil
}

// unmarshalPointerFast is a compact table-driven opcode VM for eager unmarshaling.
// It keeps all common scalar, string, message, repeated-message, and map<string,string>
// decoding inline inside a single L1i-resident loop with zero indirect function calls.
func (mi *MessageInfo) unmarshalPointerFast(b []byte, p pointer, groupTag protowire.Number, opts unmarshalOptions, arena *decodeArena) (out unmarshalOutput, err error) {
	initialized := true
	var requiredMask uint64
	var exts *map[int32]ExtensionField

	base := p.p
	ff := mi.fastFields
	ffLen := len(ff)
	fi := 0
	dense := mi.denseFast
	denseLen := uint64(len(dense))
	alias := opts.AliasStringsAndBytes()
	aliasStrings := alias || arena == nil || arena.aliasStrings
	var slab *stringSlab
	if !aliasStrings {
		slab = &arena.str
	}
	start := len(b)

	for len(b) > 0 {
		var f *fastField
		var num protowire.Number
		var wtyp protowire.Type
		var num64 uint64

		// Field-order prediction: protobuf encoders emit fields in ascending field-number
		// order, so checking the expected 1-byte tag skips shifting, range checks,
		// EndGroup checks, and dense-table indexing on ~95%+ of fields.
		b0 := b[0]
		if b0 < 0x80 && fi < ffLen {
			cand := &ff[fi]
			if cand.wiretag == uint32(b0) && cand.op != opFallback {
				b = b[1:]
				f = cand
				wtyp = protowire.Type(b0 & 7)
				fi++
				goto dispatchFast
			}
			if fi+1 < ffLen {
				cand2 := &ff[fi+1]
				if cand2.wiretag == uint32(b0) && cand2.op != opFallback {
					b = b[1:]
					f = cand2
					wtyp = protowire.Type(b0 & 7)
					fi += 2
					goto dispatchFast
				}
			}
		}

		{
			// General tag parse (out-of-order, skipped >1 field, >15 field number, or wrong wire type).
			var tag uint64
			if b0 < 0x80 {
				tag = uint64(b0)
				b = b[1:]
			} else if len(b) >= 2 && b[1] < 0x80 {
				tag = uint64(b0&0x7f) | uint64(b[1])<<7
				b = b[2:]
			} else {
				var n int
				tag, n = protowire.ConsumeVarint(b)
				if n < 0 {
					return out, errDecode
				}
				b = b[n:]
			}
			num64 = tag >> 3
			if num64 < uint64(protowire.MinValidNumber) || num64 > uint64(protowire.MaxValidNumber) {
				return out, errDecode
			}
			num = protowire.Number(num64)
			wtyp = protowire.Type(tag & 7)

			if wtyp == protowire.EndGroupType {
				if num != groupTag {
					return out, errDecode
				}
				groupTag = 0
				break
			}

			if num64 < denseLen {
				f = &dense[num64]
				if f.op != opFallback {
					goto dispatchFast
				}
			}
			goto dispatchFallback
		}

	dispatchFast:
		{
			fp := unsafe.Add(base, uintptr(f.offset))
			switch f.op {
			case opStringNoZeroUTF8, opStringNoZero:
				if wtyp != protowire.BytesType {
					goto handleUnknown
				}
				var slen uint64
				var sn int
				if len(b) >= 1 && b[0] < 0x80 {
					slen = uint64(b[0])
					sn = 1
				} else {
					slen, sn = protowire.ConsumeVarint(b)
					if sn < 0 {
						return out, errDecode
					}
				}
				if slen > uint64(len(b)-sn) {
					return out, errDecode
				}
				sb := b[sn : sn+int(slen)]
				if aliasStrings {
					if f.op == opStringNoZeroUTF8 && !validUTF8Bytes(sb) {
						return out, errInvalidUTF8{}
					}
					*(*string)(fp) = strs.UnsafeString(sb)
				} else if f.op == opStringNoZeroUTF8 {
					s, ok := slab.allocUTF8String(sb)
					if !ok {
						return out, errInvalidUTF8{}
					}
					*(*string)(fp) = s
				} else {
					*(*string)(fp) = slab.allocString(sb)
				}
				b = b[sn+int(slen):]
				continue

				case opInt64NoZero, opUint64NoZero, opInt32NoZero, opUint32NoZero, opBoolNoZero, opSint32NoZero, opSint64NoZero:
					if wtyp != protowire.VarintType {
						goto handleUnknown
					}
					var v uint64
					var vn int
					if len(b) >= 1 && b[0] < 0x80 {
						v = uint64(b[0])
						vn = 1
					} else if len(b) >= 2 && b[1] < 0x80 {
						v = uint64(b[0]&0x7f) | uint64(b[1])<<7
						vn = 2
					} else if len(b) >= 8 {
						w := binary.LittleEndian.Uint64(b)
						if m := ^w & 0x8080808080808080; m != 0 {
							x := w & (m ^ (m - 1))
							x = (x & 0x007f007f007f007f) | ((x & 0x7f007f007f007f00) >> 1)
							x = (x & 0x00003fff00003fff) | ((x & 0x3fff00003fff0000) >> 2)
							v = (x & 0x000000000fffffff) | ((x & 0x0fffffff00000000) >> 4)
							vn = (bits.TrailingZeros64(m) >> 3) + 1
						} else {
							v, vn = protowire.ConsumeVarint(b)
							if vn < 0 {
								return out, errDecode
							}
						}
					} else {
						var shift uint
						for vn = 0; vn < len(b); vn++ {
							c := b[vn]
							if shift >= 64 || (shift == 63 && c > 1) {
								return out, errDecode
							}
							v |= uint64(c&0x7f) << shift
							if c < 0x80 {
								vn++
								goto varintDone
							}
							shift += 7
						}
						return out, errDecode
					}
				varintDone:
					switch f.op {
					case opInt64NoZero:
						*(*int64)(fp) = int64(v)
					case opUint64NoZero:
						*(*uint64)(fp) = v
					case opInt32NoZero:
						*(*int32)(fp) = int32(v)
					case opUint32NoZero:
						*(*uint32)(fp) = uint32(v)
					case opBoolNoZero:
						*(*bool)(fp) = v != 0
					case opSint32NoZero:
						*(*int32)(fp) = int32(protowire.DecodeZigZag(v & math.MaxUint32))
					case opSint64NoZero:
						*(*int64)(fp) = protowire.DecodeZigZag(v)
					}
					b = b[vn:]
					continue

				case opDoubleNoZero, opFixed64NoZero, opSfixed64NoZero:
					if wtyp != protowire.Fixed64Type {
						goto handleUnknown
					}
					if len(b) < 8 {
						return out, errDecode
					}
					v := binary.LittleEndian.Uint64(b)
					*(*uint64)(fp) = v
					b = b[8:]
					continue

				case opFloatNoZero, opFixed32NoZero, opSfixed32NoZero:
					if wtyp != protowire.Fixed32Type {
						goto handleUnknown
					}
					if len(b) < 4 {
						return out, errDecode
					}
					v := binary.LittleEndian.Uint32(b)
					*(*uint32)(fp) = v
					b = b[4:]
					continue

				case opBytesNoZero:
					if wtyp != protowire.BytesType {
						goto handleUnknown
					}
					var slen uint64
					var sn int
					if len(b) >= 1 && b[0] < 0x80 {
						slen = uint64(b[0])
						sn = 1
					} else {
						slen, sn = protowire.ConsumeVarint(b)
						if sn < 0 {
							return out, errDecode
						}
					}
					if slen > uint64(len(b)-sn) {
						return out, errDecode
					}
					sb := b[sn : sn+int(slen)]
					// Match upstream consumeBytesNoZero: empty proto3 bytes decode as nil,
					// and aliased slices use 3-index slicing so caller append() cannot overwrite b.
					if alias && len(sb) > 0 {
						*(*[]byte)(fp) = sb[:len(sb):len(sb)]
					} else {
						*(*[]byte)(fp) = append(([]byte)(nil), sb...)
					}
					b = b[sn+int(slen):]
					continue

				case opMessage:
					if wtyp != protowire.BytesType {
						goto handleUnknown
					}
					var slen uint64
					var sn int
					if len(b) >= 1 && b[0] < 0x80 {
						slen = uint64(b[0])
						sn = 1
					} else {
						slen, sn = protowire.ConsumeVarint(b)
						if sn < 0 {
							return out, errDecode
						}
					}
					if slen > uint64(len(b)-sn) {
						return out, errDecode
					}
					cmi := f.mi
					fptr := pointer{p: fp}
					child := fptr.Elem()
					if child.IsNil() {
						cmi.init()
						child = arena.allocStruct(cmi)
						fptr.SetPointer(child)
					} else {
						cmi.init()
					}
					var o unmarshalOutput
					var merr error
					if cmi.canFastVM {
						if opts.depth <= 0 {
							return out, errRecursionDepth
						}
						childOpts := opts
						childOpts.depth--
						o, merr = cmi.unmarshalPointerFast(b[sn:sn+int(slen)], child, 0, childOpts, arena)
					} else {
						o, merr = cmi.unmarshalPointer(b[sn:sn+int(slen)], child, 0, opts)
					}
					if merr != nil {
						return out, merr
					}
					if mi.numRequiredFields > 0 {
						requiredMask |= f.cf.validation.requiredBit
					}
					if f.flags&fastFlagHasInitCheck != 0 && !o.initialized {
						initialized = false
					}
					b = b[sn+int(slen):]
					continue

				case opMessageSlice, opOpaqueMessageSlice:
					if wtyp != protowire.BytesType {
						goto handleUnknown
					}
					cmi := f.mi
					cmi.init()
					var sp *[]pointer
					if f.op == opOpaqueMessageSlice {
						pp := (*unsafe.Pointer)(fp)
						if *pp == nil {
							*pp = pointerOfValue(reflect.New(f.cf.ft.Elem())).p
						}
						sp = (*[]pointer)(*pp)
					} else {
						sp = (*[]pointer)(fp)
					}
					count := 1
					if f.wiretag < 0x80 {
						count = countConsecutiveLenDelim(b, byte(f.wiretag))
					}
					oldLen := len(*sp)
					if *sp == nil {
						*sp = arena.allocPtrSlice(count)
					} else {
						*sp = slices.Grow(*sp, count)
					}
					var slabEntry *structSlabEntry
					if arena != nil && cmi.maxSlabBucket >= 0 {
						slabEntry = arena.getStructSlab(cmi, count)
					}
					elemSize := cmi.elemSize
					s := (*sp)[:oldLen+count]
					for k := 0; k < count; k++ {
						if k > 0 {
							b = b[1:] // skip consecutive matching 1-byte tag
						}
						var slen uint64
						var sn int
						if len(b) >= 1 && b[0] < 0x80 {
							slen = uint64(b[0])
							sn = 1
						} else {
							slen, sn = protowire.ConsumeVarint(b)
							if sn < 0 {
								*sp = s[:oldLen+k]
								return out, errDecode
							}
						}
						if slen > uint64(len(b)-sn) {
							*sp = s[:oldLen+k]
							return out, errDecode
						}
						var child pointer
						if slabEntry != nil {
							if slabEntry.idx < slabEntry.cap {
								child = pointer{p: unsafe.Add(slabEntry.base, uintptr(slabEntry.idx)*elemSize)}
								slabEntry.idx++
							} else {
								child = arena.refillStructSlab(slabEntry, cmi, count-k)
							}
						} else {
							child = pointerOfValue(reflect.New(cmi.elemType))
						}
						var o unmarshalOutput
						var merr error
						if cmi.canFastVM {
							if opts.depth <= 0 {
								*sp = s[:oldLen+k]
								return out, errRecursionDepth
							}
							childOpts := opts
							childOpts.depth--
							o, merr = cmi.unmarshalPointerFast(b[sn:sn+int(slen)], child, 0, childOpts, arena)
						} else {
							o, merr = cmi.unmarshalPointer(b[sn:sn+int(slen)], child, 0, opts)
						}
						if merr != nil {
							*sp = s[:oldLen+k]
							return out, merr
						}
						if f.flags&fastFlagHasInitCheck != 0 && !o.initialized {
							initialized = false
						}
						s[oldLen+k] = child
						b = b[sn+int(slen):]
					}
					*sp = s
					continue

				case opStringSliceUTF8, opStringSlice:
					if wtyp != protowire.BytesType {
						goto handleUnknown
					}
					sp := (*[]string)(fp)
					checkUTF8 := f.op == opStringSliceUTF8
					count := 1
					if f.wiretag < 0x80 {
						count = countConsecutiveLenDelim(b, byte(f.wiretag))
					}
					oldLen := len(*sp)
					if *sp == nil {
						*sp = arena.allocStrSlice(count)
					} else {
						*sp = slices.Grow(*sp, count)
					}
					s := (*sp)[:oldLen+count]
					for k := 0; k < count; k++ {
						if k > 0 {
							b = b[1:] // skip consecutive matching 1-byte tag
						}
						var slen uint64
						var sn int
						if len(b) >= 1 && b[0] < 0x80 {
							slen = uint64(b[0])
							sn = 1
						} else {
							slen, sn = protowire.ConsumeVarint(b)
							if sn < 0 {
								*sp = s[:oldLen+k]
								return out, errDecode
							}
						}
						if slen > uint64(len(b)-sn) {
							*sp = s[:oldLen+k]
							return out, errDecode
						}
						sb := b[sn : sn+int(slen)]
						if aliasStrings {
							if checkUTF8 && !validUTF8Bytes(sb) {
								*sp = s[:oldLen+k]
								return out, errInvalidUTF8{}
							}
							s[oldLen+k] = strs.UnsafeString(sb)
						} else if checkUTF8 {
							str, ok := slab.allocUTF8String(sb)
							if !ok {
								*sp = s[:oldLen+k]
								return out, errInvalidUTF8{}
							}
							s[oldLen+k] = str
						} else {
							s[oldLen+k] = slab.allocString(sb)
						}
						b = b[sn+int(slen):]
					}
					*sp = s
					continue

				case opMapStringStringUTF8, opMapStringStringNoUTF8:
					mp := (*map[string]string)(fp)
					if opts.depth <= 0 {
						if *mp == nil {
							*mp = make(map[string]string)
						}
						return out, errRecursionDepth
					}
					if wtyp != protowire.BytesType {
						if *mp == nil {
							*mp = make(map[string]string)
						}
						goto handleUnknown
					}
					count := 1
					if *mp == nil {
						if f.wiretag < 0x80 {
							count = countConsecutiveLenDelim(b, byte(f.wiretag))
						}
						if count <= 8 {
							*mp = make(map[string]string)
						} else {
							*mp = make(map[string]string, count)
						}
					} else if f.wiretag < 0x80 {
						count = countConsecutiveLenDelim(b, byte(f.wiretag))
					}
					m := *mp
					checkUTF8 := f.op == opMapStringStringUTF8
					for k := 0; k < count; k++ {
						if k > 0 {
							b = b[1:] // skip consecutive matching 1-byte tag
						}
						// Single-shot fast path for canonical [entryLen<128][0x0a][kl<128][key][0x12][vl<128][val] entries.
						if len(b) >= 1 && b[0] < 0x80 {
							el := int(b[0])
							if 1+el <= len(b) {
								eb := b[1 : 1+el]
								if len(eb) >= 4 && eb[0] == 0x0a && eb[1] < 0x80 {
									kl := int(eb[1])
									voff := 2 + kl
									if voff+2 <= len(eb) && eb[voff] == 0x12 && eb[voff+1] < 0x80 {
										vl := int(eb[voff+1])
										if voff+2+vl == len(eb) {
											kb := eb[2:voff]
											vb := eb[voff+2:]
											var key, val string
											if aliasStrings {
												if checkUTF8 && (!validUTF8Bytes(kb) || !validUTF8Bytes(vb)) {
													return out, errInvalidUTF8{}
												}
												key = strs.UnsafeString(kb)
												val = strs.UnsafeString(vb)
											} else if checkUTF8 {
												var ok bool
												key, ok = slab.allocUTF8String(kb)
												if !ok {
													return out, errInvalidUTF8{}
												}
												val, ok = slab.allocUTF8String(vb)
												if !ok {
													return out, errInvalidUTF8{}
												}
											} else {
												key = slab.allocString(kb)
												val = slab.allocString(vb)
											}
											m[key] = val
											b = b[1+el:]
											continue
										}
									}
								}
							}
						}
						var entryLen uint64
						var en int
						if len(b) >= 1 && b[0] < 0x80 {
							entryLen = uint64(b[0])
							en = 1
						} else {
							entryLen, en = protowire.ConsumeVarint(b)
							if en < 0 {
								return out, errDecode
							}
						}
						if entryLen > uint64(len(b)-en) {
							return out, errDecode
						}
						totalN := en + int(entryLen)
						eb := b[en:totalN]
						var key, val string
						for len(eb) > 0 {
							etag := eb[0]
							if etag == 0x0a {
								eb = eb[1:]
								var slen uint64
								var sn int
								if len(eb) >= 1 && eb[0] < 0x80 {
									slen = uint64(eb[0])
									sn = 1
								} else {
									slen, sn = protowire.ConsumeVarint(eb)
									if sn < 0 {
										return out, errDecode
									}
								}
								if slen > uint64(len(eb)-sn) {
									return out, errDecode
								}
								sb := eb[sn : sn+int(slen)]
								if aliasStrings {
									if checkUTF8 && !validUTF8Bytes(sb) {
										return out, errInvalidUTF8{}
									}
									key = strs.UnsafeString(sb)
								} else if checkUTF8 {
									var ok bool
									key, ok = slab.allocUTF8String(sb)
									if !ok {
										return out, errInvalidUTF8{}
									}
								} else {
									key = slab.allocString(sb)
								}
								eb = eb[sn+int(slen):]
								continue
							}
							if etag == 0x12 {
								eb = eb[1:]
								var slen uint64
								var sn int
								if len(eb) >= 1 && eb[0] < 0x80 {
									slen = uint64(eb[0])
									sn = 1
								} else {
									slen, sn = protowire.ConsumeVarint(eb)
									if sn < 0 {
										return out, errDecode
									}
								}
								if slen > uint64(len(eb)-sn) {
									return out, errDecode
								}
								sb := eb[sn : sn+int(slen)]
								if aliasStrings {
									if checkUTF8 && !validUTF8Bytes(sb) {
										return out, errInvalidUTF8{}
									}
									val = strs.UnsafeString(sb)
								} else if checkUTF8 {
									var ok bool
									val, ok = slab.allocUTF8String(sb)
									if !ok {
										return out, errInvalidUTF8{}
									}
								} else {
									val = slab.allocString(sb)
								}
								eb = eb[sn+int(slen):]
								continue
							}
							enum, ewt, etn := protowire.ConsumeTag(eb)
							if etn < 0 || enum > protowire.MaxValidNumber {
								return out, errDecode
							}
							eb = eb[etn:]
							switch {
							case enum == genid.MapEntry_Key_field_number && ewt == protowire.BytesType:
								sb, sn := protowire.ConsumeBytes(eb)
								if sn < 0 {
									return out, errDecode
								}
								if aliasStrings {
									if checkUTF8 && !validUTF8Bytes(sb) {
										return out, errInvalidUTF8{}
									}
									key = strs.UnsafeString(sb)
								} else if checkUTF8 {
									var ok bool
									key, ok = slab.allocUTF8String(sb)
									if !ok {
										return out, errInvalidUTF8{}
									}
								} else {
									key = slab.allocString(sb)
								}
								eb = eb[sn:]
							case enum == genid.MapEntry_Value_field_number && ewt == protowire.BytesType:
								sb, sn := protowire.ConsumeBytes(eb)
								if sn < 0 {
									return out, errDecode
								}
								if aliasStrings {
									if checkUTF8 && !validUTF8Bytes(sb) {
										return out, errInvalidUTF8{}
									}
									val = strs.UnsafeString(sb)
								} else if checkUTF8 {
									var ok bool
									val, ok = slab.allocUTF8String(sb)
									if !ok {
										return out, errInvalidUTF8{}
									}
								} else {
									val = slab.allocString(sb)
								}
								eb = eb[sn:]
							default:
								sn := protowire.ConsumeFieldValue(enum, ewt, eb)
								if sn < 0 {
									return out, errDecode
								}
								eb = eb[sn:]
							}
						}
						m[key] = val
						b = b[totalN:]
					}
					continue

				case opMapStringInt64UTF8, opMapStringInt64NoUTF8:
					mp := (*map[string]int64)(fp)
					if opts.depth <= 0 {
						if *mp == nil {
							*mp = make(map[string]int64)
						}
						return out, errRecursionDepth
					}
					if wtyp != protowire.BytesType {
						if *mp == nil {
							*mp = make(map[string]int64)
						}
						goto handleUnknown
					}
					count := 1
					if *mp == nil && f.wiretag < 0x80 {
						count = countConsecutiveLenDelim(b, byte(f.wiretag))
					}
					if *mp == nil {
						if count <= 8 {
							*mp = make(map[string]int64)
						} else {
							*mp = make(map[string]int64, count)
						}
					}
					m := *mp
					checkUTF8 := f.op == opMapStringInt64UTF8
					for k := 0; k < count; k++ {
						if k > 0 {
							b = b[1:]
						}
						var entryLen uint64
						var en int
						if len(b) >= 1 && b[0] < 0x80 {
							entryLen = uint64(b[0])
							en = 1
						} else {
							entryLen, en = protowire.ConsumeVarint(b)
							if en < 0 {
								return out, errDecode
							}
						}
						if entryLen > uint64(len(b)-en) {
							return out, errDecode
						}
						totalN := en + int(entryLen)
						eb := b[en:totalN]
						var key string
						var val int64
						for len(eb) > 0 {
							etag := eb[0]
							if etag == 0x0a {
								eb = eb[1:]
								var slen uint64
								var sn int
								if len(eb) >= 1 && eb[0] < 0x80 {
									slen = uint64(eb[0])
									sn = 1
								} else {
									slen, sn = protowire.ConsumeVarint(eb)
									if sn < 0 {
										return out, errDecode
									}
								}
								if slen > uint64(len(eb)-sn) {
									return out, errDecode
								}
								sb := eb[sn : sn+int(slen)]
								if aliasStrings {
									if checkUTF8 && !validUTF8Bytes(sb) {
										return out, errInvalidUTF8{}
									}
									key = strs.UnsafeString(sb)
								} else if checkUTF8 {
									var ok bool
									key, ok = slab.allocUTF8String(sb)
									if !ok {
										return out, errInvalidUTF8{}
									}
								} else {
									key = slab.allocString(sb)
								}
								eb = eb[sn+int(slen):]
								continue
							}
							if etag == 0x10 {
								eb = eb[1:]
								if len(eb) >= 1 && eb[0] < 0x80 {
									val = int64(eb[0])
									eb = eb[1:]
								} else {
									v, vn := protowire.ConsumeVarint(eb)
									if vn < 0 {
										return out, errDecode
									}
									val = int64(v)
									eb = eb[vn:]
								}
								continue
							}
							enum, ewt, etn := protowire.ConsumeTag(eb)
							if etn < 0 || enum > protowire.MaxValidNumber {
								return out, errDecode
							}
							eb = eb[etn:]
							switch {
							case enum == genid.MapEntry_Key_field_number && ewt == protowire.BytesType:
								sb, sn := protowire.ConsumeBytes(eb)
								if sn < 0 {
									return out, errDecode
								}
								if aliasStrings {
									if checkUTF8 && !validUTF8Bytes(sb) {
										return out, errInvalidUTF8{}
									}
									key = strs.UnsafeString(sb)
								} else if checkUTF8 {
									var ok bool
									key, ok = slab.allocUTF8String(sb)
									if !ok {
										return out, errInvalidUTF8{}
									}
								} else {
									key = slab.allocString(sb)
								}
								eb = eb[sn:]
							case enum == genid.MapEntry_Value_field_number && ewt == protowire.VarintType:
								v, vn := protowire.ConsumeVarint(eb)
								if vn < 0 {
									return out, errDecode
								}
								val = int64(v)
								eb = eb[vn:]
							default:
								sn := protowire.ConsumeFieldValue(enum, ewt, eb)
								if sn < 0 {
									return out, errDecode
								}
								eb = eb[sn:]
							}
						}
						m[key] = val
						b = b[totalN:]
					}
					continue

				case opDoublePackedSlice, opFixed64PackedSlice, opSfixed64PackedSlice:
					sp := (*[]uint64)(fp)
					if wtyp == protowire.BytesType {
						vb, vn := protowire.ConsumeBytes(b)
						if vn < 0 || len(vb)&7 != 0 {
							return out, errDecode
						}
						cnt := len(vb) >> 3
						if cnt > 0 {
							oldLen := len(*sp)
							if oldLen == 0 && len(vb) >= 16 && isLittleEndian {
								// makeslicecopy avoids redundant memclr; >= 16 B bypasses Go's tiny allocator
								// so the backing noscan allocation is guaranteed >= 16-byte aligned.
								buf := make([]byte, len(vb))
								copy(buf, vb)
								p0 := unsafe.Pointer(unsafe.SliceData(buf))
								if uintptr(p0)&7 == 0 {
									*sp = unsafe.Slice((*uint64)(p0), cnt)
								} else {
									*sp = slices.Grow(*sp, cnt)[:cnt]
									dst := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(*sp))), len(vb))
									copy(dst, vb)
								}
							} else {
								*sp = slices.Grow(*sp, cnt)[:oldLen+cnt]
								if isLittleEndian {
									dst := unsafe.Slice((*byte)(unsafe.Pointer(&(*sp)[oldLen])), len(vb))
									copy(dst, vb)
								} else {
									s := (*sp)[oldLen:]
									for j := 0; j < cnt; j++ {
										s[j] = binary.LittleEndian.Uint64(vb[j*8:])
									}
								}
							}
						}
						b = b[vn:]
						continue
					}
					if wtyp != protowire.Fixed64Type {
						goto handleUnknown
					}
					if len(b) < 8 {
						return out, errDecode
					}
					*sp = append(*sp, binary.LittleEndian.Uint64(b))
					b = b[8:]
					continue

				case opFloatPackedSlice, opFixed32PackedSlice, opSfixed32PackedSlice:
					sp := (*[]uint32)(fp)
					if wtyp == protowire.BytesType {
						vb, vn := protowire.ConsumeBytes(b)
						if vn < 0 || len(vb)&3 != 0 {
							return out, errDecode
						}
						cnt := len(vb) >> 2
						if cnt > 0 {
							oldLen := len(*sp)
							if oldLen == 0 && len(vb) >= 16 && isLittleEndian {
								buf := make([]byte, len(vb))
								copy(buf, vb)
								p0 := unsafe.Pointer(unsafe.SliceData(buf))
								if uintptr(p0)&3 == 0 {
									*sp = unsafe.Slice((*uint32)(p0), cnt)
								} else {
									*sp = slices.Grow(*sp, cnt)[:cnt]
									dst := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(*sp))), len(vb))
									copy(dst, vb)
								}
							} else {
								*sp = slices.Grow(*sp, cnt)[:oldLen+cnt]
								if isLittleEndian {
									dst := unsafe.Slice((*byte)(unsafe.Pointer(&(*sp)[oldLen])), len(vb))
									copy(dst, vb)
								} else {
									s := (*sp)[oldLen:]
									for j := 0; j < cnt; j++ {
										s[j] = binary.LittleEndian.Uint32(vb[j*4:])
									}
								}
							}
						}
						b = b[vn:]
						continue
					}
					if wtyp != protowire.Fixed32Type {
						goto handleUnknown
					}
					if len(b) < 4 {
						return out, errDecode
					}
					*sp = append(*sp, binary.LittleEndian.Uint32(b))
					b = b[4:]
					continue

				case opInt64PackedSlice, opUint64PackedSlice:
					sp := (*[]int64)(fp)
					if wtyp == protowire.BytesType {
						vb, vn := protowire.ConsumeBytes(b)
						if vn < 0 {
							return out, errDecode
						}
						if len(vb) > 0 {
							if vb[len(vb)-1] >= 0x80 {
								return out, errDecode
							}
							cnt := countPackedVarints(vb)
							oldLen := len(*sp)
							if oldLen == 0 {
								*sp = make([]int64, cnt)
							} else {
								*sp = slices.Grow(*sp, cnt)[:oldLen+cnt]
							}
							if !decodePackedInt64((*sp)[oldLen:], vb) {
								*sp = (*sp)[:oldLen]
								return out, errDecode
							}
						}
						b = b[vn:]
						continue
					}
					if wtyp != protowire.VarintType {
						goto handleUnknown
					}
					v, vn := protowire.ConsumeVarint(b)
					if vn < 0 {
						return out, errDecode
					}
					*sp = append(*sp, int64(v))
					b = b[vn:]
					continue
			}
		}

	dispatchFallback:
		{
			// Fallback path for opFallback fields, sparse field numbers, and extensions.
			var cf *coderFieldInfo
			if num64 < denseLen {
				cf = dense[num64].cf
			} else {
				cf = mi.coderFields[num]
			}
			var n int
			err := errUnknown
			switch {
			case cf != nil:
				if cf.funcs.unmarshal == nil {
					break
				}
				var o unmarshalOutput
				o, err = cf.funcs.unmarshal(b, p.Apply(cf.offset), wtyp, cf, opts)
				n = o.n
				if err != nil {
					break
				}
				requiredMask |= cf.validation.requiredBit
				if cf.funcs.isInit != nil && !o.initialized {
					initialized = false
				}
			default:
				if exts == nil && mi.extensionOffset.IsValid() {
					exts = p.Apply(mi.extensionOffset).Extensions()
					if *exts == nil {
						*exts = make(map[int32]ExtensionField)
					}
				}
				if exts == nil {
					break
				}
				var o unmarshalOutput
				o, err = mi.unmarshalExtension(b, num, wtyp, *exts, opts)
				if err != nil {
					break
				}
				n = o.n
				if !o.initialized {
					initialized = false
				}
			}
			if err != nil {
				if err != errUnknown {
					return out, err
				}
				goto handleUnknown
			}
			b = b[n:]
			continue
		}

	handleUnknown:
		n := protowire.ConsumeFieldValue(num, wtyp, b)
		if n < 0 {
			return out, errDecode
		}
		if !opts.DiscardUnknown() && mi.unknownOffset.IsValid() {
			u := mi.mutableUnknownBytes(p)
			*u = protowire.AppendTag(*u, num, wtyp)
			*u = append(*u, b[:n]...)
		}
		b = b[n:]
	}

	if groupTag != 0 {
		return out, errDecode
	}
	if mi.numRequiredFields > 0 && bits.OnesCount64(requiredMask) != int(mi.numRequiredFields) {
		initialized = false
	}
	if initialized {
		out.initialized = true
	}
	out.n = start - len(b)
	return out, nil
}

// validateFast is an inline, field-order-predicted wire validator for fast-VM
// messages (used heavily by Opaque API lazy unmarshaling). Returns 0 to signal
// fallback to the general state-machine validator on any rare/unknown field.
func (mi *MessageInfo) validateFast(b []byte, opts unmarshalOptions) (out unmarshalOutput, status ValidationStatus) {
	if mi.numRequiredFields > 0 {
		return out, 0
	}
	if opts.depth--; opts.depth < 0 {
		return out, ValidationInvalid
	}
	start := len(b)
	ff := mi.fastFields
	ffLen := len(ff)
	fi := 0
	dense := mi.denseFast
	denseLen := uint64(len(dense))
	initialized := true

	for len(b) > 0 {
		var f *fastField
		var wtyp protowire.Type

		b0 := b[0]
		if b0 < 0x80 && fi < ffLen {
			cand := &ff[fi]
			if cand.wiretag == uint32(b0) && cand.op != opFallback {
				b = b[1:]
				f = cand
				wtyp = protowire.Type(b0 & 7)
				fi++
				goto validateOp
			}
			if fi+1 < ffLen {
				cand2 := &ff[fi+1]
				if cand2.wiretag == uint32(b0) && cand2.op != opFallback {
					b = b[1:]
					f = cand2
					wtyp = protowire.Type(b0 & 7)
					fi += 2
					goto validateOp
				}
			}
		}

		{
			var tag uint64
			if b0 < 0x80 {
				tag = uint64(b0)
				b = b[1:]
			} else if len(b) >= 2 && b[1] < 0x80 {
				tag = uint64(b0&0x7f) + uint64(b[1])<<7
				b = b[2:]
			} else {
				var n int
				tag, n = protowire.ConsumeVarint(b)
				if n < 0 {
					return out, ValidationInvalid
				}
				b = b[n:]
			}
			num64 := tag >> 3
			if num64 < uint64(protowire.MinValidNumber) || num64 > uint64(protowire.MaxValidNumber) {
				return out, ValidationInvalid
			}
			wtyp = protowire.Type(tag & 7)
			if wtyp == protowire.EndGroupType {
				return out, ValidationInvalid
			}
			if num64 < denseLen {
				cand := &dense[num64]
				if cand.op != opFallback {
					f = cand
					goto validateOp
				}
			}
			return out, 0
		}

	validateOp:
		switch f.op {
		case opBoolNoZero, opInt32NoZero, opSint32NoZero, opUint32NoZero, opInt64NoZero, opSint64NoZero, opUint64NoZero:
			if wtyp != protowire.VarintType {
				return out, 0
			}
			if len(b) >= 1 && b[0] < 0x80 {
				b = b[1:]
			} else {
				_, n := protowire.ConsumeVarint(b)
				if n < 0 {
					return out, ValidationInvalid
				}
				b = b[n:]
			}
		case opDoubleNoZero, opFixed64NoZero, opSfixed64NoZero:
			if wtyp != protowire.Fixed64Type {
				return out, 0
			}
			if len(b) < 8 {
				return out, ValidationInvalid
			}
			b = b[8:]
		case opFloatNoZero, opFixed32NoZero, opSfixed32NoZero:
			if wtyp != protowire.Fixed32Type {
				return out, 0
			}
			if len(b) < 4 {
				return out, ValidationInvalid
			}
			b = b[4:]
		case opStringNoZeroUTF8, opStringSliceUTF8:
			if wtyp != protowire.BytesType {
				return out, 0
			}
			var slen uint64
			if len(b) >= 1 && b[0] < 0x80 {
				slen = uint64(b[0])
				b = b[1:]
			} else {
				var sn int
				slen, sn = protowire.ConsumeVarint(b)
				if sn < 0 {
					return out, ValidationInvalid
				}
				b = b[sn:]
			}
			if slen > uint64(len(b)) {
				return out, ValidationInvalid
			}
			if !validUTF8Bytes(b[:slen]) {
				return out, ValidationInvalid
			}
			b = b[slen:]
		case opStringNoZero, opStringSlice, opBytesNoZero:
			if wtyp != protowire.BytesType {
				return out, 0
			}
			var slen uint64
			if len(b) >= 1 && b[0] < 0x80 {
				slen = uint64(b[0])
				b = b[1:]
			} else {
				var sn int
				slen, sn = protowire.ConsumeVarint(b)
				if sn < 0 {
					return out, ValidationInvalid
				}
				b = b[sn:]
			}
			if slen > uint64(len(b)) {
				return out, ValidationInvalid
			}
			b = b[slen:]
		case opMapStringStringUTF8, opMapStringStringNoUTF8:
			if wtyp != protowire.BytesType {
				return out, 0
			}
			if opts.depth <= 0 {
				return out, ValidationInvalid
			}
			checkUTF8 := f.op == opMapStringStringUTF8
			wt := f.wiretag
			for {
				var elen uint64
				if len(b) >= 1 && b[0] < 0x80 {
					elen = uint64(b[0])
					b = b[1:]
				} else {
					var en int
					elen, en = protowire.ConsumeVarint(b)
					if en < 0 {
						return out, ValidationInvalid
					}
					b = b[en:]
				}
				if elen > uint64(len(b)) {
					return out, ValidationInvalid
				}
				eb := b[:elen]
				b = b[elen:]
				for len(eb) > 0 {
					t := eb[0]
					if t == 0x0a || t == 0x12 {
						eb = eb[1:]
						var sl uint64
						if len(eb) >= 1 && eb[0] < 0x80 {
							sl = uint64(eb[0])
							eb = eb[1:]
						} else {
							var sn int
							sl, sn = protowire.ConsumeVarint(eb)
							if sn < 0 {
								return out, ValidationInvalid
							}
							eb = eb[sn:]
						}
						if sl > uint64(len(eb)) {
							return out, ValidationInvalid
						}
						if checkUTF8 && !validUTF8Bytes(eb[:sl]) {
							return out, ValidationInvalid
						}
						eb = eb[sl:]
					} else {
						return out, 0
					}
				}
				if wt < 0x80 && len(b) > 0 && b[0] == byte(wt) {
					b = b[1:]
					continue
				}
				break
			}
		case opMessage, opMessageSlice, opOpaqueMessageSlice:
			if wtyp != protowire.BytesType {
				return out, 0
			}
			cmi := f.mi
			cmi.init()
			if !cmi.canFastVM {
				return out, 0
			}
			var slen uint64
			if len(b) >= 1 && b[0] < 0x80 {
				slen = uint64(b[0])
				b = b[1:]
			} else {
				var sn int
				slen, sn = protowire.ConsumeVarint(b)
				if sn < 0 {
					return out, ValidationInvalid
				}
				b = b[sn:]
			}
			if slen > uint64(len(b)) {
				return out, ValidationInvalid
			}
			co, st := cmi.validateFast(b[:slen], opts)
			if st == 0 {
				return out, 0
			}
			if st != ValidationValid {
				return out, st
			}
			if !co.initialized {
				initialized = false
			}
			b = b[slen:]
		case opDoublePackedSlice, opFixed64PackedSlice, opSfixed64PackedSlice:
			if wtyp != protowire.BytesType {
				return out, 0
			}
			var slen uint64
			if len(b) >= 1 && b[0] < 0x80 {
				slen = uint64(b[0])
				b = b[1:]
			} else {
				var sn int
				slen, sn = protowire.ConsumeVarint(b)
				if sn < 0 {
					return out, ValidationInvalid
				}
				b = b[sn:]
			}
			if slen > uint64(len(b)) || slen%8 != 0 {
				return out, ValidationInvalid
			}
			b = b[slen:]
		case opFloatPackedSlice, opFixed32PackedSlice, opSfixed32PackedSlice:
			if wtyp != protowire.BytesType {
				return out, 0
			}
			var slen uint64
			if len(b) >= 1 && b[0] < 0x80 {
				slen = uint64(b[0])
				b = b[1:]
			} else {
				var sn int
				slen, sn = protowire.ConsumeVarint(b)
				if sn < 0 {
					return out, ValidationInvalid
				}
				b = b[sn:]
			}
			if slen > uint64(len(b)) || slen%4 != 0 {
				return out, ValidationInvalid
			}
			b = b[slen:]
		case opInt64PackedSlice, opUint64PackedSlice:
			if wtyp != protowire.BytesType {
				return out, 0
			}
			var slen uint64
			if len(b) >= 1 && b[0] < 0x80 {
				slen = uint64(b[0])
				b = b[1:]
			} else {
				var sn int
				slen, sn = protowire.ConsumeVarint(b)
				if sn < 0 {
					return out, ValidationInvalid
				}
				b = b[sn:]
			}
			if slen > uint64(len(b)) {
				return out, ValidationInvalid
			}
			v := b[:slen]
			for len(v) > 0 {
				if v[0] < 0x80 {
					v = v[1:]
				} else {
					_, vn := protowire.ConsumeVarint(v)
					if vn < 0 {
						return out, ValidationInvalid
					}
					v = v[vn:]
				}
			}
			b = b[slen:]
		default:
			return out, 0
		}
	}
	out.n = start
	out.initialized = initialized
	return out, ValidationValid
}

// unmarshalLazyFastMessageSlice decodes a contiguous wire slice of repeated
// opaque submessage entries using batched struct allocation + fast-VM decoding.
func unmarshalLazyFastMessageSlice(b []byte, fp pointer, f *coderFieldInfo, opts unmarshalOptions) error {
	cmi := f.mi
	cmi.init()
	if !cmi.canFastVM || f.wiretag >= 0x80 {
		return errFallbackTwoPass
	}
	tagByte := byte(f.wiretag)
	if len(b) == 0 || b[0] != tagByte {
		return errFallbackTwoPass
	}
	count := countConsecutiveLenDelim(b[1:], tagByte)
	// Verify all bytes belong to these consecutive entries (no interleaved unknown/wrong-type tags).
	sp := (*[]pointer)(pointerOfValue(reflect.New(f.ft.Elem())).p)
	*sp = slices.Grow(*sp, count)
	var arena decodeArena
	arena.str.hint = len(b)
	if cap(b) <= 4096 {
		arena.aliasStrings = true
	}
	var slabEntry *structSlabEntry
	if cmi.maxSlabBucket >= 0 {
		slabEntry = arena.getStructSlab(cmi, count)
	}
	elemSize := cmi.elemSize
	childOpts := opts
	if childOpts.depth <= 0 {
		return errRecursionDepth
	}
	childOpts.depth--

	s := *sp
	for k := 0; k < count; k++ {
		if len(b) == 0 || b[0] != tagByte {
			return errFallbackTwoPass
		}
		b = b[1:]
		var slen uint64
		var sn int
		if len(b) >= 1 && b[0] < 0x80 {
			slen = uint64(b[0])
			sn = 1
		} else {
			slen, sn = protowire.ConsumeVarint(b)
			if sn < 0 {
				return errDecode
			}
		}
		if slen > uint64(len(b)-sn) {
			return errDecode
		}
		var child pointer
		if slabEntry != nil {
			if slabEntry.idx < slabEntry.cap {
				child = pointer{p: unsafe.Add(slabEntry.base, uintptr(slabEntry.idx)*elemSize)}
				slabEntry.idx++
			} else {
				child = arena.refillStructSlab(slabEntry, cmi, count-k)
			}
		} else {
			child = pointerOfValue(reflect.New(cmi.elemType))
		}
		if _, err := cmi.unmarshalPointerFast(b[sn:sn+int(slen)], child, 0, childOpts, &arena); err != nil {
			return err
		}
		s = append(s, child)
		b = b[sn+int(slen):]
	}
	*sp = s
	if len(b) != 0 {
		return errFallbackTwoPass
	}
	fp.SetPointer(pointer{p: unsafe.Pointer(sp)})
	return nil
}

// unmarshalLazyAliasStringField decodes non-lazy string, repeated string, and
// map<string,string> fields inside a small/medium lazy message (<= 4 KiB) by
// slicing strings directly into the message's private immutable origBuf.
// Returns handled=false for all other field types (never aliasing []byte).
func (mi *MessageInfo) unmarshalLazyAliasStringField(b []byte, fp unsafe.Pointer, num protowire.Number, wtyp protowire.Type, opts unmarshalOptions) (o unmarshalOutput, err error, handled bool) {
	if wtyp != protowire.BytesType || int(num) >= len(mi.denseFast) {
		return o, nil, false
	}
	df := &mi.denseFast[num]
	switch df.op {
	case opStringNoZeroUTF8, opStringNoZero:
		var slen uint64
		var sn int
		if len(b) >= 1 && b[0] < 0x80 {
			slen = uint64(b[0])
			sn = 1
		} else {
			slen, sn = protowire.ConsumeVarint(b)
			if sn < 0 {
				return o, errDecode, true
			}
		}
		if slen > uint64(len(b)-sn) {
			return o, errDecode, true
		}
		sb := b[sn : sn+int(slen)]
		if df.op == opStringNoZeroUTF8 && !validUTF8Bytes(sb) {
			return o, errInvalidUTF8{}, true
		}
		if len(sb) == 0 {
			*(*string)(fp) = ""
		} else {
			*(*string)(fp) = unsafe.String(&sb[0], len(sb))
		}
		o.n = sn + int(slen)
		o.initialized = true
		return o, nil, true

	case opStringSliceUTF8, opStringSlice:
		var slen uint64
		var sn int
		if len(b) >= 1 && b[0] < 0x80 {
			slen = uint64(b[0])
			sn = 1
		} else {
			slen, sn = protowire.ConsumeVarint(b)
			if sn < 0 {
				return o, errDecode, true
			}
		}
		if slen > uint64(len(b)-sn) {
			return o, errDecode, true
		}
		sb := b[sn : sn+int(slen)]
		if df.op == opStringSliceUTF8 && !validUTF8Bytes(sb) {
			return o, errInvalidUTF8{}, true
		}
		var s string
		if len(sb) > 0 {
			s = unsafe.String(&sb[0], len(sb))
		}
		sp := (*[]string)(fp)
		*sp = append(*sp, s)
		o.n = sn + int(slen)
		o.initialized = true
		return o, nil, true

	case opMapStringStringUTF8, opMapStringStringNoUTF8:
		if opts.depth <= 0 {
			return o, errRecursionDepth, true
		}
		var elen uint64
		var en int
		if len(b) >= 1 && b[0] < 0x80 {
			elen = uint64(b[0])
			en = 1
		} else {
			elen, en = protowire.ConsumeVarint(b)
			if en < 0 {
				return o, errDecode, true
			}
		}
		if elen > uint64(len(b)-en) {
			return o, errDecode, true
		}
		eb := b[en : en+int(elen)]
		checkUTF8 := df.op == opMapStringStringUTF8
		var key, val string
		for len(eb) > 0 {
			var tag uint64
			if eb[0] < 0x80 {
				tag = uint64(eb[0])
				eb = eb[1:]
			} else {
				var tn int
				tag, tn = protowire.ConsumeVarint(eb)
				if tn < 0 {
					return o, errDecode, true
				}
				eb = eb[tn:]
			}
			fnum := protowire.Number(tag >> 3)
			if fnum < protowire.MinValidNumber || fnum > protowire.MaxValidNumber {
				return o, errDecode, true
			}
			fwtyp := protowire.Type(tag & 7)
			if (fnum == 1 || fnum == 2) && fwtyp == protowire.BytesType {
				var sl uint64
				var sn int
				if len(eb) >= 1 && eb[0] < 0x80 {
					sl = uint64(eb[0])
					sn = 1
				} else {
					sl, sn = protowire.ConsumeVarint(eb)
					if sn < 0 {
						return o, errDecode, true
					}
				}
				if sl > uint64(len(eb)-sn) {
					return o, errDecode, true
				}
				sb := eb[sn : sn+int(sl)]
				if checkUTF8 && !validUTF8Bytes(sb) {
					return o, errInvalidUTF8{}, true
				}
				var s string
				if len(sb) > 0 {
					s = unsafe.String(&sb[0], len(sb))
				}
				if fnum == 1 {
					key = s
				} else {
					val = s
				}
				eb = eb[sn+int(sl):]
			} else {
				skip := protowire.ConsumeFieldValue(fnum, fwtyp, eb)
				if skip < 0 {
					return o, errDecode, true
				}
				eb = eb[skip:]
			}
		}
		mp := (*map[string]string)(fp)
		if *mp == nil {
			*mp = make(map[string]string)
		}
		(*mp)[key] = val
		o.n = en + int(elen)
		o.initialized = true
		return o, nil, true
	}
	return o, nil, false
}
