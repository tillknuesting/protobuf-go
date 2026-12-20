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
	"sort"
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

	// Singular scalars / strings / bytes without explicit presence (proto3 open).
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

	// Singular scalars / strings / bytes WITH pointer presence (proto2 & proto3 optional).
	opPtrBool
	opPtrInt32
	opPtrSint32
	opPtrUint32
	opPtrInt64
	opPtrSint64
	opPtrUint64
	opPtrFixed32 // covers *uint32, *int32, *float32 (fixed32 / sfixed32 / float)
	opPtrFixed64 // covers *uint64, *int64, *float64 (fixed64 / sfixed64 / double)
	opPtrStringUTF8
	opPtrString
	opBytesPresence // []byte with presence (non-nil empty slice is present)

	// Submessages & repeated messages / strings / bytes.
	opMessage
	opMessageSlice
	opOpaqueMessageSlice
	opStringSliceUTF8
	opStringSlice
	opBytesSlice

	// Maps.
	opMapStringStringUTF8
	opMapStringStringNoUTF8
	opMapStringInt64UTF8
	opMapStringInt64NoUTF8
	opMapStringMessageUTF8
	opMapStringMessageNoUTF8

	// Packed repeated scalar slices.
	opDoublePackedSlice
	opFloatPackedSlice
	opInt64PackedSlice
	opUint64PackedSlice
	opSint64PackedSlice
	opInt32PackedSlice // covers []int32 and []Enum
	opUint32PackedSlice
	opSint32PackedSlice
	opBoolPackedSlice
	opFixed64PackedSlice
	opSfixed64PackedSlice
	opFixed32PackedSlice
	opSfixed32PackedSlice

	// Unpacked repeated scalar slices (proto2 default).
	opInt64Slice
	opUint64Slice
	opInt32Slice // covers []int32 and []Enum
	opUint32Slice

	// Oneof opcodes: opOneof is used in fastOps (marshal/size), and opOneof*
	// variants are used in unmarshalOps / denseIdx / validateFast.
	opOneof
	opOneofBool
	opOneofInt32
	opOneofSint32
	opOneofUint32
	opOneofInt64
	opOneofSint64
	opOneofUint64
	opOneofFixed32
	opOneofFixed64
	opOneofStringUTF8
	opOneofString
	opOneofBytes
	opOneofMessage
)

var (
	typeString = reflect.TypeFor[string]()
	typeBytes  = reflect.TypeFor[[]byte]()

	isLittleEndian = func() bool {
		var x uint16 = 0x0102
		return *(*byte)(unsafe.Pointer(&x)) == 0x02
	}()

	// Verify at startup that reflect.Zero(T).Interface() for sizeof(T) > 1024
	// allocates distinct heap storage (never returning runtime.zeroVal), avoiding
	// reflect.New's global ptrMap HashTrieMap lookup on dynamic [N]T slab types.
	canZeroAllocGt1024 = func() bool {
		t := reflect.TypeFor[[1032]byte]()
		a := reflect.Zero(t).Interface()
		b := reflect.Zero(t).Interface()
		pa := (*ifaceHeader)(unsafe.Pointer(&a)).Data
		pb := (*ifaceHeader)(unsafe.Pointer(&b)).Data
		return pa != nil && pb != nil && pa != pb
	}()
)

// Bit layout of an 8-byte noscan fastOpWord (uint64):
//
//	bits  0..7  ( 8 bits): fastOp
//	bits  8..23 (16 bits): wt16 (1B tag if 0 < wt16 < 0x80; 2B LE wire tag if wt16 >= 0x80; 0 if tagsize > 2)
//	bits 24..43 (20 bits): struct field byte offset (up to 1 MiB - 1)
//	bits 44..45 ( 2 bits): zeroSkip class (0=none, 1=*u64==0, 2=*(uintptr)(fp+ptrSize)==0, 3=*u32==0)
//	bit  46     ( 1 bit ): fastWordHasPresence (opaque API presence bitmap)
//	bit  47     ( 1 bit ): fastWordHasSpecial (lazy / hasInitCheck / required)
//	bits 48..63 (16 bits): auxIdx into mi.fastAux
const (
	fastWordMaxOffset   = (1 << 20) - 1
	fastZeroSkipShift   = 44
	fastZeroSkipNone    = 0
	fastZeroSkipWord0   = 1
	fastZeroSkipWord1   = 2
	fastZeroSkipU32     = 3
	fastWordHasPresence = uint64(1) << 46
	fastWordHasSpecial  = uint64(1) << 47
)

const (
	auxFlagHasInitCheck uint8 = 1 << 0
	auxFlagIsPointer    uint8 = 1 << 1
	auxFlagIsLazy       uint8 = 1 << 2
)

type oneofVariant struct {
	itab    unsafe.Pointer // runtime *itab for (*WrapperStruct, OneofInterface)
	wiretag uint32
	wt16    uint16
	tagsize uint8
	flags   uint8 // auxFlagHasInitCheck
	op      fastOp
	mi      *MessageInfo
	ot      reflect.Type
	cf      *coderFieldInfo
}

type fastAuxEntry struct {
	mi       *MessageInfo
	cf       *coderFieldInfo
	oneofVar *oneofVariant  // non-nil on opOneof* unmarshal entries
	oneofTab []oneofVariant // non-nil on opOneof marshal/size entry
	wiretag  uint32
	tagsize  uint8
	flags    uint8
}

func zeroSkipClass(op fastOp, hasPresence bool) uint64 {
	if hasPresence {
		return fastZeroSkipNone
	}
	switch op {
	case opInt64NoZero, opUint64NoZero, opSint64NoZero, opDoubleNoZero, opFixed64NoZero, opSfixed64NoZero:
		return fastZeroSkipWord0
	case opPtrBool, opPtrInt32, opPtrSint32, opPtrUint32, opPtrInt64, opPtrSint64, opPtrUint64,
		opPtrFixed32, opPtrFixed64, opPtrStringUTF8, opPtrString, opBytesPresence,
		opMessage, opOpaqueMessageSlice,
		opMapStringStringUTF8, opMapStringStringNoUTF8, opMapStringInt64UTF8, opMapStringInt64NoUTF8,
		opMapStringMessageUTF8, opMapStringMessageNoUTF8:
		if unsafe.Sizeof(uintptr(0)) == 8 {
			return fastZeroSkipWord0
		}
		return fastZeroSkipU32
	case opStringNoZeroUTF8, opStringNoZero, opBytesNoZero,
		opMessageSlice, opStringSliceUTF8, opStringSlice, opBytesSlice,
		opDoublePackedSlice, opFloatPackedSlice, opInt64PackedSlice, opUint64PackedSlice, opSint64PackedSlice,
		opInt32PackedSlice, opUint32PackedSlice, opSint32PackedSlice, opBoolPackedSlice,
		opFixed64PackedSlice, opSfixed64PackedSlice, opFixed32PackedSlice, opSfixed32PackedSlice,
		opInt64Slice, opUint64Slice, opInt32Slice, opUint32Slice,
		opOneof:
		return fastZeroSkipWord1
	case opInt32NoZero, opUint32NoZero, opSint32NoZero, opFloatNoZero, opFixed32NoZero, opSfixed32NoZero:
		return fastZeroSkipU32
	}
	return fastZeroSkipNone
}

func makeFastOpWord(op fastOp, wt16 uint16, off uint32, hasPresence, hasSpecial bool, auxIdx uint16) uint64 {
	zc := zeroSkipClass(op, hasPresence)
	w := uint64(op) | uint64(wt16)<<8 | (uint64(off)&fastWordMaxOffset)<<24 | zc<<fastZeroSkipShift | uint64(auxIdx)<<48
	if hasPresence {
		w |= fastWordHasPresence
	}
	if hasSpecial {
		w |= fastWordHasSpecial
	}
	return w
}

func encodeWireTag16(wiretag uint64, tagsize int) uint16 {
	switch tagsize {
	case 1:
		return uint16(wiretag)
	case 2:
		return uint16((wiretag&0x7f)|0x80) | uint16(wiretag>>7)<<8
	default:
		return 0
	}
}

func tagSizeFromWord(wt16 uint16, aux []fastAuxEntry, w uint64) int {
	if wt16 != 0 {
		if wt16 < 0x80 {
			return 1
		}
		return 2
	}
	return int(aux[w>>48].tagsize)
}

// stringSlab coalesces small decoded strings into contiguous noscan chunks (<= 8 KiB).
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
			b0, bm, bl := sb[0], sb[n>>1], sb[n-1]
			if (b0 | bm | bl) < 0x80 {
				dst[0], dst[n>>1], dst[n-1] = b0, bm, bl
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

// bytesSlab coalesces decoded []byte fields into dedicated noscan byte slabs (<= 8 KiB),
// strictly isolated from stringSlab and returned with cap == len (3-index slicing) so
// caller mutation or append() never affects strings or neighboring []byte slices.
type bytesSlab struct {
	buf    []byte
	off    int
	chunks uint8
}

func (s *bytesSlab) allocBytes(sb []byte, hint int, nonNilEmpty bool) []byte {
	n := len(sb)
	if n == 0 {
		if nonNilEmpty {
			return emptyBuf[:]
		}
		return nil
	}
	if len(s.buf)-s.off >= n {
		off := s.off
		copy(s.buf[off:off+n], sb)
		s.off = (off + n + 7) &^ 7 // 8-byte align for TSAN/-race & typed scalar slices
		return s.buf[off : off+n : off+n]
	}
	return s.allocBytesSlow(sb, hint)
}

//go:noinline
func (s *bytesSlab) allocBytesSlow(sb []byte, hint int) []byte {
	n := len(sb)
	if n > 1024 || hint < 192 {
		out := make([]byte, n)
		copy(out, sb)
		return out
	}
	maxCap := 1024 << s.chunks // 1 KiB -> 2 KiB -> 4 KiB -> 8 KiB
	if s.chunks < 3 {
		s.chunks++
	}
	capSz := hint
	if capSz > maxCap {
		capSz = maxCap
	}
	if capSz < n+8 {
		capSz = (n + 15) &^ 7
	}
	buf := make([]byte, capSz)
	copy(buf, sb)
	s.buf = buf
	s.off = (n + 7) &^ 7
	return buf[:n:n]
}

// allocScalarBytes reserves an 8-byte-aligned n-byte noscan slice from bytesSlab
// for packed numeric slices ([]int64, []int32, []float64, []float32, []bool).
func (s *bytesSlab) allocScalarBytes(n, hint int) unsafe.Pointer {
	if n <= 1024 && hint >= 384 {
		if len(s.buf)-s.off >= n {
			off := s.off
			p := unsafe.Pointer(&s.buf[off])
			if uintptr(p)&7 == 0 {
				s.off = (off + n + 7) &^ 7
				return p
			}
		}
		return s.allocScalarBytesSlow(n, hint)
	}
	return nil
}

//go:noinline
func (s *bytesSlab) allocScalarBytesSlow(n, hint int) unsafe.Pointer {
	maxCap := 1024 << s.chunks
	if s.chunks < 3 {
		s.chunks++
	}
	capSz := hint
	if capSz > maxCap {
		capSz = maxCap
	}
	if capSz < n+8 {
		capSz = (n + 15) &^ 7
	}
	buf := make([]byte, capSz)
	p := unsafe.Pointer(&buf[0])
	if uintptr(p)&7 != 0 {
		return nil
	}
	s.buf = buf
	s.off = (n + 7) &^ 7
	return p
}

// slabArrayType returns a lazily-cached reflect.Type for [4<<bucket]T (4, 8, 16, 32, or 64).
func (mi *MessageInfo) slabArrayType(bucket int) reflect.Type {
	if p := mi.slabTypes[bucket].Load(); p != nil {
		return *p
	}
	t := reflect.ArrayOf(4<<bucket, mi.elemType)
	mi.slabTypes[bucket].Store(&t)
	return t
}

func (mi *MessageInfo) allocRawSlab(bucket int) unsafe.Pointer {
	arrType := mi.slabArrayType(bucket)
	if canZeroAllocGt1024 && uintptr(4<<bucket)*mi.elemSize > 1024 {
		z := reflect.Zero(arrType).Interface()
		return (*ifaceHeader)(unsafe.Pointer(&z)).Data
	}
	return pointerOfValue(reflect.New(arrType)).p
}

// structSlabEntry is a compact 24-byte entry tracking bump allocation in a [cap]T slab.
type structSlabEntry struct {
	mi     *MessageInfo
	base   unsafe.Pointer // always points to element 0 of [cap]T
	idx    uint16
	cap    uint16
	bucket int8
	_      [3]byte
}

// decodeArena is a stack-allocated, per-Unmarshal bounded slab allocator.
// Every backing slab is a normal GC-managed object of strictly bounded size (<= 8 KiB).
type decodeArena struct {
	str          stringSlab
	bytes        bytesSlab
	maps         swissMapSlab
	aliasStrings bool
	lastIdx      uint8 // 1-based index into structs[0..15] (avoids self-pointer heap escape!)
	ptrBucket    uint8
	strBucket    uint8
	u64Bucket    uint8
	ptrOff       int
	ptrBuf       []pointer
	strOff       int
	strBuf       []string
	u64Off       int
	u64Buf       []uint64
	bytesHdrOff  int
	bytesHdrBuf  [][]byte
	nStruct      int
	structs      [16]structSlabEntry
	moreStructs  []structSlabEntry
}

func (a *decodeArena) allocU64Slot() *uint64 {
	if a == nil || a.str.hint < 128 {
		return new(uint64)
	}
	if a.u64Off >= len(a.u64Buf) {
		a.u64Buf = make([]uint64, 32) // 256 B noscan
		a.u64Off = 0
	}
	p := &a.u64Buf[a.u64Off]
	a.u64Off++
	return p
}

func (a *decodeArena) allocStrSlot() *string {
	if a == nil || a.str.hint < 128 {
		return new(string)
	}
	if a.strOff >= len(a.strBuf) {
		a.strBuf = make([]string, 32) // 512 B -> mallocgcSmallScanNoHeader!
		a.strOff = 0
	}
	p := &a.strBuf[a.strOff]
	a.strOff++
	return p
}

func (a *decodeArena) allocPtrSlot() *pointer {
	if a == nil || a.str.hint < 128 {
		return new(pointer)
	}
	if a.ptrOff >= len(a.ptrBuf) {
		a.ptrBuf = make([]pointer, 64) // 512 B -> mallocgcSmallScanNoHeader!
		a.ptrOff = 0
	}
	p := &a.ptrBuf[a.ptrOff]
	a.ptrOff++
	return p
}

func (a *decodeArena) allocBytesSlot() *[]byte {
	if a == nil || a.str.hint < 192 {
		return new([]byte)
	}
	if a.bytesHdrOff >= len(a.bytesHdrBuf) {
		a.bytesHdrBuf = make([][]byte, 16) // 384 B -> mallocgcSmallScanNoHeader!
		a.bytesHdrOff = 0
	}
	p := &a.bytesHdrBuf[a.bytesHdrOff]
	a.bytesHdrOff++
	return p
}

func (a *decodeArena) allocBytesSlice(n int) [][]byte {
	if a == nil || n > 8 || a.str.hint < 256 {
		return make([][]byte, 0, n)
	}
	if len(a.bytesHdrBuf)-a.bytesHdrOff < n {
		a.bytesHdrBuf = make([][]byte, 16) // 384 B -> mallocgcSmallScanNoHeader!
		a.bytesHdrOff = 0
	}
	off := a.bytesHdrOff
	a.bytesHdrOff = off + n
	return a.bytesHdrBuf[off : off : off+n]
}

func (a *decodeArena) allocStruct(cmi *MessageInfo) pointer {
	if a != nil && a.lastIdx != 0 {
		e := &a.structs[a.lastIdx-1]
		if e.mi == cmi && e.idx < e.cap {
			p := unsafe.Add(e.base, uintptr(e.idx)*cmi.elemSize)
			e.idx++
			return pointer{p: p}
		}
	}
	return a.allocStructSlow(cmi)
}

//go:noinline
func (a *decodeArena) allocStructSlow(cmi *MessageInfo) pointer {
	if a == nil || cmi.maxSlabBucket < 0 || a.str.hint < 512 || (a.str.hint < 1024 && cmi.elemSize > 96) {
		return pointerOfValue(reflect.New(cmi.elemType))
	}
	nInline := a.nStruct
	if nInline > len(a.structs) {
		nInline = len(a.structs)
	}
	for i := 0; i < nInline; i++ {
		e := &a.structs[i]
		if e.mi == cmi {
			a.lastIdx = uint8(i + 1)
			if e.idx < e.cap {
				p := unsafe.Add(e.base, uintptr(e.idx)*cmi.elemSize)
				e.idx++
				return pointer{p: p}
			}
			return a.refillStructSlab(e, cmi, 0)
		}
	}
	for i := range a.moreStructs {
		e := &a.moreStructs[i]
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
	initBucket := int8(0)
	if a.str.hint >= 8192 && cmi.maxSlabBucket >= 1 {
		initBucket = 1
	}
	var e *structSlabEntry
	if a.nStruct < len(a.structs) {
		idx := a.nStruct
		e = &a.structs[idx]
		a.nStruct++
		a.lastIdx = uint8(idx + 1)
	} else {
		if a.moreStructs == nil {
			a.moreStructs = make([]structSlabEntry, 0, 12)
		}
		a.moreStructs = append(a.moreStructs, structSlabEntry{})
		e = &a.moreStructs[len(a.moreStructs)-1]
		a.nStruct++
	}
	e.mi = cmi
	e.bucket = initBucket
	if a.str.hint >= 2048 && cmi.elemSize <= 256 {
		return a.refillStructSlab(e, cmi, 0)
	}
	return pointerOfValue(reflect.New(cmi.elemType))
}

//go:noinline
func (a *decodeArena) refillStructSlab(e *structSlabEntry, cmi *MessageInfo, rem int) pointer {
	if rem == 1 && a.str.hint < 4096 {
		return pointerOfValue(reflect.New(cmi.elemType))
	}
	if rem > 0 && rem <= 2 && cmi.elemSize >= 128 && a.str.hint < 4096 {
		return pointerOfValue(reflect.New(cmi.elemType))
	}
	b := e.bucket
	if b > cmi.maxSlabBucket {
		b = cmi.maxSlabBucket
	}
	if rem > 0 && rem < (4<<b) && a.str.hint < 4096 {
		b = 0
		for b < cmi.maxSlabBucket && (4<<b) < rem {
			b++
		}
	}
	if a.str.hint >= 4096 {
		for b < cmi.maxSlabBucket && uintptr(4<<b)*cmi.elemSize <= 1024 && (rem == 0 || rem >= (4<<b)) {
			b++
		}
	}
	n := uint16(4 << b)
	base := cmi.allocRawSlab(int(b))
	e.base = base
	e.idx = 1
	e.cap = n
	if (rem == 0 || rem >= int(n)) && e.bucket < cmi.maxSlabBucket {
		e.bucket++
	}
	return pointer{p: base}
}

func (a *decodeArena) getStructSlab(cmi *MessageInfo, count int) *structSlabEntry {
	if (a.str.hint < 512 && count <= 2) || (count == 2 && cmi.elemSize > 128 && a.str.hint < 2048) {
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
	nInline := a.nStruct
	if nInline > len(a.structs) {
		nInline = len(a.structs)
	}
	for i := 0; i < nInline; i++ {
		e := &a.structs[i]
		if e.mi == cmi {
			if e.bucket < target {
				e.bucket = target
			}
			return e
		}
	}
	for i := range a.moreStructs {
		e := &a.moreStructs[i]
		if e.mi == cmi {
			if e.bucket < target {
				e.bucket = target
			}
			return e
		}
	}
	var e *structSlabEntry
	if a.nStruct < len(a.structs) {
		e = &a.structs[a.nStruct]
		a.nStruct++
	} else {
		if a.moreStructs == nil {
			a.moreStructs = make([]structSlabEntry, 0, 12)
		}
		a.moreStructs = append(a.moreStructs, structSlabEntry{})
		e = &a.moreStructs[len(a.moreStructs)-1]
		a.nStruct++
	}
	if count <= 1 && a.str.hint < 2048 {
		e.mi = cmi
		return nil
	}
	e.mi = cmi
	e.bucket = target
	return e
}

func (a *decodeArena) allocPtrSlice(n int) []pointer {
	if a == nil || n > 16 || a.str.hint < 384 {
		return make([]pointer, 0, n)
	}
	if len(a.ptrBuf)-a.ptrOff < n {
		sz := 64 // 512 B -> mallocgcSmallScanNoHeader!
		if a.str.hint < 4096 && a.ptrBucket == 0 {
			sz = 16
			a.ptrBucket = 1
		}
		a.ptrBuf = make([]pointer, sz)
		a.ptrOff = 0
	}
	off := a.ptrOff
	a.ptrOff = off + n
	return a.ptrBuf[off : off : off+n]
}

func (a *decodeArena) allocStrSlice(n int) []string {
	if a == nil || n > 16 || a.str.hint < 384 {
		return make([]string, 0, n)
	}
	if len(a.strBuf)-a.strOff < n {
		sz := 32 // 512 B -> mallocgcSmallScanNoHeader!
		if a.str.hint < 4096 && a.strBucket == 0 {
			sz = 16
			a.strBucket = 1
		}
		a.strBuf = make([]string, sz)
		a.strOff = 0
	}
	off := a.strOff
	a.strOff = off + n
	return a.strBuf[off : off : off+n]
}

// countPackedVarints counts bytes with MSB==0 in vb using 4x8-byte unrolled SWAR batching.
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

func decodePackedInt32(dst []int32, vb []byte) bool {
	for idx := range dst {
		if len(vb) >= 1 && vb[0] < 0x80 {
			dst[idx] = int32(vb[0])
			vb = vb[1:]
			continue
		}
		if len(vb) >= 2 && vb[1] < 0x80 {
			dst[idx] = int32(uint32(vb[0]&0x7f) | uint32(vb[1])<<7)
			vb = vb[2:]
			continue
		}
		v, n := protowire.ConsumeVarint(vb)
		if n < 0 {
			return false
		}
		dst[idx] = int32(v)
		vb = vb[n:]
	}
	return len(vb) == 0
}

func decodePackedSint32(dst []int32, vb []byte) bool {
	for idx := range dst {
		if len(vb) >= 1 && vb[0] < 0x80 {
			u := uint64(vb[0])
			dst[idx] = int32((u >> 1) ^ uint64(-int64(u&1)))
			vb = vb[1:]
			continue
		}
		v, n := protowire.ConsumeVarint(vb)
		if n < 0 {
			return false
		}
		dst[idx] = int32(protowire.DecodeZigZag(v & math.MaxUint32))
		vb = vb[n:]
	}
	return len(vb) == 0
}

func decodePackedSint64(dst []int64, vb []byte) bool {
	for idx := range dst {
		if len(vb) >= 1 && vb[0] < 0x80 {
			u := uint64(vb[0])
			dst[idx] = int64((u >> 1) ^ uint64(-int64(u&1)))
			vb = vb[1:]
			continue
		}
		v, n := protowire.ConsumeVarint(vb)
		if n < 0 {
			return false
		}
		dst[idx] = protowire.DecodeZigZag(v)
		vb = vb[n:]
	}
	return len(vb) == 0
}

func decodePackedBool(dst []bool, vb []byte) bool {
	for idx := range dst {
		if len(vb) >= 1 && vb[0] < 0x80 {
			dst[idx] = vb[0] != 0
			vb = vb[1:]
			continue
		}
		v, n := protowire.ConsumeVarint(vb)
		if n < 0 {
			return false
		}
		dst[idx] = v != 0
		vb = vb[n:]
	}
	return len(vb) == 0
}

// consumeLenPrefixSlow decodes a multi-byte length-delimited varint prefix,
// enforcing upstream protowire.ConsumeBytes invariants (<= 5 varint bytes and <= math.MaxInt32).
func consumeLenPrefixSlow(b []byte) (uint64, int) {
	v, n := protowire.ConsumeVarint(b)
	if n < 0 || n > 5 || v > math.MaxInt32 {
		return 0, -1
	}
	return v, n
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
			l, n = consumeLenPrefixSlow(b[i:])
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

func countConsecutiveLenDelim2B(b []byte, wt16 uint16) int {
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
			l, n = consumeLenPrefixSlow(b[i:])
			if n < 0 {
				return count
			}
			i += uint(n)
		}
		if l > uint64(blen-i) {
			return count
		}
		i += uint(l)
		if i+2 > blen || binary.LittleEndian.Uint16(b[i:]) != wt16 {
			return count
		}
		i += 2
		count++
	}
	return count
}

var errSizeMismatch = errors.New("size mismatch")
var errFallbackTwoPass = errors.New("fallback two pass")

func classifyOneofVariantOp(fd protoreflect.FieldDescriptor, ot reflect.Type, childMI *MessageInfo) fastOp {
	if ot == nil || ot.Kind() != reflect.Struct || ot.NumField() != 1 || ot.Field(0).Offset != 0 {
		return opFallback
	}
	if fd.Cardinality() == protoreflect.Required {
		return opFallback
	}
	ft := ot.Field(0).Type
	switch fd.Kind() {
	case protoreflect.BoolKind:
		if ft.Kind() == reflect.Bool && ot.Size() <= 8 {
			return opOneofBool
		}
	case protoreflect.EnumKind, protoreflect.Int32Kind:
		if ft.Kind() == reflect.Int32 && ot.Size() <= 8 {
			return opOneofInt32
		}
	case protoreflect.Sint32Kind:
		if ft.Kind() == reflect.Int32 && ot.Size() <= 8 {
			return opOneofSint32
		}
	case protoreflect.Uint32Kind:
		if ft.Kind() == reflect.Uint32 && ot.Size() <= 8 {
			return opOneofUint32
		}
	case protoreflect.Int64Kind:
		if ft.Kind() == reflect.Int64 && ot.Size() == 8 {
			return opOneofInt64
		}
	case protoreflect.Sint64Kind:
		if ft.Kind() == reflect.Int64 && ot.Size() == 8 {
			return opOneofSint64
		}
	case protoreflect.Uint64Kind:
		if ft.Kind() == reflect.Uint64 && ot.Size() == 8 {
			return opOneofUint64
		}
	case protoreflect.Sfixed32Kind, protoreflect.Fixed32Kind, protoreflect.FloatKind:
		if (ft.Kind() == reflect.Uint32 || ft.Kind() == reflect.Int32 || ft.Kind() == reflect.Float32) && ot.Size() == 4 {
			return opOneofFixed32
		}
	case protoreflect.Sfixed64Kind, protoreflect.Fixed64Kind, protoreflect.DoubleKind:
		if (ft.Kind() == reflect.Uint64 || ft.Kind() == reflect.Int64 || ft.Kind() == reflect.Float64) && ot.Size() == 8 {
			return opOneofFixed64
		}
	case protoreflect.StringKind:
		if ft == typeString && ot.Size() == unsafe.Sizeof("") {
			if strs.EnforceUTF8(fd) {
				return opOneofStringUTF8
			}
			return opOneofString
		}
	case protoreflect.BytesKind:
		if ft == typeBytes && ot.Size() == unsafe.Sizeof([]byte(nil)) {
			return opOneofBytes
		}
	case protoreflect.MessageKind:
		if childMI != nil && ft.Kind() == reflect.Ptr && ft == childMI.GoReflectType && ot.Size() == unsafe.Sizeof(uintptr(0)) {
			return opOneofMessage
		}
	}
	return opFallback
}

func classifyFastOp(fd protoreflect.FieldDescriptor, cf *coderFieldInfo) fastOp {
	ft := cf.ft
	childMI := cf.mi
	if ft == nil || cf.offset > fastWordMaxOffset || cf.isRequired {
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
		if canDirectMapStringPtr() &&
			childMI != nil &&
			!needsInitCheck(childMI.Desc) &&
			fd.MapKey().Kind() == protoreflect.StringKind &&
			fd.MapValue().Kind() == protoreflect.MessageKind &&
			ft.Kind() == reflect.Map &&
			ft.Key() == typeString &&
			ft.Elem() == childMI.GoReflectType {
			if strs.EnforceUTF8(fd.MapKey()) {
				return opMapStringMessageUTF8
			}
			return opMapStringMessageNoUTF8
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
			if childMI != nil && et == childMI.GoReflectType {
				return opMessageSlice
			}
		case protoreflect.StringKind:
			if et == typeString {
				if strs.EnforceUTF8(fd) {
					return opStringSliceUTF8
				}
				return opStringSlice
			}
		case protoreflect.BytesKind:
			if et == typeBytes {
				return opBytesSlice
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
			if et.Kind() == reflect.Int64 {
				if fd.IsPacked() {
					return opInt64PackedSlice
				}
				return opInt64Slice
			}
		case protoreflect.Uint64Kind:
			if et.Kind() == reflect.Uint64 {
				if fd.IsPacked() {
					return opUint64PackedSlice
				}
				return opUint64Slice
			}
		case protoreflect.Sint64Kind:
			if fd.IsPacked() && et.Kind() == reflect.Int64 {
				return opSint64PackedSlice
			}
		case protoreflect.Int32Kind, protoreflect.EnumKind:
			if et.Kind() == reflect.Int32 && et.Size() == 4 {
				if fd.IsPacked() {
					return opInt32PackedSlice
				}
				return opInt32Slice
			}
		case protoreflect.Uint32Kind:
			if et.Kind() == reflect.Uint32 {
				if fd.IsPacked() {
					return opUint32PackedSlice
				}
				return opUint32Slice
			}
		case protoreflect.Sint32Kind:
			if fd.IsPacked() && et.Kind() == reflect.Int32 {
				return opSint32PackedSlice
			}
		case protoreflect.BoolKind:
			if fd.IsPacked() && et.Kind() == reflect.Bool {
				return opBoolPackedSlice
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
			if ft == typeString {
				if strs.EnforceUTF8(fd) {
					return opStringNoZeroUTF8
				}
				return opStringNoZero
			}
		case protoreflect.BytesKind:
			if ft == typeBytes {
				return opBytesNoZero
			}
		}

	case fd.HasPresence() && cf.presenceIndex == noPresence:
		// Open-API Proto2 optional & Proto3 synthetic-oneof optional fields (*T and []byte).
		if fd.Kind() == protoreflect.BytesKind {
			if ft == typeBytes {
				return opBytesPresence
			}
			return opFallback
		}
		if ft.Kind() != reflect.Ptr {
			return opFallback
		}
		et := ft.Elem()
		switch fd.Kind() {
		case protoreflect.BoolKind:
			if et.Kind() == reflect.Bool {
				return opPtrBool
			}
		case protoreflect.EnumKind, protoreflect.Int32Kind:
			if et.Kind() == reflect.Int32 && et.Size() == 4 {
				return opPtrInt32
			}
		case protoreflect.Sint32Kind:
			if et.Kind() == reflect.Int32 {
				return opPtrSint32
			}
		case protoreflect.Uint32Kind:
			if et.Kind() == reflect.Uint32 {
				return opPtrUint32
			}
		case protoreflect.Int64Kind:
			if et.Kind() == reflect.Int64 {
				return opPtrInt64
			}
		case protoreflect.Sint64Kind:
			if et.Kind() == reflect.Int64 {
				return opPtrSint64
			}
		case protoreflect.Uint64Kind:
			if et.Kind() == reflect.Uint64 {
				return opPtrUint64
			}
		case protoreflect.Sfixed32Kind, protoreflect.Fixed32Kind, protoreflect.FloatKind:
			if (et.Kind() == reflect.Uint32 || et.Kind() == reflect.Int32 || et.Kind() == reflect.Float32) && et.Size() == 4 {
				return opPtrFixed32
			}
		case protoreflect.Sfixed64Kind, protoreflect.Fixed64Kind, protoreflect.DoubleKind:
			if (et.Kind() == reflect.Uint64 || et.Kind() == reflect.Int64 || et.Kind() == reflect.Float64) && et.Size() == 8 {
				return opPtrFixed64
			}
		case protoreflect.StringKind:
			if et == typeString {
				if strs.EnforceUTF8(fd) {
					return opPtrStringUTF8
				}
				return opPtrString
			}
		}
	}
	return opFallback
}

func (mi *MessageInfo) initFastTables(si structInfo) {
	mi.maxSlabBucket = -1
	if mi.GoReflectType != nil && mi.GoReflectType.Kind() == reflect.Ptr {
		mi.elemType = mi.GoReflectType.Elem()
		mi.elemSliceType = reflect.SliceOf(mi.elemType)
		mi.elemSize = mi.elemType.Size()
		if mi.elemSize > 0 {
			for b := int8(0); b < 5; b++ {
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

	// Prebuild oneof variant tables keyed by OneofDescriptor index and FieldNumber.
	var oneofByField map[protoreflect.FieldNumber]*oneofVariant
	var oneofTabs map[int][]oneofVariant
	if oneofs := mi.Desc.Oneofs(); oneofs.Len() > 0 && si.oneofWrappersByNumber != nil {
		for i := 0; i < oneofs.Len(); i++ {
			od := oneofs.Get(i)
			if od.IsSynthetic() {
				continue
			}
			fs, ok := si.oneofsByName[od.Name()]
			if !ok || fs.Type == nil || offsetOf(fs) > fastWordMaxOffset {
				continue
			}
			if oneofByField == nil {
				oneofByField = make(map[protoreflect.FieldNumber]*oneofVariant)
				oneofTabs = make(map[int][]oneofVariant)
			}
			ofFields := od.Fields()
			variants := make([]oneofVariant, 0, ofFields.Len())
			for j := 0; j < ofFields.Len(); j++ {
				fd := ofFields.Get(j)
				num := fd.Number()
				ot := si.oneofWrappersByNumber[num]
				origCF := mi.coderFields[num]
				if ot == nil || origCF == nil {
					variants = nil
					break
				}
				vcf := *origCF
				vcf.ft = ot.Field(0).Type
				vcf.mi, vcf.funcs = fieldCoder(fd, vcf.ft)

				sampleIfacePtr := reflect.New(fs.Type)
				sampleIfacePtr.Elem().Set(reflect.New(ot))
				itab := pointerOfValue(sampleIfacePtr).asIfaceHeader().Type

				vOp := classifyOneofVariantOp(fd, ot, vcf.mi)
				var vfl uint8
				if vcf.funcs.isInit != nil {
					vfl |= auxFlagHasInitCheck
				}
				variants = append(variants, oneofVariant{
					itab:    itab,
					wiretag: uint32(vcf.wiretag),
					wt16:    encodeWireTag16(vcf.wiretag, vcf.tagsize),
					tagsize: uint8(vcf.tagsize),
					flags:   vfl,
					op:      vOp,
					mi:      vcf.mi,
					ot:      ot,
					cf:      &vcf,
				})
			}
			if variants != nil {
				oneofTabs[od.Index()] = variants
				for j := range variants {
					oneofByField[variants[j].cf.num] = &variants[j]
				}
			}
		}
	}

	strFieldScore := 0
	needsArena := false
	var aux []fastAuxEntry
	addAux := func(entry fastAuxEntry) (uint16, bool) {
		if len(aux) >= math.MaxUint16 {
			return 0, false
		}
		idx := uint16(len(aux))
		aux = append(aux, entry)
		return idx, true
	}

	marshalOps := make([]uint64, 0, len(mi.orderedCoderFields))
	type numberedOp struct {
		num protowire.Number
		w   uint64
	}
	unmarshalList := make([]numberedOp, 0, len(mi.orderedCoderFields))

	for _, cf := range mi.orderedCoderFields {
		fd := fields.ByNumber(cf.num)
		isRealOneof := fd != nil && fd.ContainingOneof() != nil && !fd.ContainingOneof().IsSynthetic()
		wt16 := encodeWireTag16(cf.wiretag, cf.tagsize)
		hasPres := cf.presenceIndex != noPresence
		var afl uint8
		if cf.funcs.isInit != nil {
			afl |= auxFlagHasInitCheck
		}
		if cf.isPointer {
			afl |= auxFlagIsPointer
		}
		if cf.isLazy {
			afl |= auxFlagIsLazy
		}
		hasSpecial := afl&(auxFlagHasInitCheck|auxFlagIsLazy) != 0 || cf.isRequired

		if isRealOneof {
			ov := oneofByField[cf.num]
			if ov != nil {
				needsArena = true
				switch ov.op {
				case opOneofStringUTF8, opOneofString:
					strFieldScore++
				case opOneofMessage:
					strFieldScore += 2
				}
				// Marshal/Size entry: only emit once for the primary oneof slot.
				if cf.funcs.marshal != nil {
					tab := oneofTabs[fd.ContainingOneof().Index()]
					auxIdx, ok := addAux(fastAuxEntry{
						cf:       cf,
						oneofTab: tab,
						wiretag:  uint32(cf.wiretag),
						tagsize:  uint8(cf.tagsize),
						flags:    afl,
					})
					if !ok {
						return
					}
					marshalOps = append(marshalOps, makeFastOpWord(opOneof, wt16, uint32(cf.offset), false, hasSpecial, auxIdx))
				}
				// Unmarshal entry for this specific variant field number.
				uOp := ov.op
				uAuxIdx, ok := addAux(fastAuxEntry{
					mi:       ov.mi,
					cf:       cf,
					oneofVar: ov,
					wiretag:  ov.wiretag,
					tagsize:  ov.tagsize,
					flags:    ov.flags,
				})
				if !ok {
					return
				}
				unmarshalList = append(unmarshalList, numberedOp{
					num: cf.num,
					w:   makeFastOpWord(uOp, ov.wt16, uint32(cf.offset), false, ov.flags&auxFlagHasInitCheck != 0, uAuxIdx),
				})
				continue
			}
			// Fallback oneof.
			needsArena = true
			auxIdx, ok := addAux(fastAuxEntry{
				cf:      cf,
				wiretag: uint32(cf.wiretag),
				tagsize: uint8(cf.tagsize),
				flags:   afl,
			})
			if !ok {
				return
			}
			fw := makeFastOpWord(opFallback, wt16, uint32(cf.offset), hasPres, hasSpecial, auxIdx)
			if cf.funcs.marshal != nil || cf.funcs.size != nil {
				marshalOps = append(marshalOps, fw)
			}
			unmarshalList = append(unmarshalList, numberedOp{num: cf.num, w: fw})
			continue
		}

		var op fastOp
		if fd != nil {
			op = classifyFastOp(fd, cf)
		}
		if cf.funcs.marshal == nil || cf.funcs.size == nil || cf.funcs.unmarshal == nil {
			op = opFallback
		}
		switch op {
		case opStringNoZeroUTF8, opStringNoZero:
			strFieldScore++
		case opPtrStringUTF8, opPtrString:
			strFieldScore++
			needsArena = true
		case opPtrBool, opPtrInt32, opPtrSint32, opPtrUint32, opPtrInt64, opPtrSint64, opPtrUint64, opPtrFixed32, opPtrFixed64:
			needsArena = true
		case opBytesNoZero, opBytesPresence, opBytesSlice:
			needsArena = true
		case opStringSliceUTF8, opStringSlice:
			strFieldScore += 2
		case opMapStringStringUTF8, opMapStringStringNoUTF8, opMapStringInt64UTF8, opMapStringInt64NoUTF8:
			strFieldScore += 2
		case opMapStringMessageUTF8, opMapStringMessageNoUTF8:
			strFieldScore += 2
			needsArena = true
		case opMessage, opMessageSlice, opOpaqueMessageSlice:
			strFieldScore += 2
			needsArena = true
		case opFallback:
			needsArena = true
		}

		var auxIdx uint16
		needAux := op == opFallback ||
			op == opMessage ||
			op == opMessageSlice ||
			op == opOpaqueMessageSlice ||
			op == opMapStringMessageUTF8 ||
			op == opMapStringMessageNoUTF8 ||
			wt16 == 0 ||
			hasPres ||
			hasSpecial
		if needAux {
			var ok bool
			auxIdx, ok = addAux(fastAuxEntry{
				mi:      cf.mi,
				cf:      cf,
				wiretag: uint32(cf.wiretag),
				tagsize: uint8(cf.tagsize),
				flags:   afl,
			})
			if !ok {
				return
			}
		}
		w := makeFastOpWord(op, wt16, uint32(cf.offset), hasPres, hasSpecial, auxIdx)
		marshalOps = append(marshalOps, w)
		unmarshalList = append(unmarshalList, numberedOp{num: cf.num, w: w})
	}

	sort.Slice(unmarshalList, func(i, j int) bool {
		return unmarshalList[i].num < unmarshalList[j].num
	})
	unmarshalOps := make([]uint64, len(unmarshalList))
	var maxDense protowire.Number
	for i, item := range unmarshalList {
		unmarshalOps[i] = item.w
		if item.num <= 512 || int(item.num) <= 4*(i+1) {
			maxDense = item.num
		}
	}
	var denseIdx []uint16
	if maxDense > 0 && len(unmarshalOps) < math.MaxUint16 {
		denseIdx = make([]uint16, int(maxDense)+1)
		for i, item := range unmarshalList {
			if item.num <= maxDense {
				denseIdx[item.num] = uint16(i + 1)
			}
		}
	}

	mi.fastOps = marshalOps
	mi.unmarshalOps = unmarshalOps
	mi.denseIdx = denseIdx
	mi.fastAux = aux
	mi.canFastVM = !hasPresOrLazy
	mi.canFastBackward = !mi.extensionOffset.IsValid() && mi.sizecacheOffset.IsValid()
	mi.hasMultiStrings = strFieldScore >= 2
	mi.needsArena = needsArena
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
}

func sizeVarintFast(x uint64) int {
	return int(9*uint32(bits.Len64(x))+64) / 64
}

func (mi *MessageInfo) sizePointerFast(p pointer, opts marshalOptions) (size int) {
	if mi.extensionOffset.IsValid() {
		e := p.Apply(mi.extensionOffset).Extensions()
		size += mi.sizeExtensions(e, opts)
	}
	base := p.p
	ops := mi.fastOps
	aux := mi.fastAux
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
	for i := range ops {
		w := ops[i]
		fp := unsafe.Add(base, uintptr((w>>24)&fastWordMaxOffset))
		switch (w >> fastZeroSkipShift) & 3 {
		case fastZeroSkipWord0:
			if *(*uint64)(fp) == 0 {
				continue
			}
		case fastZeroSkipWord1:
			if *(*uintptr)(unsafe.Add(fp, unsafe.Sizeof(uintptr(0)))) == 0 {
				continue
			}
		case fastZeroSkipU32:
			if *(*uint32)(fp) == 0 {
				continue
			}
		}
		if w&fastWordHasPresence != 0 {
			ae := &aux[w>>48]
			if !pres.PresentInCache(ae.cf.presenceIndex, &presElem, &presWord) {
				continue
			}
			if ae.flags&auxFlagIsLazy != 0 && lazy != nil && *lazy != nil && (pointer{p: fp}).AtomicGetPointer().IsNil() {
				if lazyFields(opts) {
					size += (*lazy).SizeField(uint32(ae.cf.num))
					continue
				}
				mi.lazyUnmarshal(p, ae.cf.num)
			}
		}
		wt16 := uint16(w >> 8)
		switch fastOp(w) {
		case opStringNoZeroUTF8, opStringNoZero:
			v := *(*string)(fp)
			if lv := len(v); lv > 0 {
				ts := tagSizeFromWord(wt16, aux, w)
				if lv < 0x80 {
					size += ts + 1 + lv
				} else {
					size += ts + sizeVarintFast(uint64(lv)) + lv
				}
			}
		case opInt64NoZero, opUint64NoZero:
			v := *(*uint64)(fp)
			if v != 0 {
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(v)
			}
		case opInt32NoZero:
			v := *(*int32)(fp)
			if v != 0 {
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(v))
			}
		case opUint32NoZero:
			v := *(*uint32)(fp)
			if v != 0 {
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(v))
			}
		case opBoolNoZero:
			if *(*bool)(fp) {
				size += tagSizeFromWord(wt16, aux, w) + 1
			}
		case opDoubleNoZero, opFixed64NoZero, opSfixed64NoZero:
			if *(*uint64)(fp) != 0 {
				size += tagSizeFromWord(wt16, aux, w) + 8
			}
		case opFloatNoZero, opFixed32NoZero, opSfixed32NoZero:
			if *(*uint32)(fp) != 0 {
				size += tagSizeFromWord(wt16, aux, w) + 4
			}
		case opSint32NoZero:
			v := *(*int32)(fp)
			if v != 0 {
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(protowire.EncodeZigZag(int64(v)))
			}
		case opSint64NoZero:
			v := *(*int64)(fp)
			if v != 0 {
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(protowire.EncodeZigZag(v))
			}
		case opBytesNoZero:
			v := *(*[]byte)(fp)
			if len(v) > 0 {
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(len(v))) + len(v)
			}

		case opPtrBool:
			if vp := *(*unsafe.Pointer)(fp); vp != nil {
				size += tagSizeFromWord(wt16, aux, w) + 1
			}
		case opPtrInt32:
			if vp := (*int32)(*(*unsafe.Pointer)(fp)); vp != nil {
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(*vp))
			}
		case opPtrSint32:
			if vp := (*int32)(*(*unsafe.Pointer)(fp)); vp != nil {
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(protowire.EncodeZigZag(int64(*vp)))
			}
		case opPtrUint32:
			if vp := (*uint32)(*(*unsafe.Pointer)(fp)); vp != nil {
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(*vp))
			}
		case opPtrInt64, opPtrUint64:
			if vp := (*uint64)(*(*unsafe.Pointer)(fp)); vp != nil {
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(*vp)
			}
		case opPtrSint64:
			if vp := (*int64)(*(*unsafe.Pointer)(fp)); vp != nil {
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(protowire.EncodeZigZag(*vp))
			}
		case opPtrFixed32:
			if *(*unsafe.Pointer)(fp) != nil {
				size += tagSizeFromWord(wt16, aux, w) + 4
			}
		case opPtrFixed64:
			if *(*unsafe.Pointer)(fp) != nil {
				size += tagSizeFromWord(wt16, aux, w) + 8
			}
		case opPtrStringUTF8, opPtrString:
			if vp := (*string)(*(*unsafe.Pointer)(fp)); vp != nil {
				lv := len(*vp)
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(lv)) + lv
			}
		case opBytesPresence:
			if *(*unsafe.Pointer)(fp) != nil {
				lv := len(*(*[]byte)(fp))
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(lv)) + lv
			}

		case opMessage:
			ae := &aux[w>>48]
			var cp unsafe.Pointer
			if ae.flags&auxFlagIsLazy != 0 {
				cp = pointer{p: fp}.AtomicGetPointer().p
			} else {
				cp = *(*unsafe.Pointer)(fp)
			}
			if cp != nil {
				cs := ae.mi.sizePointer(pointer{p: cp}, opts)
				size += int(ae.tagsize) + sizeVarintFast(uint64(cs)) + cs
			} else if w&fastWordHasPresence != 0 {
				size += int(ae.tagsize) + 1
			}
		case opMessageSlice, opOpaqueMessageSlice:
			ae := &aux[w>>48]
			var s []pointer
			if fastOp(w) == opOpaqueMessageSlice {
				var sp unsafe.Pointer
				if ae.flags&auxFlagIsLazy != 0 {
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
			ts := int(ae.tagsize)
			cmi := ae.mi
			for _, v := range s {
				cs := cmi.sizePointer(v, opts)
				size += ts + sizeVarintFast(uint64(cs)) + cs
			}
		case opStringSliceUTF8, opStringSlice:
			s := *(*[]string)(fp)
			if len(s) > 0 {
				ts := tagSizeFromWord(wt16, aux, w)
				for _, v := range s {
					if lv := len(v); lv < 0x80 {
						size += ts + 1 + lv
					} else {
						size += ts + sizeVarintFast(uint64(lv)) + lv
					}
				}
			}
		case opBytesSlice:
			s := *(*[][]byte)(fp)
			if len(s) > 0 {
				ts := tagSizeFromWord(wt16, aux, w)
				for _, v := range s {
					lv := len(v)
					size += ts + sizeVarintFast(uint64(lv)) + lv
				}
			}
		case opMapStringStringUTF8, opMapStringStringNoUTF8:
			m := *(*map[string]string)(fp)
			if len(m) > 0 {
				ts := tagSizeFromWord(wt16, aux, w)
				ts5 := ts + 5
				if g, mask, mode := swissStrStrGroup(fp); mode != 0 {
					for ; mask != 0; mask &= mask - 1 {
						k, v := swissStrStrAt(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
						lk, lv := len(k), len(v)
						if lk+lv < 124 {
							size += ts5 + lk + lv
						} else {
							es := 1 + sizeVarintFast(uint64(lk)) + lk + 1 + sizeVarintFast(uint64(lv)) + lv
							size += ts + sizeVarintFast(uint64(es)) + es
						}
					}
				} else if dirPtr, dirLen, mode := swissStrStrTables(fp); mode != 0 {
					const groupSize = uintptr(unsafe.Sizeof(swissStrStrGroupMem{}))
					var lastTab *swissTable
					for ti := 0; ti < dirLen; ti++ {
						t := swissTableAt(dirPtr, ti)
						if t == nil || t == lastTab || t.used == 0 {
							continue
						}
						lastTab = t
						for gi := uint64(0); gi <= t.lengthMask; gi++ {
							g := unsafe.Add(t.groupsData, uintptr(gi)*groupSize)
							for mask := (^(*(*uint64)(g))) & 0x8080808080808080; mask != 0; mask &= mask - 1 {
								k, v := swissStrStrAt(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
								lk, lv := len(k), len(v)
								if lk+lv < 124 {
									size += ts5 + lk + lv
								} else {
									es := 1 + sizeVarintFast(uint64(lk)) + lk + 1 + sizeVarintFast(uint64(lv)) + lv
									size += ts + sizeVarintFast(uint64(es)) + es
								}
							}
						}
					}
				} else {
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
			}
		case opMapStringInt64UTF8, opMapStringInt64NoUTF8:
			m := *(*map[string]int64)(fp)
			if len(m) > 0 {
				ts := tagSizeFromWord(wt16, aux, w)
				if g, mask, mode := swissStrI64Group(fp); mode != 0 {
					for ; mask != 0; mask &= mask - 1 {
						k, v := swissStrI64At(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
						es := 1 + sizeVarintFast(uint64(len(k))) + len(k) + 1 + sizeVarintFast(uint64(v))
						size += ts + sizeVarintFast(uint64(es)) + es
					}
				} else if dirPtr, dirLen, mode := swissStrI64Tables(fp); mode != 0 {
					const groupSize = uintptr(unsafe.Sizeof(swissStrI64GroupMem{}))
					var lastTab *swissTable
					for ti := 0; ti < dirLen; ti++ {
						t := swissTableAt(dirPtr, ti)
						if t == nil || t == lastTab || t.used == 0 {
							continue
						}
						lastTab = t
						for gi := uint64(0); gi <= t.lengthMask; gi++ {
							g := unsafe.Add(t.groupsData, uintptr(gi)*groupSize)
							for mask := (^(*(*uint64)(g))) & 0x8080808080808080; mask != 0; mask &= mask - 1 {
								k, v := swissStrI64At(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
								es := 1 + sizeVarintFast(uint64(len(k))) + len(k) + 1 + sizeVarintFast(uint64(v))
								size += ts + sizeVarintFast(uint64(es)) + es
							}
						}
					}
				} else {
					for k, v := range m {
						es := 1 + sizeVarintFast(uint64(len(k))) + len(k) + 1 + sizeVarintFast(uint64(v))
						size += ts + sizeVarintFast(uint64(es)) + es
					}
				}
			}
		case opMapStringMessageUTF8, opMapStringMessageNoUTF8:
			m := *(*map[string]unsafe.Pointer)(fp)
			if len(m) > 0 {
				ae := &aux[w>>48]
				ts := int(ae.tagsize)
				cmi := ae.mi
				if g, mask, mode := swissStrPtrGroup(fp); mode != 0 {
					for ; mask != 0; mask &= mask - 1 {
						k, vp := swissStrPtrAt(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
						cs := cmi.sizePointer(pointer{p: vp}, opts)
						es := 1 + sizeVarintFast(uint64(len(k))) + len(k) + 1 + sizeVarintFast(uint64(cs)) + cs
						size += ts + sizeVarintFast(uint64(es)) + es
					}
				} else if dirPtr, dirLen, mode := swissStrPtrTables(fp); mode != 0 {
					const groupSize = uintptr(unsafe.Sizeof(swissStrPtrGroupMem{}))
					var lastTab *swissTable
					for ti := 0; ti < dirLen; ti++ {
						t := swissTableAt(dirPtr, ti)
						if t == nil || t == lastTab || t.used == 0 {
							continue
						}
						lastTab = t
						for gi := uint64(0); gi <= t.lengthMask; gi++ {
							g := unsafe.Add(t.groupsData, uintptr(gi)*groupSize)
							for mask := (^(*(*uint64)(g))) & 0x8080808080808080; mask != 0; mask &= mask - 1 {
								k, vp := swissStrPtrAt(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
								cs := cmi.sizePointer(pointer{p: vp}, opts)
								es := 1 + sizeVarintFast(uint64(len(k))) + len(k) + 1 + sizeVarintFast(uint64(cs)) + cs
								size += ts + sizeVarintFast(uint64(es)) + es
							}
						}
					}
				} else {
					for k, vp := range m {
						cs := cmi.sizePointer(pointer{p: vp}, opts)
						es := 1 + sizeVarintFast(uint64(len(k))) + len(k) + 1 + sizeVarintFast(uint64(cs)) + cs
						size += ts + sizeVarintFast(uint64(es)) + es
					}
				}
			}
		case opDoublePackedSlice, opFixed64PackedSlice, opSfixed64PackedSlice:
			s := *(*[]uint64)(fp)
			if len(s) > 0 {
				nb := len(s) * 8
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(nb)) + nb
			}
		case opFloatPackedSlice, opFixed32PackedSlice, opSfixed32PackedSlice:
			s := *(*[]uint32)(fp)
			if len(s) > 0 {
				nb := len(s) * 4
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(nb)) + nb
			}
		case opBoolPackedSlice:
			s := *(*[]bool)(fp)
			if len(s) > 0 {
				nb := len(s)
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(nb)) + nb
			}
		case opInt64PackedSlice, opUint64PackedSlice:
			s := *(*[]int64)(fp)
			if len(s) > 0 {
				nb := 0
				for _, v := range s {
					nb += sizeVarintFast(uint64(v))
				}
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(nb)) + nb
			}
		case opSint64PackedSlice:
			s := *(*[]int64)(fp)
			if len(s) > 0 {
				nb := 0
				for _, v := range s {
					nb += sizeVarintFast(protowire.EncodeZigZag(v))
				}
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(nb)) + nb
			}
		case opInt32PackedSlice:
			s := *(*[]int32)(fp)
			if len(s) > 0 {
				nb := 0
				for _, v := range s {
					nb += sizeVarintFast(uint64(v))
				}
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(nb)) + nb
			}
		case opUint32PackedSlice:
			s := *(*[]uint32)(fp)
			if len(s) > 0 {
				nb := 0
				for _, v := range s {
					nb += sizeVarintFast(uint64(v))
				}
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(nb)) + nb
			}
		case opSint32PackedSlice:
			s := *(*[]int32)(fp)
			if len(s) > 0 {
				nb := 0
				for _, v := range s {
					nb += sizeVarintFast(protowire.EncodeZigZag(int64(v)))
				}
				size += tagSizeFromWord(wt16, aux, w) + sizeVarintFast(uint64(nb)) + nb
			}
		case opInt64Slice, opUint64Slice:
			s := *(*[]uint64)(fp)
			if len(s) > 0 {
				ts := tagSizeFromWord(wt16, aux, w)
				for _, v := range s {
					size += ts + sizeVarintFast(v)
				}
			}
		case opInt32Slice:
			s := *(*[]int32)(fp)
			if len(s) > 0 {
				ts := tagSizeFromWord(wt16, aux, w)
				for _, v := range s {
					size += ts + sizeVarintFast(uint64(v))
				}
			}
		case opUint32Slice:
			s := *(*[]uint32)(fp)
			if len(s) > 0 {
				ts := tagSizeFromWord(wt16, aux, w)
				for _, v := range s {
					size += ts + sizeVarintFast(uint64(v))
				}
			}
		case opOneof:
			hdr := (*ifaceHeader)(fp)
			if hdr.Data == nil || hdr.Type == nil {
				continue
			}
			tab := aux[w>>48].oneofTab
			dp := hdr.Data
			for k := range tab {
				ov := &tab[k]
				if ov.itab != hdr.Type {
					continue
				}
				ts := int(ov.tagsize)
				switch ov.op {
				case opOneofBool:
					size += ts + 1
				case opOneofInt32:
					size += ts + sizeVarintFast(uint64(*(*int32)(dp)))
				case opOneofSint32:
					size += ts + sizeVarintFast(protowire.EncodeZigZag(int64(*(*int32)(dp))))
				case opOneofUint32:
					size += ts + sizeVarintFast(uint64(*(*uint32)(dp)))
				case opOneofInt64, opOneofUint64:
					size += ts + sizeVarintFast(*(*uint64)(dp))
				case opOneofSint64:
					size += ts + sizeVarintFast(protowire.EncodeZigZag(*(*int64)(dp)))
				case opOneofFixed32:
					size += ts + 4
				case opOneofFixed64:
					size += ts + 8
				case opOneofStringUTF8, opOneofString:
					lv := len(*(*string)(dp))
					size += ts + sizeVarintFast(uint64(lv)) + lv
				case opOneofBytes:
					lv := len(*(*[]byte)(dp))
					size += ts + sizeVarintFast(uint64(lv)) + lv
				case opOneofMessage:
					cp := *(*unsafe.Pointer)(dp)
					cs := ov.mi.sizePointer(pointer{p: cp}, opts)
					size += ts + sizeVarintFast(uint64(cs)) + cs
				default:
					if ov.cf.funcs.size != nil {
						size += ov.cf.funcs.size(pointer{p: dp}, ov.cf, opts)
					}
				}
				break
			}
		default:
			ae := &aux[w>>48]
			cf := ae.cf
			if cf.funcs.size == nil {
				continue
			}
			fptr := pointer{p: fp}
			if ae.flags&auxFlagIsPointer != 0 && ae.flags&auxFlagIsLazy == 0 && fptr.Elem().IsNil() {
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
		if atomic.LoadInt32(scPtr) != want {
			atomic.StoreInt32(scPtr, want)
		}
	}
	return size
}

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

func emitTagBackward(buf []byte, pos int, wt16 uint16, aux []fastAuxEntry, w uint64) int {
	if wt16 != 0 {
		if wt16 < 0x80 {
			if pos < 1 {
				return -1
			}
			pos--
			buf[pos] = byte(wt16)
			return pos
		}
		if pos < 2 {
			return -1
		}
		pos -= 2
		buf[pos] = byte(wt16)
		buf[pos+1] = byte(wt16 >> 8)
		return pos
	}
	return emitTagBackwardGt2(buf, pos, aux, w)
}

//go:noinline
func emitTagBackwardGt2(buf []byte, pos int, aux []fastAuxEntry, w uint64) int {
	return putVarintBackwardSlow(buf, pos, uint64(aux[w>>48].wiretag))
}

const (
	marshalSlabCap    = 8192
	marshalMaxHintCap = 256 * 1024
)

// marshalSlabPool serves medium (513..2304 B) messages directly out of shared
// 8 KiB noscan slabs (3-index sliced with cap == len and 8-byte TSAN-safe splits),
// always keeping >= 2304 B available so pooled slabs never trigger overflow retries.
var marshalSlabPool = sync.Pool{
	New: func() any {
		b := make([]byte, marshalSlabCap)
		return &b
	},
}

// goSizeClasses mirrors Go runtime's internal/runtime/gc.SizeClassToSize so
// direct single-pass output buffers round up to the exact mallocgc span class.
var goSizeClasses = [...]uint16{
	8, 16, 24, 32, 48, 64, 80, 96, 112, 128, 144, 160, 176, 192, 208, 224, 240, 256,
	288, 320, 352, 384, 416, 448, 480, 512, 576, 640, 704, 768, 896, 1024, 1152, 1280,
	1408, 1536, 1792, 2048, 2304, 2688, 3072, 3200, 3456, 4096, 4864, 5376, 6144,
	6528, 6784, 6912, 8192, 9472, 9728, 10240, 10880, 12288, 13568, 14336, 16384,
	18432, 19072, 20480, 21760, 24576, 27264, 28672, 32768,
}

func roundUpMarshalHint(n int) uint32 {
	if n <= 0 {
		return 64
	}
	if n <= 32768 {
		lo, hi := 0, len(goSizeClasses)-1
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if int(goSizeClasses[mid]) < n {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		return uint32(goSizeClasses[lo])
	}
	if n > marshalMaxHintCap {
		return marshalMaxHintCap
	}
	return uint32((n + 8191) &^ 8191)
}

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

func (mi *MessageInfo) marshalOnePass(p pointer, opts marshalOptions) ([]byte, error) {
	hint := int(atomic.LoadUint32(&mi.wireSizeHint))
	if hint > 0 {
		if hint > 512 && hint <= 2304 {
			return mi.marshalMediumSlab(p, opts, hint)
		}
		buf := make([]byte, hint)
		pos, err := mi.marshalBackward(buf, hint, p, opts)
		if err == nil {
			n := hint - pos
			if n == 0 {
				return nil, nil
			}
			if n >= hint>>1 || hint <= 64 {
				return buf[pos:hint:hint], nil
			}
			out := make([]byte, n)
			copy(out, buf[pos:])
			atomic.StoreUint32(&mi.wireSizeHint, roundUpMarshalHint((hint+n)>>1))
			return out, nil
		}
		return mi.marshalOnePassSlow(p, opts, err)
	}
	return mi.marshalOnePassFirst(p, opts)
}

//go:noinline
func (mi *MessageInfo) marshalMediumSlab(p pointer, opts marshalOptions, hint int) ([]byte, error) {
	sp := marshalSlabPool.Get().(*[]byte)
	sbuf := *sp
	if len(sbuf) < hint {
		sbuf = make([]byte, marshalSlabCap)
	}
	end := len(sbuf)
	pos, err := mi.marshalBackward(sbuf, end, p, opts)
	if err == nil {
		n := end - pos
		if n == 0 {
			*sp = sbuf
			marshalSlabPool.Put(sp)
			return nil, nil
		}
		if n <= 2304 {
			out := sbuf[pos:end:end]
			nextEnd := pos &^ 7
			if nextEnd >= 2304 {
				*sp = sbuf[:nextEnd]
			} else {
				*sp = nil
			}
			marshalSlabPool.Put(sp)
			return out, nil
		}
		atomic.StoreUint32(&mi.wireSizeHint, roundUpMarshalHint(n))
		out := make([]byte, n)
		copy(out, sbuf[pos:end])
		*sp = sbuf
		marshalSlabPool.Put(sp)
		return out, nil
	}
	*sp = sbuf
	marshalSlabPool.Put(sp)
	return mi.marshalOnePassSlow(p, opts, err)
}

//go:noinline
func (mi *MessageInfo) marshalOnePassFirst(p pointer, opts marshalOptions) ([]byte, error) {
	var stackBuf [512]byte
	pos, err := mi.marshalBackward(stackBuf[:], len(stackBuf), p, opts)
	if err == nil {
		n := len(stackBuf) - pos
		if n == 0 {
			return nil, nil
		}
		atomic.StoreUint32(&mi.wireSizeHint, roundUpMarshalHint(n))
		out := make([]byte, n)
		copy(out, stackBuf[pos:])
		return out, nil
	}
	return mi.marshalOnePassSlow(p, opts, err)
}

//go:noinline
func (mi *MessageInfo) marshalOnePassSlow(p pointer, opts marshalOptions, err error) ([]byte, error) {
	if err != errSizeMismatch && err != errFallbackTwoPass {
		return nil, err
	}
	totalSize := mi.sizePointerFast(p, opts)
	if totalSize == 0 {
		return nil, nil
	}
	if err == errSizeMismatch {
		prev := atomic.LoadUint32(&mi.wireSizeHint)
		target := totalSize
		if prev > 0 {
			target = totalSize + (totalSize >> 3)
		}
		atomic.StoreUint32(&mi.wireSizeHint, roundUpMarshalHint(target))
		out := make([]byte, totalSize)
		pos, berr := mi.marshalBackward(out, totalSize, p, opts)
		if berr == nil && pos == 0 {
			return out, nil
		}
		if berr != nil && berr != errSizeMismatch && berr != errFallbackTwoPass {
			return nil, berr
		}
	}
	out := make([]byte, 0, totalSize)
	opts.flags |= piface.MarshalUseCachedSize
	return mi.marshalAppendPointer(out, p, opts)
}

//go:noinline
func (mi *MessageInfo) marshalChildBackwardSlow(buf []byte, pos int, cmi *MessageInfo, cp pointer, opts marshalOptions) (int, error) {
	cmi.init()
	if cmi.canFastBackward {
		return cmi.marshalBackward(buf, pos, cp, opts)
	}
	cs := cmi.sizePointer(cp, opts)
	if cs == 0 {
		return pos, nil
	}
	if pos < cs {
		return 0, errSizeMismatch
	}
	pos -= cs
	mopts := opts
	mopts.flags |= piface.MarshalUseCachedSize
	tmp := make([]byte, 0, cs)
	res, merr := cmi.marshalAppendPointer(tmp, cp, mopts)
	if merr != nil {
		return 0, merr
	}
	if len(res) != cs {
		return 0, errFallbackTwoPass
	}
	copy(buf[pos:pos+cs], res)
	return pos, nil
}

func (mi *MessageInfo) marshalChildBackward(buf []byte, pos int, cmi *MessageInfo, cp pointer, opts marshalOptions) (int, error) {
	if atomic.LoadUint32(&cmi.initDone) != 0 && cmi.canFastBackward {
		return cmi.marshalBackward(buf, pos, cp, opts)
	}
	return mi.marshalChildBackwardSlow(buf, pos, cmi, cp, opts)
}

func marshalStringBackward(buf []byte, pos int, v string, checkUTF8 bool) (int, error) {
	lv := len(v)
	if pos < lv {
		return 0, errSizeMismatch
	}
	pos -= lv
	if checkUTF8 {
		if lv <= 16 {
			if lv > 0 {
				src := unsafe.Slice(unsafe.StringData(v), lv)
				dst := buf[pos : pos+lv]
				if lv >= 8 {
					w0 := binary.LittleEndian.Uint64(src)
					w1 := binary.LittleEndian.Uint64(src[lv-8:])
					binary.LittleEndian.PutUint64(dst, w0)
					binary.LittleEndian.PutUint64(dst[lv-8:], w1)
					if (w0|w1)&asciiMask64 != 0 && !copyAndValidateUTF8BytesSlow(dst, src) {
						return 0, errInvalidUTF8{}
					}
				} else if lv >= 4 {
					w0 := binary.LittleEndian.Uint32(src)
					w1 := binary.LittleEndian.Uint32(src[lv-4:])
					binary.LittleEndian.PutUint32(dst, w0)
					binary.LittleEndian.PutUint32(dst[lv-4:], w1)
					if (w0|w1)&asciiMask32 != 0 && !copyAndValidateUTF8BytesSlow(dst, src) {
						return 0, errInvalidUTF8{}
					}
				} else {
					b0, bm, bl := src[0], src[lv>>1], src[lv-1]
					dst[0], dst[lv>>1], dst[lv-1] = b0, bm, bl
					if (b0|bm|bl) >= 0x80 && !copyAndValidateUTF8BytesSlow(dst, src) {
						return 0, errInvalidUTF8{}
					}
				}
			}
		} else if !copyAndValidateUTF8String(buf[pos:], v) {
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
	return pos, nil
}

func emitMapStrStrEntryBackward(buf []byte, pos int, k, v string, checkUTF8 bool, wt16 uint16, aux []fastAuxEntry, w uint64) (int, error) {
	lk, lv := len(k), len(v)
	if wt16 != 0 && wt16 < 0x80 && lk+lv < 124 {
		total := lk + lv + 6
		if pos < total {
			return 0, errSizeMismatch
		}
		pos -= total
		dst := buf[pos : pos+total]
		dst[0] = byte(wt16)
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
		return pos, nil
	}
	end := pos
	var err error
	pos, err = marshalStringBackward(buf, pos, v, checkUTF8)
	if err != nil {
		return 0, err
	}
	if pos < 1 {
		return 0, errSizeMismatch
	}
	pos--
	buf[pos] = 0x12

	pos, err = marshalStringBackward(buf, pos, k, checkUTF8)
	if err != nil {
		return 0, err
	}
	if pos < 1 {
		return 0, errSizeMismatch
	}
	pos--
	buf[pos] = 0x0a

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
	if pos = emitTagBackward(buf, pos, wt16, aux, w); pos < 0 {
		return 0, errSizeMismatch
	}
	return pos, nil
}

func emitMapStrI64EntryBackward(buf []byte, pos int, k string, v uint64, checkUTF8 bool, wt16 uint16, aux []fastAuxEntry, w uint64) (int, error) {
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
	var err error
	pos, err = marshalStringBackward(buf, pos, k, checkUTF8)
	if err != nil {
		return 0, err
	}
	if pos < 1 {
		return 0, errSizeMismatch
	}
	pos--
	buf[pos] = 0x0a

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
	if pos = emitTagBackward(buf, pos, wt16, aux, w); pos < 0 {
		return 0, errSizeMismatch
	}
	return pos, nil
}

func (mi *MessageInfo) emitMapStrMsgEntryBackward(buf []byte, pos int, k string, vp unsafe.Pointer, cmi *MessageInfo, checkUTF8 bool, wt16 uint16, aux []fastAuxEntry, w uint64, opts marshalOptions) (int, error) {
	end := pos
	var err error
	valEnd := pos
	if vp != nil {
		pos, err = mi.marshalChildBackward(buf, pos, cmi, pointer{p: vp}, opts)
		if err != nil {
			return 0, err
		}
	}
	vl := valEnd - pos
	if vl < 0x80 {
		if pos < 2 {
			return 0, errSizeMismatch
		}
		pos -= 2
		buf[pos] = 0x12
		buf[pos+1] = byte(vl)
	} else {
		if pos = putVarintBackwardSlow(buf, pos, uint64(vl)); pos < 1 {
			return 0, errSizeMismatch
		}
		pos--
		buf[pos] = 0x12
	}

	pos, err = marshalStringBackward(buf, pos, k, checkUTF8)
	if err != nil {
		return 0, err
	}
	if pos < 1 {
		return 0, errSizeMismatch
	}
	pos--
	buf[pos] = 0x0a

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
	if pos = emitTagBackward(buf, pos, wt16, aux, w); pos < 0 {
		return 0, errSizeMismatch
	}
	return pos, nil
}

// marshalBackward fills buf[..pos] backwards from the end of buf.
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
	ops := mi.fastOps
	aux := mi.fastAux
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
	for i := len(ops) - 1; i >= 0; i-- {
		w := ops[i]
		fp := unsafe.Add(base, uintptr((w>>24)&fastWordMaxOffset))
		switch (w >> fastZeroSkipShift) & 3 {
		case fastZeroSkipWord0:
			if *(*uint64)(fp) == 0 {
				continue
			}
		case fastZeroSkipWord1:
			if *(*uintptr)(unsafe.Add(fp, unsafe.Sizeof(uintptr(0)))) == 0 {
				continue
			}
		case fastZeroSkipU32:
			if *(*uint32)(fp) == 0 {
				continue
			}
		}
		if w&fastWordHasPresence != 0 {
			ae := &aux[w>>48]
			if !pres.PresentInCache(ae.cf.presenceIndex, &presElem, &presWord) {
				continue
			}
			if ae.flags&auxFlagIsLazy != 0 && lazy != nil && *lazy != nil && (pointer{p: fp}).AtomicGetPointer().IsNil() {
				var handled bool
				pos, handled, err = mi.marshalLazyFieldBackward(buf, pos, p, *lazy, ae.cf.num, opts)
				if err != nil {
					return 0, err
				}
				if handled {
					continue
				}
			}
		}
		wt16 := uint16(w >> 8)
		switch fastOp(w) {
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
			if lv <= 32 {
				src := unsafe.Slice(unsafe.StringData(v), lv)
				dst := buf[pos : pos+lv]
				if lv >= 8 {
					if lv <= 16 {
						w0 := binary.LittleEndian.Uint64(src)
						w1 := binary.LittleEndian.Uint64(src[lv-8:])
						binary.LittleEndian.PutUint64(dst, w0)
						binary.LittleEndian.PutUint64(dst[lv-8:], w1)
						if (w0|w1)&asciiMask64 != 0 && !copyAndValidateUTF8BytesSlow(dst, src) {
							return 0, errInvalidUTF8{}
						}
					} else {
						w0 := binary.LittleEndian.Uint64(src)
						w1 := binary.LittleEndian.Uint64(src[8:])
						w2 := binary.LittleEndian.Uint64(src[lv-16:])
						w3 := binary.LittleEndian.Uint64(src[lv-8:])
						binary.LittleEndian.PutUint64(dst, w0)
						binary.LittleEndian.PutUint64(dst[8:], w1)
						binary.LittleEndian.PutUint64(dst[lv-16:], w2)
						binary.LittleEndian.PutUint64(dst[lv-8:], w3)
						if (w0|w1|w2|w3)&asciiMask64 != 0 && !copyAndValidateUTF8BytesSlow(dst, src) {
							return 0, errInvalidUTF8{}
						}
					}
				} else if lv >= 4 {
					w0 := binary.LittleEndian.Uint32(src)
					w1 := binary.LittleEndian.Uint32(src[lv-4:])
					binary.LittleEndian.PutUint32(dst, w0)
					binary.LittleEndian.PutUint32(dst[lv-4:], w1)
					if (w0|w1)&asciiMask32 != 0 && !copyAndValidateUTF8BytesSlow(dst, src) {
						return 0, errInvalidUTF8{}
					}
				} else {
					b0, bm, bl := src[0], src[lv>>1], src[lv-1]
					dst[0], dst[lv>>1], dst[lv-1] = b0, bm, bl
					if (b0|bm|bl) >= 0x80 && !copyAndValidateUTF8BytesSlow(dst, src) {
						return 0, errInvalidUTF8{}
					}
				}
			} else if !copyAndValidateUTF8BytesSlow(buf[pos:pos+lv], unsafe.Slice(unsafe.StringData(v), lv)) {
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

		// Presence pointer fields (proto2 & proto3 optional).
		case opPtrBool:
			vp := (*bool)(*(*unsafe.Pointer)(fp))
			if vp == nil {
				continue
			}
			if pos < 1 {
				return 0, errSizeMismatch
			}
			pos--
			if *vp {
				buf[pos] = 1
			} else {
				buf[pos] = 0
			}
		case opPtrInt32:
			vp := (*int32)(*(*unsafe.Pointer)(fp))
			if vp == nil {
				continue
			}
			v := uint64(*vp)
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opPtrSint32:
			vp := (*int32)(*(*unsafe.Pointer)(fp))
			if vp == nil {
				continue
			}
			v := protowire.EncodeZigZag(int64(*vp))
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opPtrUint32:
			vp := (*uint32)(*(*unsafe.Pointer)(fp))
			if vp == nil {
				continue
			}
			v := uint64(*vp)
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opPtrInt64, opPtrUint64:
			vp := (*uint64)(*(*unsafe.Pointer)(fp))
			if vp == nil {
				continue
			}
			v := *vp
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opPtrSint64:
			vp := (*int64)(*(*unsafe.Pointer)(fp))
			if vp == nil {
				continue
			}
			v := protowire.EncodeZigZag(*vp)
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opPtrFixed32:
			vp := (*uint32)(*(*unsafe.Pointer)(fp))
			if vp == nil {
				continue
			}
			if pos < 4 {
				return 0, errSizeMismatch
			}
			pos -= 4
			binary.LittleEndian.PutUint32(buf[pos:], *vp)
		case opPtrFixed64:
			vp := (*uint64)(*(*unsafe.Pointer)(fp))
			if vp == nil {
				continue
			}
			if pos < 8 {
				return 0, errSizeMismatch
			}
			pos -= 8
			binary.LittleEndian.PutUint64(buf[pos:], *vp)
		case opPtrStringUTF8, opPtrString:
			vp := (*string)(*(*unsafe.Pointer)(fp))
			if vp == nil {
				continue
			}
			v := *vp
			lv := len(v)
			if pos < lv {
				return 0, errSizeMismatch
			}
			pos -= lv
			if fastOp(w) == opPtrStringUTF8 {
				if lv > 0 {
					src := unsafe.Slice(unsafe.StringData(v), lv)
					dst := buf[pos : pos+lv]
					if lv <= 16 {
						if lv >= 8 {
							w0 := binary.LittleEndian.Uint64(src)
							w1 := binary.LittleEndian.Uint64(src[lv-8:])
							binary.LittleEndian.PutUint64(dst, w0)
							binary.LittleEndian.PutUint64(dst[lv-8:], w1)
							if (w0|w1)&asciiMask64 != 0 && !copyAndValidateUTF8BytesSlow(dst, src) {
								return 0, errInvalidUTF8{}
							}
						} else if lv >= 4 {
							w0 := binary.LittleEndian.Uint32(src)
							w1 := binary.LittleEndian.Uint32(src[lv-4:])
							binary.LittleEndian.PutUint32(dst, w0)
							binary.LittleEndian.PutUint32(dst[lv-4:], w1)
							if (w0|w1)&asciiMask32 != 0 && !copyAndValidateUTF8BytesSlow(dst, src) {
								return 0, errInvalidUTF8{}
							}
						} else {
							b0, bm, bl := src[0], src[lv>>1], src[lv-1]
							dst[0], dst[lv>>1], dst[lv-1] = b0, bm, bl
							if (b0|bm|bl) >= 0x80 && !copyAndValidateUTF8BytesSlow(dst, src) {
								return 0, errInvalidUTF8{}
							}
						}
					} else if !copyAndValidateUTF8BytesSlow(dst, src) {
						return 0, errInvalidUTF8{}
					}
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
		case opBytesPresence:
			if *(*unsafe.Pointer)(fp) == nil {
				continue
			}
			v := *(*[]byte)(fp)
			lv := len(v)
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
			ae := &aux[w>>48]
			var cp unsafe.Pointer
			if ae.flags&auxFlagIsLazy != 0 {
				cp = pointer{p: fp}.AtomicGetPointer().p
			} else {
				cp = *(*unsafe.Pointer)(fp)
			}
			if cp == nil {
				if w&fastWordHasPresence != 0 {
					if pos < 1 {
						return 0, errSizeMismatch
					}
					pos--
					buf[pos] = 0
					break // emit tag at loop tail
				}
				continue
			}
			end := pos
			cmi := ae.mi
			if atomic.LoadUint32(&cmi.initDone) != 0 && cmi.canFastBackward {
				pos, err = cmi.marshalBackward(buf, pos, pointer{p: cp}, opts)
			} else {
				pos, err = mi.marshalChildBackwardSlow(buf, pos, cmi, pointer{p: cp}, opts)
			}
			if err != nil {
				return 0, err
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
			ae := &aux[w>>48]
			var s []pointer
			if fastOp(w) == opOpaqueMessageSlice {
				var sp unsafe.Pointer
				if ae.flags&auxFlagIsLazy != 0 {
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
			if len(s)*2 > pos {
				return 0, errSizeMismatch
			}
			cmi := ae.mi
			cmi.init()
			childFast := cmi.canFastBackward
			for j := len(s) - 1; j >= 0; j-- {
				end := pos
				if !s[j].IsNil() {
					if childFast {
						pos, err = cmi.marshalBackward(buf, pos, s[j], opts)
					} else {
						pos, err = mi.marshalChildBackward(buf, pos, cmi, s[j], opts)
					}
					if err != nil {
						return 0, err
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
				if pos = emitTagBackward(buf, pos, wt16, aux, w); pos < 0 {
					return 0, errSizeMismatch
				}
			}
			continue

		case opStringSliceUTF8, opStringSlice:
			s := *(*[]string)(fp)
			checkUTF8 := fastOp(w) == opStringSliceUTF8
			for j := len(s) - 1; j >= 0; j-- {
				v := s[j]
				lv := len(v)
				if pos < lv {
					return 0, errSizeMismatch
				}
				pos -= lv
				if checkUTF8 {
					if lv > 0 {
						src := unsafe.Slice(unsafe.StringData(v), lv)
						dst := buf[pos : pos+lv]
						if lv <= 16 {
							if lv >= 8 {
								w0 := binary.LittleEndian.Uint64(src)
								w1 := binary.LittleEndian.Uint64(src[lv-8:])
								binary.LittleEndian.PutUint64(dst, w0)
								binary.LittleEndian.PutUint64(dst[lv-8:], w1)
								if (w0|w1)&asciiMask64 != 0 && !copyAndValidateUTF8BytesSlow(dst, src) {
									return 0, errInvalidUTF8{}
								}
							} else if lv >= 4 {
								w0 := binary.LittleEndian.Uint32(src)
								w1 := binary.LittleEndian.Uint32(src[lv-4:])
								binary.LittleEndian.PutUint32(dst, w0)
								binary.LittleEndian.PutUint32(dst[lv-4:], w1)
								if (w0|w1)&asciiMask32 != 0 && !copyAndValidateUTF8BytesSlow(dst, src) {
									return 0, errInvalidUTF8{}
								}
							} else {
								b0, bm, bl := src[0], src[lv>>1], src[lv-1]
								dst[0], dst[lv>>1], dst[lv-1] = b0, bm, bl
								if (b0|bm|bl) >= 0x80 && !copyAndValidateUTF8BytesSlow(dst, src) {
									return 0, errInvalidUTF8{}
								}
							}
						} else if !copyAndValidateUTF8BytesSlow(dst, src) {
							return 0, errInvalidUTF8{}
						}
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
				if pos = emitTagBackward(buf, pos, wt16, aux, w); pos < 0 {
					return 0, errSizeMismatch
				}
			}
			continue

		case opBytesSlice:
			pos, err = marshalBytesSliceBackward(buf, pos, fp, wt16, aux, w)
			if err != nil {
				return 0, err
			}
			continue

		case opMapStringStringUTF8, opMapStringStringNoUTF8:
			m := *(*map[string]string)(fp)
			if len(m) == 0 {
				continue
			}
			checkUTF8 := fastOp(w) == opMapStringStringUTF8
			if !opts.Deterministic() {
				if g, mask, mode := swissStrStrGroup(fp); mode != 0 {
					for ; mask != 0; mask &= mask - 1 {
						k, v := swissStrStrAt(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
						lk, lv := len(k), len(v)
						if wt16 != 0 && wt16 < 0x80 && lk+lv < 124 && lk <= 16 && lv <= 16 {
							total := lk + lv + 6
							if pos < total {
								return 0, errSizeMismatch
							}
							pos -= total
							dst := buf[pos : pos+total]
							dst[0] = byte(wt16)
							dst[1] = byte(lk + lv + 4)
							dst[2] = 0x0a
							dst[3] = byte(lk)
							if lk > 0 {
								sk := unsafe.Slice(unsafe.StringData(k), lk)
								dk := dst[4 : 4+lk]
								if lk >= 8 {
									w0 := binary.LittleEndian.Uint64(sk)
									w1 := binary.LittleEndian.Uint64(sk[lk-8:])
									binary.LittleEndian.PutUint64(dk, w0)
									binary.LittleEndian.PutUint64(dk[lk-8:], w1)
									if checkUTF8 && (w0|w1)&asciiMask64 != 0 && !copyAndValidateUTF8BytesSlow(dk, sk) {
										return 0, errInvalidUTF8{}
									}
								} else if lk >= 4 {
									w0 := binary.LittleEndian.Uint32(sk)
									w1 := binary.LittleEndian.Uint32(sk[lk-4:])
									binary.LittleEndian.PutUint32(dk, w0)
									binary.LittleEndian.PutUint32(dk[lk-4:], w1)
									if checkUTF8 && (w0|w1)&asciiMask32 != 0 && !copyAndValidateUTF8BytesSlow(dk, sk) {
										return 0, errInvalidUTF8{}
									}
								} else {
									b0, bm, bl := sk[0], sk[lk>>1], sk[lk-1]
									dk[0], dk[lk>>1], dk[lk-1] = b0, bm, bl
									if checkUTF8 && (b0|bm|bl) >= 0x80 && !copyAndValidateUTF8BytesSlow(dk, sk) {
										return 0, errInvalidUTF8{}
									}
								}
							}
							dst[4+lk] = 0x12
							dst[5+lk] = byte(lv)
							if lv > 0 {
								sv := unsafe.Slice(unsafe.StringData(v), lv)
								dv := dst[6+lk : 6+lk+lv]
								if lv >= 8 {
									w0 := binary.LittleEndian.Uint64(sv)
									w1 := binary.LittleEndian.Uint64(sv[lv-8:])
									binary.LittleEndian.PutUint64(dv, w0)
									binary.LittleEndian.PutUint64(dv[lv-8:], w1)
									if checkUTF8 && (w0|w1)&asciiMask64 != 0 && !copyAndValidateUTF8BytesSlow(dv, sv) {
										return 0, errInvalidUTF8{}
									}
								} else if lv >= 4 {
									w0 := binary.LittleEndian.Uint32(sv)
									w1 := binary.LittleEndian.Uint32(sv[lv-4:])
									binary.LittleEndian.PutUint32(dv, w0)
									binary.LittleEndian.PutUint32(dv[lv-4:], w1)
									if checkUTF8 && (w0|w1)&asciiMask32 != 0 && !copyAndValidateUTF8BytesSlow(dv, sv) {
										return 0, errInvalidUTF8{}
									}
								} else {
									b0, bm, bl := sv[0], sv[lv>>1], sv[lv-1]
									dv[0], dv[lv>>1], dv[lv-1] = b0, bm, bl
									if checkUTF8 && (b0|bm|bl) >= 0x80 && !copyAndValidateUTF8BytesSlow(dv, sv) {
										return 0, errInvalidUTF8{}
									}
								}
							}
							continue
						}
						pos, err = emitMapStrStrEntryBackward(buf, pos, k, v, checkUTF8, wt16, aux, w)
						if err != nil {
							return 0, err
						}
					}
					continue
				}
			}
			pos, err = marshalMapStrStrSlow(buf, pos, fp, checkUTF8, wt16, aux, w, opts)
			if err != nil {
				return 0, err
			}
			continue

		case opMapStringInt64UTF8, opMapStringInt64NoUTF8:
			pos, err = marshalMapStrI64Backward(buf, pos, fp, fastOp(w) == opMapStringInt64UTF8, wt16, aux, w, opts)
			if err != nil {
				return 0, err
			}
			continue

		case opMapStringMessageUTF8, opMapStringMessageNoUTF8:
			pos, err = mi.marshalMapStrMsgBackward(buf, pos, fp, fastOp(w) == opMapStringMessageUTF8, wt16, aux, w, opts)
			if err != nil {
				return 0, err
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
		case opInt32PackedSlice:
			s := *(*[]int32)(fp)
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
		case opBoolPackedSlice, opSint64PackedSlice, opUint32PackedSlice, opSint32PackedSlice,
			opInt64Slice, opUint64Slice, opInt32Slice, opUint32Slice:
			pos, err = marshalOtherSliceBackward(buf, pos, fp, fastOp(w), wt16, aux, w)
			if err != nil {
				return 0, err
			}
			continue

		case opOneof:
			pos, err = mi.marshalOneofBackward(buf, pos, fp, &aux[w>>48], opts)
			if err != nil {
				return 0, err
			}
			continue

		case opFallback:
			pos, err = marshalFallbackBackward(buf, pos, fp, &aux[w>>48], opts)
			if err != nil {
				return 0, err
			}
			continue
		default:
			return 0, errFallbackTwoPass
		}
		if wt16 != 0 {
			if wt16 < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(wt16)
			} else {
				if pos < 2 {
					return 0, errSizeMismatch
				}
				pos -= 2
				buf[pos] = byte(wt16)
				buf[pos+1] = byte(wt16 >> 8)
			}
		} else if pos = putVarintBackwardSlow(buf, pos, uint64(aux[w>>48].wiretag)); pos < 0 {
			return 0, errSizeMismatch
		}
	}
	return pos, nil
}

//go:noinline
func (mi *MessageInfo) marshalLazyFieldBackward(buf []byte, pos int, p pointer, li *protolazy.XXX_lazyUnmarshalInfo, num protoreflect.FieldNumber, opts marshalOptions) (int, bool, error) {
	if lazyFields(opts) {
		start, end, found, _, multi := li.FindFieldInProto(uint32(num))
		if multi != nil {
			for k := len(multi) - 1; k >= 0; k-- {
				seg := li.Protobuf[multi[k].Start:multi[k].End]
				if pos < len(seg) {
					return 0, false, errSizeMismatch
				}
				pos -= len(seg)
				copy(buf[pos:], seg)
			}
			return pos, true, nil
		}
		if found {
			seg := li.Protobuf[start:end]
			if pos < len(seg) {
				return 0, false, errSizeMismatch
			}
			pos -= len(seg)
			copy(buf[pos:], seg)
		}
		return pos, true, nil
	}
	mi.lazyUnmarshal(p, num)
	return pos, false, nil
}

//go:noinline
func marshalBytesSliceBackward(buf []byte, pos int, fp unsafe.Pointer, wt16 uint16, aux []fastAuxEntry, w uint64) (int, error) {
	s := *(*[][]byte)(fp)
	for j := len(s) - 1; j >= 0; j-- {
		v := s[j]
		lv := len(v)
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
		if pos = emitTagBackward(buf, pos, wt16, aux, w); pos < 0 {
			return 0, errSizeMismatch
		}
	}
	return pos, nil
}

//go:noinline
func marshalMapStrStrSlow(buf []byte, pos int, fp unsafe.Pointer, checkUTF8 bool, wt16 uint16, aux []fastAuxEntry, w uint64, opts marshalOptions) (int, error) {
	m := *(*map[string]string)(fp)
	var err error
	if opts.Deterministic() {
		if g, mask, mode := swissStrStrGroup(fp); mode != 0 {
			var pairs [8]strStrSlot
			n := 0
			for ; mask != 0; mask &= mask - 1 {
				k, v := swissStrStrAt(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
				ins := n
				for ins > 0 && pairs[ins-1].k > k {
					pairs[ins] = pairs[ins-1]
					ins--
				}
				pairs[ins] = strStrSlot{k: k, v: v}
				n++
			}
			for j := n - 1; j >= 0; j-- {
				pos, err = emitMapStrStrEntryBackward(buf, pos, pairs[j].k, pairs[j].v, checkUTF8, wt16, aux, w)
				if err != nil {
					return 0, err
				}
			}
			return pos, nil
		}
		keys := make([]string, 0, len(m))
		if dirPtr, dirLen, mode := swissStrStrTables(fp); mode != 0 {
			const groupSize = uintptr(unsafe.Sizeof(swissStrStrGroupMem{}))
			var lastTab *swissTable
			for ti := 0; ti < dirLen; ti++ {
				t := swissTableAt(dirPtr, ti)
				if t == nil || t == lastTab || t.used == 0 {
					continue
				}
				lastTab = t
				for gi := uint64(0); gi <= t.lengthMask; gi++ {
					g := unsafe.Add(t.groupsData, uintptr(gi)*groupSize)
					for mask := (^(*(*uint64)(g))) & 0x8080808080808080; mask != 0; mask &= mask - 1 {
						k, _ := swissStrStrAt(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
						keys = append(keys, k)
					}
				}
			}
		} else {
			for k := range m {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		for j := len(keys) - 1; j >= 0; j-- {
			k := keys[j]
			pos, err = emitMapStrStrEntryBackward(buf, pos, k, m[k], checkUTF8, wt16, aux, w)
			if err != nil {
				return 0, err
			}
		}
		return pos, nil
	}
	if dirPtr, dirLen, mode := swissStrStrTables(fp); mode != 0 {
		const groupSize = uintptr(unsafe.Sizeof(swissStrStrGroupMem{}))
		var lastTab *swissTable
		for ti := 0; ti < dirLen; ti++ {
			t := swissTableAt(dirPtr, ti)
			if t == nil || t == lastTab || t.used == 0 {
				continue
			}
			lastTab = t
			for gi := uint64(0); gi <= t.lengthMask; gi++ {
				g := unsafe.Add(t.groupsData, uintptr(gi)*groupSize)
				for mask := (^(*(*uint64)(g))) & 0x8080808080808080; mask != 0; mask &= mask - 1 {
					k, v := swissStrStrAt(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
					pos, err = emitMapStrStrEntryBackward(buf, pos, k, v, checkUTF8, wt16, aux, w)
					if err != nil {
						return 0, err
					}
				}
			}
		}
		return pos, nil
	}
	for k, v := range m {
		pos, err = emitMapStrStrEntryBackward(buf, pos, k, v, checkUTF8, wt16, aux, w)
		if err != nil {
			return 0, err
		}
	}
	return pos, nil
}

//go:noinline
func marshalMapStrI64Backward(buf []byte, pos int, fp unsafe.Pointer, checkUTF8 bool, wt16 uint16, aux []fastAuxEntry, w uint64, opts marshalOptions) (int, error) {
	m := *(*map[string]int64)(fp)
	if len(m) == 0 {
		return pos, nil
	}
	var err error
	if opts.Deterministic() {
		if g, mask, mode := swissStrI64Group(fp); mode != 0 {
			var pairs [8]strI64Slot
			n := 0
			for ; mask != 0; mask &= mask - 1 {
				k, v := swissStrI64At(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
				ins := n
				for ins > 0 && pairs[ins-1].k > k {
					pairs[ins] = pairs[ins-1]
					ins--
				}
				pairs[ins] = strI64Slot{k: k, v: v}
				n++
			}
			for j := n - 1; j >= 0; j-- {
				pos, err = emitMapStrI64EntryBackward(buf, pos, pairs[j].k, uint64(pairs[j].v), checkUTF8, wt16, aux, w)
				if err != nil {
					return 0, err
				}
			}
			return pos, nil
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for j := len(keys) - 1; j >= 0; j-- {
			k := keys[j]
			pos, err = emitMapStrI64EntryBackward(buf, pos, k, uint64(m[k]), checkUTF8, wt16, aux, w)
			if err != nil {
				return 0, err
			}
		}
		return pos, nil
	}
	if g, mask, mode := swissStrI64Group(fp); mode != 0 {
		for ; mask != 0; mask &= mask - 1 {
			k, v := swissStrI64At(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
			pos, err = emitMapStrI64EntryBackward(buf, pos, k, uint64(v), checkUTF8, wt16, aux, w)
			if err != nil {
				return 0, err
			}
		}
		return pos, nil
	}
	if dirPtr, dirLen, mode := swissStrI64Tables(fp); mode != 0 {
		const groupSize = uintptr(unsafe.Sizeof(swissStrI64GroupMem{}))
		var lastTab *swissTable
		for ti := 0; ti < dirLen; ti++ {
			t := swissTableAt(dirPtr, ti)
			if t == nil || t == lastTab || t.used == 0 {
				continue
			}
			lastTab = t
			for gi := uint64(0); gi <= t.lengthMask; gi++ {
				g := unsafe.Add(t.groupsData, uintptr(gi)*groupSize)
				for mask := (^(*(*uint64)(g))) & 0x8080808080808080; mask != 0; mask &= mask - 1 {
					k, v := swissStrI64At(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
					pos, err = emitMapStrI64EntryBackward(buf, pos, k, uint64(v), checkUTF8, wt16, aux, w)
					if err != nil {
						return 0, err
					}
				}
			}
		}
		return pos, nil
	}
	for k, sv := range m {
		pos, err = emitMapStrI64EntryBackward(buf, pos, k, uint64(sv), checkUTF8, wt16, aux, w)
		if err != nil {
			return 0, err
		}
	}
	return pos, nil
}

//go:noinline
func (mi *MessageInfo) marshalMapStrMsgBackward(buf []byte, pos int, fp unsafe.Pointer, checkUTF8 bool, wt16 uint16, aux []fastAuxEntry, w uint64, opts marshalOptions) (int, error) {
	m := *(*map[string]unsafe.Pointer)(fp)
	if len(m) == 0 {
		return pos, nil
	}
	cmi := aux[w>>48].mi
	var err error
	if opts.Deterministic() {
		if g, mask, mode := swissStrPtrGroup(fp); mode != 0 {
			var pairs [8]strPtrSlot
			n := 0
			for ; mask != 0; mask &= mask - 1 {
				k, vp := swissStrPtrAt(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
				ins := n
				for ins > 0 && pairs[ins-1].k > k {
					pairs[ins] = pairs[ins-1]
					ins--
				}
				pairs[ins] = strPtrSlot{k: k, v: vp}
				n++
			}
			for j := n - 1; j >= 0; j-- {
				pos, err = mi.emitMapStrMsgEntryBackward(buf, pos, pairs[j].k, pairs[j].v, cmi, checkUTF8, wt16, aux, w, opts)
				if err != nil {
					return 0, err
				}
			}
			return pos, nil
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for j := len(keys) - 1; j >= 0; j-- {
			k := keys[j]
			pos, err = mi.emitMapStrMsgEntryBackward(buf, pos, k, m[k], cmi, checkUTF8, wt16, aux, w, opts)
			if err != nil {
				return 0, err
			}
		}
		return pos, nil
	}
	if g, mask, mode := swissStrPtrGroup(fp); mode != 0 {
		for ; mask != 0; mask &= mask - 1 {
			k, vp := swissStrPtrAt(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
			pos, err = mi.emitMapStrMsgEntryBackward(buf, pos, k, vp, cmi, checkUTF8, wt16, aux, w, opts)
			if err != nil {
				return 0, err
			}
		}
		return pos, nil
	}
	if dirPtr, dirLen, mode := swissStrPtrTables(fp); mode != 0 {
		const groupSize = uintptr(unsafe.Sizeof(swissStrPtrGroupMem{}))
		var lastTab *swissTable
		for ti := 0; ti < dirLen; ti++ {
			t := swissTableAt(dirPtr, ti)
			if t == nil || t == lastTab || t.used == 0 {
				continue
			}
			lastTab = t
			for gi := uint64(0); gi <= t.lengthMask; gi++ {
				g := unsafe.Add(t.groupsData, uintptr(gi)*groupSize)
				for mask := (^(*(*uint64)(g))) & 0x8080808080808080; mask != 0; mask &= mask - 1 {
					k, vp := swissStrPtrAt(g, uintptr(bits.TrailingZeros64(mask))>>3, mode)
					pos, err = mi.emitMapStrMsgEntryBackward(buf, pos, k, vp, cmi, checkUTF8, wt16, aux, w, opts)
					if err != nil {
						return 0, err
					}
				}
			}
		}
		return pos, nil
	}
	for k, vp := range m {
		pos, err = mi.emitMapStrMsgEntryBackward(buf, pos, k, vp, cmi, checkUTF8, wt16, aux, w, opts)
		if err != nil {
			return 0, err
		}
	}
	return pos, nil
}

//go:noinline
func marshalOtherSliceBackward(buf []byte, pos int, fp unsafe.Pointer, op fastOp, wt16 uint16, aux []fastAuxEntry, w uint64) (int, error) {
	switch op {
	case opBoolPackedSlice:
		s := *(*[]bool)(fp)
		nb := len(s)
		if nb == 0 {
			return pos, nil
		}
		if pos < nb {
			return 0, errSizeMismatch
		}
		pos -= nb
		dst := buf[pos : pos+nb]
		for j, bval := range s {
			if bval {
				dst[j] = 1
			} else {
				dst[j] = 0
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
	case opSint64PackedSlice:
		s := *(*[]int64)(fp)
		if len(s) == 0 {
			return pos, nil
		}
		if len(s) > pos {
			return 0, errSizeMismatch
		}
		end := pos
		for j := len(s) - 1; j >= 0; j-- {
			v := protowire.EncodeZigZag(s[j])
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
	case opUint32PackedSlice:
		s := *(*[]uint32)(fp)
		if len(s) == 0 {
			return pos, nil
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
	case opSint32PackedSlice:
		s := *(*[]int32)(fp)
		if len(s) == 0 {
			return pos, nil
		}
		if len(s) > pos {
			return 0, errSizeMismatch
		}
		end := pos
		for j := len(s) - 1; j >= 0; j-- {
			v := protowire.EncodeZigZag(int64(s[j]))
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
	case opInt64Slice, opUint64Slice:
		s := *(*[]uint64)(fp)
		for j := len(s) - 1; j >= 0; j-- {
			v := s[j]
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
			if pos = emitTagBackward(buf, pos, wt16, aux, w); pos < 0 {
				return 0, errSizeMismatch
			}
		}
		return pos, nil
	case opInt32Slice:
		s := *(*[]int32)(fp)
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
			if pos = emitTagBackward(buf, pos, wt16, aux, w); pos < 0 {
				return 0, errSizeMismatch
			}
		}
		return pos, nil
	case opUint32Slice:
		s := *(*[]uint32)(fp)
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
			if pos = emitTagBackward(buf, pos, wt16, aux, w); pos < 0 {
				return 0, errSizeMismatch
			}
		}
		return pos, nil
	}
	if pos = emitTagBackward(buf, pos, wt16, aux, w); pos < 0 {
		return 0, errSizeMismatch
	}
	return pos, nil
}

//go:noinline
func (mi *MessageInfo) marshalOneofBackward(buf []byte, pos int, fp unsafe.Pointer, ae *fastAuxEntry, opts marshalOptions) (int, error) {
	hdr := (*ifaceHeader)(fp)
	if hdr.Data == nil || hdr.Type == nil {
		return pos, nil
	}
	tab := ae.oneofTab
	dp := hdr.Data
	var err error
	for k := range tab {
		ov := &tab[k]
		if ov.itab != hdr.Type {
			continue
		}
		switch ov.op {
		case opOneofBool:
			if pos < 1 {
				return 0, errSizeMismatch
			}
			pos--
			if *(*bool)(dp) {
				buf[pos] = 1
			} else {
				buf[pos] = 0
			}
		case opOneofInt32:
			v := uint64(*(*int32)(dp))
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opOneofSint32:
			v := protowire.EncodeZigZag(int64(*(*int32)(dp)))
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opOneofUint32:
			v := uint64(*(*uint32)(dp))
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opOneofInt64, opOneofUint64:
			v := *(*uint64)(dp)
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opOneofSint64:
			v := protowire.EncodeZigZag(*(*int64)(dp))
			if v < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(v)
			} else if pos = putVarintBackwardSlow(buf, pos, v); pos < 0 {
				return 0, errSizeMismatch
			}
		case opOneofFixed32:
			if pos < 4 {
				return 0, errSizeMismatch
			}
			pos -= 4
			binary.LittleEndian.PutUint32(buf[pos:], *(*uint32)(dp))
		case opOneofFixed64:
			if pos < 8 {
				return 0, errSizeMismatch
			}
			pos -= 8
			binary.LittleEndian.PutUint64(buf[pos:], *(*uint64)(dp))
		case opOneofStringUTF8, opOneofString:
			pos, err = marshalStringBackward(buf, pos, *(*string)(dp), ov.op == opOneofStringUTF8)
			if err != nil {
				return 0, err
			}
		case opOneofBytes:
			v := *(*[]byte)(dp)
			lv := len(v)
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
		case opOneofMessage:
			cp := *(*unsafe.Pointer)(dp)
			end := pos
			if cp != nil {
				pos, err = mi.marshalChildBackward(buf, pos, ov.mi, pointer{p: cp}, opts)
				if err != nil {
					return 0, err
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
		default:
			if ov.cf.funcs.marshal == nil || ov.cf.funcs.size == nil {
				return pos, nil
			}
			sz := ov.cf.funcs.size(pointer{p: dp}, ov.cf, opts)
			if sz == 0 {
				return pos, nil
			}
			if pos < sz {
				return 0, errSizeMismatch
			}
			pos -= sz
			mopts := opts
			mopts.flags |= piface.MarshalUseCachedSize
			tmp := make([]byte, 0, sz)
			res, merr := ov.cf.funcs.marshal(tmp, pointer{p: dp}, ov.cf, mopts)
			if merr != nil {
				return 0, merr
			}
			if len(res) != sz {
				return 0, errFallbackTwoPass
			}
			copy(buf[pos:pos+sz], res)
			return pos, nil
		}
		if ov.wt16 != 0 {
			if ov.wt16 < 0x80 {
				if pos < 1 {
					return 0, errSizeMismatch
				}
				pos--
				buf[pos] = byte(ov.wt16)
			} else {
				if pos < 2 {
					return 0, errSizeMismatch
				}
				pos -= 2
				binary.LittleEndian.PutUint16(buf[pos:], ov.wt16)
			}
		} else if pos = putVarintBackwardSlow(buf, pos, uint64(ov.wiretag)); pos < 0 {
			return 0, errSizeMismatch
		}
		break
	}
	return pos, nil
}

//go:noinline
func marshalFallbackBackward(buf []byte, pos int, fp unsafe.Pointer, ae *fastAuxEntry, opts marshalOptions) (int, error) {
	cf := ae.cf
	if cf.funcs.marshal == nil || cf.funcs.size == nil {
		return pos, nil
	}
	fptr := pointer{p: fp}
	if ae.flags&auxFlagIsPointer != 0 && ae.flags&auxFlagIsLazy == 0 && fptr.Elem().IsNil() {
		return pos, nil
	}
	sz := cf.funcs.size(fptr, cf, opts)
	if sz == 0 {
		return pos, nil
	}
	if pos < sz {
		return 0, errSizeMismatch
	}
	pos -= sz
	mopts := opts
	mopts.flags |= piface.MarshalUseCachedSize
	tmp := make([]byte, 0, sz)
	res, merr := cf.funcs.marshal(tmp, fptr, cf, mopts)
	if merr != nil {
		return 0, merr
	}
	if len(res) != sz {
		return 0, errFallbackTwoPass
	}
	copy(buf[pos:pos+sz], res)
	return pos, nil
}

func decodeStringVal(sb []byte, checkUTF8, aliasStrings bool, slab *stringSlab) (string, bool) {
	if aliasStrings {
		if checkUTF8 {
			n := len(sb)
			if n > 0 {
				if n <= 16 {
					if n >= 8 {
						if (binary.LittleEndian.Uint64(sb)|binary.LittleEndian.Uint64(sb[n-8:]))&asciiMask64 != 0 && !validUTF8BytesSlow(sb) {
							return "", false
						}
					} else if n >= 4 {
						if (binary.LittleEndian.Uint32(sb)|binary.LittleEndian.Uint32(sb[n-4:]))&asciiMask32 != 0 && !validUTF8BytesSlow(sb) {
							return "", false
						}
					} else if (sb[0]|sb[n>>1]|sb[n-1]) >= 0x80 && !validUTF8BytesSlow(sb) {
						return "", false
					}
				} else if !validUTF8BytesSlow(sb) {
					return "", false
				}
			}
		}
		return strs.UnsafeString(sb), true
	}
	if checkUTF8 {
		return slab.allocUTF8String(sb)
	}
	return slab.allocString(sb), true
}

// unmarshalPointerFast is a compact table-driven opcode VM for eager unmarshaling.
func (mi *MessageInfo) unmarshalPointerFast(b []byte, p pointer, groupTag protowire.Number, opts unmarshalOptions, arena *decodeArena) (out unmarshalOutput, err error) {
	initialized := true
	var requiredMask uint64
	var exts *map[int32]ExtensionField

	base := p.p
	uops := mi.unmarshalOps
	uopsLen := len(uops)
	fi := 0
	dense := mi.denseIdx
	denseLen := uint64(len(dense))
	aux := mi.fastAux
	alias := opts.AliasStringsAndBytes()
	aliasStrings := alias || arena == nil || arena.aliasStrings
	var slab *stringSlab
	if !aliasStrings {
		slab = &arena.str
	}
	hint := 0
	if arena != nil {
		hint = arena.str.hint
	}
	start := len(b)

	for len(b) > 0 {
		var w uint64
		var num protowire.Number
		var wtyp protowire.Type
		var num64 uint64

		b0 := b[0]
		if fi < uopsLen {
			if b0 < 0x80 {
				cw := uops[fi]
				if uint16(cw>>8) == uint16(b0) && fastOp(cw) != opFallback {
					b = b[1:]
					w = cw
					wtyp = protowire.Type(b0 & 7)
					fi++
					goto dispatchFast
				}
				if fi+1 < uopsLen {
					cw2 := uops[fi+1]
					if uint16(cw2>>8) == uint16(b0) && fastOp(cw2) != opFallback {
						b = b[1:]
						w = cw2
						wtyp = protowire.Type(b0 & 7)
						fi += 2
						goto dispatchFast
					}
				}
			} else if len(b) >= 2 && b[1] < 0x80 {
				t16 := binary.LittleEndian.Uint16(b)
				cw := uops[fi]
				if uint16(cw>>8) == t16 && fastOp(cw) != opFallback {
					b = b[2:]
					w = cw
					wtyp = protowire.Type(b0 & 7)
					fi++
					goto dispatchFast
				}
				if fi+1 < uopsLen {
					cw2 := uops[fi+1]
					if uint16(cw2>>8) == t16 && fastOp(cw2) != opFallback {
						b = b[2:]
						w = cw2
						wtyp = protowire.Type(b0 & 7)
						fi += 2
						goto dispatchFast
					}
				}
			}
		}

		{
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
				if idx1 := dense[num64]; idx1 != 0 {
					idx := int(idx1 - 1)
					w = uops[idx]
					fi = idx + 1
					if fastOp(w) != opFallback {
						goto dispatchFast
					}
				}
			}
			goto dispatchFallback
		}

	dispatchFast:
		{
			fp := unsafe.Add(base, uintptr((w>>24)&fastWordMaxOffset))
			op := fastOp(w)
			switch op {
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
					slen, sn = consumeLenPrefixSlow(b)
					if sn < 0 {
						return out, errDecode
					}
				}
				if slen > uint64(len(b)-sn) {
					return out, errDecode
				}
				sb := b[sn : sn+int(slen)]
				if aliasStrings {
					if op == opStringNoZeroUTF8 {
						n := len(sb)
						if n > 0 {
							if n <= 32 {
								if n >= 8 {
									if n <= 16 {
										if (binary.LittleEndian.Uint64(sb)|binary.LittleEndian.Uint64(sb[n-8:]))&asciiMask64 != 0 && !validUTF8BytesSlow(sb) {
											return out, errInvalidUTF8{}
										}
									} else {
										w := binary.LittleEndian.Uint64(sb) | binary.LittleEndian.Uint64(sb[8:]) | binary.LittleEndian.Uint64(sb[n-16:]) | binary.LittleEndian.Uint64(sb[n-8:])
										if w&asciiMask64 != 0 && !validUTF8BytesSlow(sb) {
											return out, errInvalidUTF8{}
										}
									}
								} else if n >= 4 {
									if (binary.LittleEndian.Uint32(sb)|binary.LittleEndian.Uint32(sb[n-4:]))&asciiMask32 != 0 && !validUTF8BytesSlow(sb) {
										return out, errInvalidUTF8{}
									}
								} else if (sb[0]|sb[n>>1]|sb[n-1]) >= 0x80 && !validUTF8BytesSlow(sb) {
									return out, errInvalidUTF8{}
								}
							} else if !validUTF8BytesSlow(sb) {
								return out, errInvalidUTF8{}
							}
						}
					}
					*(*string)(fp) = strs.UnsafeString(sb)
				} else if op == opStringNoZeroUTF8 {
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

			case opPtrStringUTF8, opPtrString:
				if wtyp != protowire.BytesType {
					goto handleUnknown
				}
				var slen uint64
				var sn int
				if len(b) >= 1 && b[0] < 0x80 {
					slen = uint64(b[0])
					sn = 1
				} else {
					slen, sn = consumeLenPrefixSlow(b)
					if sn < 0 {
						return out, errDecode
					}
				}
				if slen > uint64(len(b)-sn) {
					return out, errDecode
				}
				sb := b[sn : sn+int(slen)]
				var s string
				if aliasStrings {
					if op == opPtrStringUTF8 {
						n := len(sb)
						if n > 0 {
							if n <= 16 {
								if n >= 8 {
									if (binary.LittleEndian.Uint64(sb)|binary.LittleEndian.Uint64(sb[n-8:]))&asciiMask64 != 0 && !validUTF8BytesSlow(sb) {
										return out, errInvalidUTF8{}
									}
								} else if n >= 4 {
									if (binary.LittleEndian.Uint32(sb)|binary.LittleEndian.Uint32(sb[n-4:]))&asciiMask32 != 0 && !validUTF8BytesSlow(sb) {
										return out, errInvalidUTF8{}
									}
								} else if (sb[0]|sb[n>>1]|sb[n-1]) >= 0x80 && !validUTF8BytesSlow(sb) {
									return out, errInvalidUTF8{}
								}
							} else if !validUTF8BytesSlow(sb) {
								return out, errInvalidUTF8{}
							}
						}
					}
					s = strs.UnsafeString(sb)
				} else if op == opPtrStringUTF8 {
					var ok bool
					s, ok = slab.allocUTF8String(sb)
					if !ok {
						return out, errInvalidUTF8{}
					}
				} else {
					s = slab.allocString(sb)
				}
				vp := (**string)(fp)
				if *vp == nil {
					*vp = arena.allocStrSlot()
				}
				**vp = s
				b = b[sn+int(slen):]
				continue

			case opInt64NoZero, opUint64NoZero, opInt32NoZero, opUint32NoZero, opBoolNoZero, opSint32NoZero, opSint64NoZero,
				opPtrInt64, opPtrUint64, opPtrInt32, opPtrUint32, opPtrBool, opPtrSint32, opPtrSint64,
				opOneofInt64, opOneofUint64, opOneofInt32, opOneofUint32, opOneofBool, opOneofSint32, opOneofSint64:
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
					word := binary.LittleEndian.Uint64(b)
					if m := ^word & 0x8080808080808080; m != 0 {
						x := word & (m ^ (m - 1))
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
				switch op {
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

				case opPtrInt64, opPtrUint64:
					vp := (**uint64)(fp)
					if *vp == nil {
						*vp = arena.allocU64Slot()
					}
					**vp = v
				case opPtrSint64:
					vp := (**int64)(fp)
					if *vp == nil {
						*vp = (*int64)(unsafe.Pointer(arena.allocU64Slot()))
					}
					**vp = protowire.DecodeZigZag(v)
				case opPtrInt32:
					vp := (**int32)(fp)
					if *vp == nil {
						*vp = (*int32)(unsafe.Pointer(arena.allocU64Slot()))
					}
					**vp = int32(v)
				case opPtrSint32:
					vp := (**int32)(fp)
					if *vp == nil {
						*vp = (*int32)(unsafe.Pointer(arena.allocU64Slot()))
					}
					**vp = int32(protowire.DecodeZigZag(v & math.MaxUint32))
				case opPtrUint32:
					vp := (**uint32)(fp)
					if *vp == nil {
						*vp = (*uint32)(unsafe.Pointer(arena.allocU64Slot()))
					}
					**vp = uint32(v)
				case opPtrBool:
					vp := (**bool)(fp)
					if *vp == nil {
						*vp = (*bool)(unsafe.Pointer(arena.allocU64Slot()))
					}
					**vp = v != 0

				default:
					// Oneof varint scalar wrapper.
					ov := aux[w>>48].oneofVar
					hdr := (*ifaceHeader)(fp)
					var dp unsafe.Pointer
					if hdr.Type == ov.itab && hdr.Data != nil {
						dp = hdr.Data
					} else {
						dp = unsafe.Pointer(arena.allocU64Slot())
						*hdr = ifaceHeader{Type: ov.itab, Data: dp}
					}
					switch op {
					case opOneofInt64, opOneofUint64:
						*(*uint64)(dp) = v
					case opOneofSint64:
						*(*int64)(dp) = protowire.DecodeZigZag(v)
					case opOneofInt32:
						*(*int32)(dp) = int32(v)
					case opOneofSint32:
						*(*int32)(dp) = int32(protowire.DecodeZigZag(v & math.MaxUint32))
					case opOneofUint32:
						*(*uint32)(dp) = uint32(v)
					case opOneofBool:
						*(*bool)(dp) = v != 0
					}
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
				*(*uint64)(fp) = binary.LittleEndian.Uint64(b)
				b = b[8:]
				continue

			case opPtrFixed64:
				if wtyp != protowire.Fixed64Type {
					goto handleUnknown
				}
				if len(b) < 8 {
					return out, errDecode
				}
				vp := (**uint64)(fp)
				if *vp == nil {
					*vp = arena.allocU64Slot()
				}
				**vp = binary.LittleEndian.Uint64(b)
				b = b[8:]
				continue

			case opOneofFixed64:
				if wtyp != protowire.Fixed64Type {
					goto handleUnknown
				}
				if len(b) < 8 {
					return out, errDecode
				}
				ov := aux[w>>48].oneofVar
				hdr := (*ifaceHeader)(fp)
				var dp unsafe.Pointer
				if hdr.Type == ov.itab && hdr.Data != nil {
					dp = hdr.Data
				} else {
					dp = unsafe.Pointer(arena.allocU64Slot())
					*hdr = ifaceHeader{Type: ov.itab, Data: dp}
				}
				*(*uint64)(dp) = binary.LittleEndian.Uint64(b)
				b = b[8:]
				continue

			case opFloatNoZero, opFixed32NoZero, opSfixed32NoZero:
				if wtyp != protowire.Fixed32Type {
					goto handleUnknown
				}
				if len(b) < 4 {
					return out, errDecode
				}
				*(*uint32)(fp) = binary.LittleEndian.Uint32(b)
				b = b[4:]
				continue

			case opPtrFixed32:
				if wtyp != protowire.Fixed32Type {
					goto handleUnknown
				}
				if len(b) < 4 {
					return out, errDecode
				}
				vp := (**uint32)(fp)
				if *vp == nil {
					*vp = (*uint32)(unsafe.Pointer(arena.allocU64Slot()))
				}
				**vp = binary.LittleEndian.Uint32(b)
				b = b[4:]
				continue

			case opOneofFixed32:
				if wtyp != protowire.Fixed32Type {
					goto handleUnknown
				}
				if len(b) < 4 {
					return out, errDecode
				}
				ov := aux[w>>48].oneofVar
				hdr := (*ifaceHeader)(fp)
				var dp unsafe.Pointer
				if hdr.Type == ov.itab && hdr.Data != nil {
					dp = hdr.Data
				} else {
					dp = unsafe.Pointer(arena.allocU64Slot())
					*hdr = ifaceHeader{Type: ov.itab, Data: dp}
				}
				*(*uint32)(dp) = binary.LittleEndian.Uint32(b)
				b = b[4:]
				continue

			case opBytesNoZero, opBytesPresence:
				if wtyp != protowire.BytesType {
					goto handleUnknown
				}
				var slen uint64
				var sn int
				if len(b) >= 1 && b[0] < 0x80 {
					slen = uint64(b[0])
					sn = 1
				} else {
					slen, sn = consumeLenPrefixSlow(b)
					if sn < 0 {
						return out, errDecode
					}
				}
				if slen > uint64(len(b)-sn) {
					return out, errDecode
				}
				sb := b[sn : sn+int(slen)]
				nonNilEmpty := op == opBytesPresence
				if alias {
					if len(sb) > 0 {
						*(*[]byte)(fp) = sb[:len(sb):len(sb)]
					} else if nonNilEmpty {
						*(*[]byte)(fp) = emptyBuf[:]
					} else {
						*(*[]byte)(fp) = nil
					}
				} else if arena != nil {
					*(*[]byte)(fp) = arena.bytes.allocBytes(sb, hint, nonNilEmpty)
				} else if len(sb) == 0 {
					if nonNilEmpty {
						*(*[]byte)(fp) = emptyBuf[:]
					} else {
						*(*[]byte)(fp) = nil
					}
				} else {
					*(*[]byte)(fp) = append(([]byte)(nil), sb...)
				}
				b = b[sn+int(slen):]
				continue

			case opOneofStringUTF8, opOneofString:
				if wtyp != protowire.BytesType {
					goto handleUnknown
				}
				var slen uint64
				var sn int
				if len(b) >= 1 && b[0] < 0x80 {
					slen = uint64(b[0])
					sn = 1
				} else {
					slen, sn = consumeLenPrefixSlow(b)
					if sn < 0 {
						return out, errDecode
					}
				}
				if slen > uint64(len(b)-sn) {
					return out, errDecode
				}
				sb := b[sn : sn+int(slen)]
				var s string
				if aliasStrings {
					if op == opOneofStringUTF8 {
						n := len(sb)
						if n > 0 {
							if n <= 16 {
								if n >= 8 {
									if (binary.LittleEndian.Uint64(sb)|binary.LittleEndian.Uint64(sb[n-8:]))&asciiMask64 != 0 && !validUTF8BytesSlow(sb) {
										return out, errInvalidUTF8{}
									}
								} else if n >= 4 {
									if (binary.LittleEndian.Uint32(sb)|binary.LittleEndian.Uint32(sb[n-4:]))&asciiMask32 != 0 && !validUTF8BytesSlow(sb) {
										return out, errInvalidUTF8{}
									}
								} else if (sb[0]|sb[n>>1]|sb[n-1]) >= 0x80 && !validUTF8BytesSlow(sb) {
									return out, errInvalidUTF8{}
								}
							} else if !validUTF8BytesSlow(sb) {
								return out, errInvalidUTF8{}
							}
						}
					}
					s = strs.UnsafeString(sb)
				} else if op == opOneofStringUTF8 {
					var ok bool
					s, ok = slab.allocUTF8String(sb)
					if !ok {
						return out, errInvalidUTF8{}
					}
				} else {
					s = slab.allocString(sb)
				}
				ov := aux[w>>48].oneofVar
				hdr := (*ifaceHeader)(fp)
				if hdr.Type == ov.itab && hdr.Data != nil {
					*(*string)(hdr.Data) = s
				} else {
					sp := arena.allocStrSlot()
					*sp = s
					*hdr = ifaceHeader{Type: ov.itab, Data: unsafe.Pointer(sp)}
				}
				b = b[sn+int(slen):]
				continue

			case opOneofBytes:
				if wtyp != protowire.BytesType {
					goto handleUnknown
				}
				var slen uint64
				var sn int
				if len(b) >= 1 && b[0] < 0x80 {
					slen = uint64(b[0])
					sn = 1
				} else {
					slen, sn = consumeLenPrefixSlow(b)
					if sn < 0 {
						return out, errDecode
					}
				}
				if slen > uint64(len(b)-sn) {
					return out, errDecode
				}
				sb := b[sn : sn+int(slen)]
				var bs []byte
				if alias {
					bs = sb[:len(sb):len(sb)]
				} else if arena != nil {
					bs = arena.bytes.allocBytes(sb, hint, true)
				} else {
					bs = append(emptyBuf[:], sb...)
				}
				ov := aux[w>>48].oneofVar
				hdr := (*ifaceHeader)(fp)
				if hdr.Type == ov.itab && hdr.Data != nil {
					*(*[]byte)(hdr.Data) = bs
				} else {
					bp := arena.allocBytesSlot()
					*bp = bs
					*hdr = ifaceHeader{Type: ov.itab, Data: unsafe.Pointer(bp)}
				}
				b = b[sn+int(slen):]
				continue

			case opOneofMessage:
				if wtyp != protowire.BytesType {
					goto handleUnknown
				}
				var slen uint64
				var sn int
				if len(b) >= 1 && b[0] < 0x80 {
					slen = uint64(b[0])
					sn = 1
				} else {
					slen, sn = consumeLenPrefixSlow(b)
					if sn < 0 {
						return out, errDecode
					}
				}
				if slen > uint64(len(b)-sn) {
					return out, errDecode
				}
				ov := aux[w>>48].oneofVar
				cmi := ov.mi
				cmi.init()
				hdr := (*ifaceHeader)(fp)
				var slot *pointer
				var child pointer
				reused := hdr.Type == ov.itab && hdr.Data != nil
				if reused {
					slot = (*pointer)(hdr.Data)
					child = *slot
					if child.IsNil() {
						if arena != nil && arena.lastIdx != 0 {
							e := &arena.structs[arena.lastIdx-1]
							if e.mi == cmi && e.idx < e.cap {
								child = pointer{p: unsafe.Add(e.base, uintptr(e.idx)*cmi.elemSize)}
								e.idx++
							} else {
								child = arena.allocStructSlow(cmi)
							}
						} else {
							child = arena.allocStructSlow(cmi)
						}
						*slot = child
					}
				} else {
					slot = arena.allocPtrSlot()
					if arena != nil && arena.lastIdx != 0 {
						e := &arena.structs[arena.lastIdx-1]
						if e.mi == cmi && e.idx < e.cap {
							child = pointer{p: unsafe.Add(e.base, uintptr(e.idx)*cmi.elemSize)}
							e.idx++
						} else {
							child = arena.allocStructSlow(cmi)
						}
					} else {
						child = arena.allocStructSlow(cmi)
					}
					*slot = child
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
				if ov.flags&auxFlagHasInitCheck != 0 && !o.initialized {
					initialized = false
				}
				if !reused {
					*hdr = ifaceHeader{Type: ov.itab, Data: unsafe.Pointer(slot)}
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
					slen, sn = consumeLenPrefixSlow(b)
					if sn < 0 {
						return out, errDecode
					}
				}
				if slen > uint64(len(b)-sn) {
					return out, errDecode
				}
				ae := &aux[w>>48]
				cmi := ae.mi
				fptr := pointer{p: fp}
				child := fptr.Elem()
				if child.IsNil() {
					cmi.init()
					if arena != nil && arena.lastIdx != 0 {
						e := &arena.structs[arena.lastIdx-1]
						if e.mi == cmi && e.idx < e.cap {
							child = pointer{p: unsafe.Add(e.base, uintptr(e.idx)*cmi.elemSize)}
							e.idx++
						} else {
							child = arena.allocStructSlow(cmi)
						}
					} else {
						child = arena.allocStructSlow(cmi)
					}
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
				if w&fastWordHasSpecial != 0 {
					if mi.numRequiredFields > 0 {
						requiredMask |= ae.cf.validation.requiredBit
					}
					if ae.flags&auxFlagHasInitCheck != 0 && !o.initialized {
						initialized = false
					}
				}
				b = b[sn+int(slen):]
				continue

			case opMessageSlice, opOpaqueMessageSlice:
				if wtyp != protowire.BytesType {
					goto handleUnknown
				}
				ae := &aux[w>>48]
				cmi := ae.mi
				cmi.init()
				var sp *[]pointer
				if op == opOpaqueMessageSlice {
					pp := (*unsafe.Pointer)(fp)
					if *pp == nil {
						*pp = pointerOfValue(reflect.New(ae.cf.ft.Elem())).p
					}
					sp = (*[]pointer)(*pp)
				} else {
					sp = (*[]pointer)(fp)
				}
				wt16 := uint16(w >> 8)
				count := 1
				tagSkip := 1
				if wt16 != 0 {
					if wt16 < 0x80 {
						count = countConsecutiveLenDelim(b, byte(wt16))
					} else {
						count = countConsecutiveLenDelim2B(b, wt16)
						tagSkip = 2
					}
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
				hasInitChk := ae.flags&auxFlagHasInitCheck != 0
				s := (*sp)[:oldLen+count]
				for k := 0; k < count; k++ {
					if k > 0 {
						b = b[tagSkip:]
					}
					var slen uint64
					var sn int
					if len(b) >= 1 && b[0] < 0x80 {
						slen = uint64(b[0])
						sn = 1
					} else {
						slen, sn = consumeLenPrefixSlow(b)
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
					if hasInitChk && !o.initialized {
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
				checkUTF8 := op == opStringSliceUTF8
				wt16 := uint16(w >> 8)
				count := 1
				tagSkip := 1
				if wt16 != 0 {
					if wt16 < 0x80 {
						count = countConsecutiveLenDelim(b, byte(wt16))
					} else {
						count = countConsecutiveLenDelim2B(b, wt16)
						tagSkip = 2
					}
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
						b = b[tagSkip:]
					}
					var slen uint64
					var sn int
					if len(b) >= 1 && b[0] < 0x80 {
						slen = uint64(b[0])
						sn = 1
					} else {
						slen, sn = consumeLenPrefixSlow(b)
						if sn < 0 {
							*sp = s[:oldLen+k]
							return out, errDecode
						}
					}
					if slen > uint64(len(b)-sn) {
						*sp = s[:oldLen+k]
						return out, errDecode
					}
					str, ok := decodeStringVal(b[sn:sn+int(slen)], checkUTF8, aliasStrings, slab)
					if !ok {
						*sp = s[:oldLen+k]
						return out, errInvalidUTF8{}
					}
					s[oldLen+k] = str
					b = b[sn+int(slen):]
				}
				*sp = s
				continue

			case opBytesSlice:
				if wtyp != protowire.BytesType {
					goto handleUnknown
				}
				var bn int
				bn, err = unmarshalBytesSliceFast(b, fp, uint16(w>>8), alias, arena, hint)
				if err != nil {
					return out, err
				}
				b = b[bn:]
				continue

			case opMapStringStringUTF8, opMapStringStringNoUTF8:
				mp := (*map[string]string)(fp)
				if opts.depth <= 0 {
					if *mp == nil {
						initStrStrMapField(fp, arena, 0)
					}
					return out, errRecursionDepth
				}
				if wtyp != protowire.BytesType {
					if *mp == nil {
						initStrStrMapField(fp, arena, 0)
					}
					goto handleUnknown
				}
				wt16 := uint16(w >> 8)
				if *mp == nil {
					cntHint := 0
					if len(b) >= 64 && wt16 != 0 && wt16 < 0x80 {
						cntHint = countConsecutiveLenDelim(b, byte(wt16))
					}
					initStrStrMapField(fp, arena, cntHint)
				}
				m := *mp
				checkUTF8 := op == opMapStringStringUTF8
				for {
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
										key, ok := decodeStringVal(eb[2:voff], checkUTF8, aliasStrings, slab)
										if !ok {
											return out, errInvalidUTF8{}
										}
										val, ok := decodeStringVal(eb[voff+2:], checkUTF8, aliasStrings, slab)
										if !ok {
											return out, errInvalidUTF8{}
										}
										m[key] = val
										b = b[1+el:]
										goto nextMapStrStr
									}
								}
							}
						}
					}
					{
						var totalN int
						totalN, err = unmarshalMapStrStrEntrySlow(b, m, checkUTF8, aliasStrings, slab)
						if err != nil {
							return out, err
						}
						b = b[totalN:]
					}
				nextMapStrStr:
					if wt16 != 0 {
						if wt16 < 0x80 {
							if len(b) > 0 && b[0] == byte(wt16) {
								b = b[1:]
								continue
							}
						} else if len(b) >= 2 && binary.LittleEndian.Uint16(b) == wt16 {
							b = b[2:]
							continue
						}
					}
					break
				}
				continue

			case opMapStringInt64UTF8, opMapStringInt64NoUTF8:
				if opts.depth <= 0 || wtyp != protowire.BytesType {
					if *(*map[string]int64)(fp) == nil {
						initStrI64MapField(fp, arena, 0)
					}
					if opts.depth <= 0 {
						return out, errRecursionDepth
					}
					goto handleUnknown
				}
				var mn int
				mn, err = unmarshalMapStrI64Fast(b, fp, uint16(w>>8), op == opMapStringInt64UTF8, aliasStrings, slab, arena)
				if err != nil {
					return out, err
				}
				b = b[mn:]
				continue

			case opMapStringMessageUTF8, opMapStringMessageNoUTF8:
				if opts.depth <= 0 || wtyp != protowire.BytesType {
					if *(*map[string]unsafe.Pointer)(fp) == nil {
						initStrPtrMapField(fp, arena, 0)
					}
					if opts.depth <= 0 {
						return out, errRecursionDepth
					}
					goto handleUnknown
				}
				var mn int
				mn, err = mi.unmarshalMapStrMsgFast(b, fp, uint16(w>>8), aux[w>>48].mi, op == opMapStringMessageUTF8, aliasStrings, slab, arena, opts)
				if err != nil {
					return out, err
				}
				b = b[mn:]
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
						if oldLen == 0 && isLittleEndian {
							var p0 unsafe.Pointer
							if arena != nil {
								p0 = arena.bytes.allocScalarBytes(len(vb), hint)
							}
							if p0 != nil {
								copy(unsafe.Slice((*byte)(p0), len(vb)), vb)
								*sp = unsafe.Slice((*uint64)(p0), cnt)
							} else if len(vb) >= 16 {
								buf := make([]byte, len(vb))
								copy(buf, vb)
								p0 = unsafe.Pointer(unsafe.SliceData(buf))
								if uintptr(p0)&7 == 0 {
									*sp = unsafe.Slice((*uint64)(p0), cnt)
								} else {
									*sp = slices.Grow(*sp, cnt)[:cnt]
									copy(unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(*sp))), len(vb)), vb)
								}
							} else {
								*sp = slices.Grow(*sp, cnt)[:cnt]
								copy(unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(*sp))), len(vb)), vb)
							}
						} else {
							*sp = slices.Grow(*sp, cnt)[:oldLen+cnt]
							if isLittleEndian {
								copy(unsafe.Slice((*byte)(unsafe.Pointer(&(*sp)[oldLen])), len(vb)), vb)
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
						if oldLen == 0 && isLittleEndian {
							var p0 unsafe.Pointer
							if arena != nil {
								p0 = arena.bytes.allocScalarBytes(len(vb), hint)
							}
							if p0 != nil {
								copy(unsafe.Slice((*byte)(p0), len(vb)), vb)
								*sp = unsafe.Slice((*uint32)(p0), cnt)
							} else if len(vb) >= 16 {
								buf := make([]byte, len(vb))
								copy(buf, vb)
								p0 = unsafe.Pointer(unsafe.SliceData(buf))
								if uintptr(p0)&3 == 0 {
									*sp = unsafe.Slice((*uint32)(p0), cnt)
								} else {
									*sp = slices.Grow(*sp, cnt)[:cnt]
									copy(unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(*sp))), len(vb)), vb)
								}
							} else {
								*sp = slices.Grow(*sp, cnt)[:cnt]
								copy(unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(*sp))), len(vb)), vb)
							}
						} else {
							*sp = slices.Grow(*sp, cnt)[:oldLen+cnt]
							if isLittleEndian {
								copy(unsafe.Slice((*byte)(unsafe.Pointer(&(*sp)[oldLen])), len(vb)), vb)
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

			case opInt64PackedSlice, opUint64PackedSlice, opInt64Slice, opUint64Slice:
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
							var p0 unsafe.Pointer
							if arena != nil {
								p0 = arena.bytes.allocScalarBytes(cnt*8, hint)
							}
							if p0 != nil {
								*sp = unsafe.Slice((*int64)(p0), cnt)
							} else {
								*sp = make([]int64, cnt)
							}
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
				wt16 := uint16(w >> 8)
				for {
					var v uint64
					var vn int
					if len(b) >= 1 && b[0] < 0x80 {
						v = uint64(b[0])
						vn = 1
					} else {
						v, vn = protowire.ConsumeVarint(b)
						if vn < 0 {
							return out, errDecode
						}
					}
					*sp = append(*sp, int64(v))
					b = b[vn:]
					if (op == opInt64Slice || op == opUint64Slice) && wt16 != 0 {
						if wt16 < 0x80 {
							if len(b) > 0 && b[0] == byte(wt16) {
								b = b[1:]
								continue
							}
						} else if len(b) >= 2 && binary.LittleEndian.Uint16(b) == wt16 {
							b = b[2:]
							continue
						}
					}
					break
				}
				continue

			case opInt32PackedSlice, opUint32PackedSlice, opInt32Slice, opUint32Slice:
				sp := (*[]int32)(fp)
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
							var p0 unsafe.Pointer
							if arena != nil {
								p0 = arena.bytes.allocScalarBytes(cnt*4, hint)
							}
							if p0 != nil {
								*sp = unsafe.Slice((*int32)(p0), cnt)
							} else {
								*sp = make([]int32, cnt)
							}
						} else {
							*sp = slices.Grow(*sp, cnt)[:oldLen+cnt]
						}
						if !decodePackedInt32((*sp)[oldLen:], vb) {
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
				wt16 := uint16(w >> 8)
				for {
					var v uint64
					var vn int
					if len(b) >= 1 && b[0] < 0x80 {
						v = uint64(b[0])
						vn = 1
					} else {
						v, vn = protowire.ConsumeVarint(b)
						if vn < 0 {
							return out, errDecode
						}
					}
					*sp = append(*sp, int32(v))
					b = b[vn:]
					if (op == opInt32Slice || op == opUint32Slice) && wt16 != 0 {
						if wt16 < 0x80 {
							if len(b) > 0 && b[0] == byte(wt16) {
								b = b[1:]
								continue
							}
						} else if len(b) >= 2 && binary.LittleEndian.Uint16(b) == wt16 {
							b = b[2:]
							continue
						}
					}
					break
				}
				continue

			case opSint64PackedSlice, opSint32PackedSlice, opBoolPackedSlice:
				var sn int
				var unknown bool
				sn, unknown, err = unmarshalOtherPackedSliceFast(b, fp, op, wtyp, arena, hint)
				if err != nil {
					return out, err
				}
				if unknown {
					goto handleUnknown
				}
				b = b[sn:]
				continue
			}
		}

	dispatchFallback:
		{
			var fn int
			var unknown bool
			fn, unknown, err = mi.unmarshalFallbackField(b, p, num, num64, wtyp, opts, &exts, &requiredMask, &initialized)
			if err != nil {
				return out, err
			}
			if unknown {
				goto handleUnknown
			}
			b = b[fn:]
			continue
		}

	handleUnknown:
		{
			un := mi.consumeUnknownFast(b, p, num, wtyp, w, aux, opts)
			if un < 0 {
				return out, errDecode
			}
			b = b[un:]
		}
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

//go:noinline
func unmarshalBytesSliceFast(b []byte, fp unsafe.Pointer, wt16 uint16, alias bool, arena *decodeArena, hint int) (int, error) {
	start := len(b)
	sp := (*[][]byte)(fp)
	count := 1
	tagSkip := 1
	if wt16 != 0 {
		if wt16 < 0x80 {
			count = countConsecutiveLenDelim(b, byte(wt16))
		} else {
			count = countConsecutiveLenDelim2B(b, wt16)
			tagSkip = 2
		}
	}
	oldLen := len(*sp)
	if *sp == nil {
		*sp = arena.allocBytesSlice(count)
	} else {
		*sp = slices.Grow(*sp, count)
	}
	s := (*sp)[:oldLen+count]
	for k := 0; k < count; k++ {
		if k > 0 {
			b = b[tagSkip:]
		}
		var slen uint64
		var sn int
		if len(b) >= 1 && b[0] < 0x80 {
			slen = uint64(b[0])
			sn = 1
		} else {
			slen, sn = consumeLenPrefixSlow(b)
			if sn < 0 {
				*sp = s[:oldLen+k]
				return 0, errDecode
			}
		}
		if slen > uint64(len(b)-sn) {
			*sp = s[:oldLen+k]
			return 0, errDecode
		}
		sb := b[sn : sn+int(slen)]
		if alias {
			s[oldLen+k] = sb[:len(sb):len(sb)]
		} else if arena != nil {
			s[oldLen+k] = arena.bytes.allocBytes(sb, hint, true)
		} else {
			s[oldLen+k] = append(emptyBuf[:], sb...)
		}
		b = b[sn+int(slen):]
	}
	*sp = s
	return start - len(b), nil
}

//go:noinline
func unmarshalMapStrStrEntrySlow(b []byte, m map[string]string, checkUTF8, aliasStrings bool, slab *stringSlab) (int, error) {
	var entryLen uint64
	var en int
	if len(b) >= 1 && b[0] < 0x80 {
		entryLen = uint64(b[0])
		en = 1
	} else {
		entryLen, en = consumeLenPrefixSlow(b)
		if en < 0 {
			return 0, errDecode
		}
	}
	if entryLen > uint64(len(b)-en) {
		return 0, errDecode
	}
	totalN := en + int(entryLen)
	eb := b[en:totalN]
	var key, val string
	for len(eb) > 0 {
		etag := eb[0]
		if etag == 0x0a || etag == 0x12 {
			eb = eb[1:]
			var slen uint64
			var sn int
			if len(eb) >= 1 && eb[0] < 0x80 {
				slen = uint64(eb[0])
				sn = 1
			} else {
				slen, sn = consumeLenPrefixSlow(eb)
				if sn < 0 {
					return 0, errDecode
				}
			}
			if slen > uint64(len(eb)-sn) {
				return 0, errDecode
			}
			s, ok := decodeStringVal(eb[sn:sn+int(slen)], checkUTF8, aliasStrings, slab)
			if !ok {
				return 0, errInvalidUTF8{}
			}
			if etag == 0x0a {
				key = s
			} else {
				val = s
			}
			eb = eb[sn+int(slen):]
			continue
		}
		enum, ewt, etn := protowire.ConsumeTag(eb)
		if etn < 0 || enum > protowire.MaxValidNumber {
			return 0, errDecode
		}
		eb = eb[etn:]
		switch {
		case enum == genid.MapEntry_Key_field_number && ewt == protowire.BytesType:
			sb, sn := protowire.ConsumeBytes(eb)
			if sn < 0 {
				return 0, errDecode
			}
			var ok bool
			key, ok = decodeStringVal(sb, checkUTF8, aliasStrings, slab)
			if !ok {
				return 0, errInvalidUTF8{}
			}
			eb = eb[sn:]
		case enum == genid.MapEntry_Value_field_number && ewt == protowire.BytesType:
			sb, sn := protowire.ConsumeBytes(eb)
			if sn < 0 {
				return 0, errDecode
			}
			var ok bool
			val, ok = decodeStringVal(sb, checkUTF8, aliasStrings, slab)
			if !ok {
				return 0, errInvalidUTF8{}
			}
			eb = eb[sn:]
		default:
			sn := protowire.ConsumeFieldValue(enum, ewt, eb)
			if sn < 0 {
				return 0, errDecode
			}
			eb = eb[sn:]
		}
	}
	m[key] = val
	return totalN, nil
}

//go:noinline
func unmarshalMapStrI64Fast(b []byte, fp unsafe.Pointer, wt16 uint16, checkUTF8, aliasStrings bool, slab *stringSlab, arena *decodeArena) (int, error) {
	start := len(b)
	mp := (*map[string]int64)(fp)
	if *mp == nil {
		cntHint := 0
		if len(b) >= 64 && wt16 != 0 && wt16 < 0x80 {
			cntHint = countConsecutiveLenDelim(b, byte(wt16))
		}
		initStrI64MapField(fp, arena, cntHint)
	}
	m := *mp
	for {
		var entryLen uint64
		var en int
		if len(b) >= 1 && b[0] < 0x80 {
			entryLen = uint64(b[0])
			en = 1
		} else {
			entryLen, en = consumeLenPrefixSlow(b)
			if en < 0 {
				return 0, errDecode
			}
		}
		if entryLen > uint64(len(b)-en) {
			return 0, errDecode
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
					slen, sn = consumeLenPrefixSlow(eb)
					if sn < 0 {
						return 0, errDecode
					}
				}
				if slen > uint64(len(eb)-sn) {
					return 0, errDecode
				}
				var ok bool
				key, ok = decodeStringVal(eb[sn:sn+int(slen)], checkUTF8, aliasStrings, slab)
				if !ok {
					return 0, errInvalidUTF8{}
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
						return 0, errDecode
					}
					val = int64(v)
					eb = eb[vn:]
				}
				continue
			}
			enum, ewt, etn := protowire.ConsumeTag(eb)
			if etn < 0 || enum > protowire.MaxValidNumber {
				return 0, errDecode
			}
			eb = eb[etn:]
			switch {
			case enum == genid.MapEntry_Key_field_number && ewt == protowire.BytesType:
				sb, sn := protowire.ConsumeBytes(eb)
				if sn < 0 {
					return 0, errDecode
				}
				var ok bool
				key, ok = decodeStringVal(sb, checkUTF8, aliasStrings, slab)
				if !ok {
					return 0, errInvalidUTF8{}
				}
				eb = eb[sn:]
			case enum == genid.MapEntry_Value_field_number && ewt == protowire.VarintType:
				v, vn := protowire.ConsumeVarint(eb)
				if vn < 0 {
					return 0, errDecode
				}
				val = int64(v)
				eb = eb[vn:]
			default:
				sn := protowire.ConsumeFieldValue(enum, ewt, eb)
				if sn < 0 {
					return 0, errDecode
				}
				eb = eb[sn:]
			}
		}
		m[key] = val
		b = b[totalN:]
		if wt16 != 0 {
			if wt16 < 0x80 {
				if len(b) > 0 && b[0] == byte(wt16) {
					b = b[1:]
					continue
				}
			} else if len(b) >= 2 && binary.LittleEndian.Uint16(b) == wt16 {
				b = b[2:]
				continue
			}
		}
		break
	}
	return start - len(b), nil
}

//go:noinline
func (mi *MessageInfo) unmarshalMapStrMsgFast(b []byte, fp unsafe.Pointer, wt16 uint16, cmi *MessageInfo, checkUTF8, aliasStrings bool, slab *stringSlab, arena *decodeArena, opts unmarshalOptions) (int, error) {
	start := len(b)
	mp := (*map[string]unsafe.Pointer)(fp)
	if *mp == nil {
		cntHint := 0
		if len(b) >= 64 && wt16 != 0 && wt16 < 0x80 {
			cntHint = countConsecutiveLenDelim(b, byte(wt16))
		}
		initStrPtrMapField(fp, arena, cntHint)
	}
	m := *mp
	cmi.init()
	childFast := cmi.canFastVM
	entryOpts := opts
	entryOpts.depth--
	for {
		var entryLen uint64
		var en int
		if len(b) >= 1 && b[0] < 0x80 {
			entryLen = uint64(b[0])
			en = 1
		} else {
			entryLen, en = consumeLenPrefixSlow(b)
			if en < 0 {
				return 0, errDecode
			}
		}
		if entryLen > uint64(len(b)-en) {
			return 0, errDecode
		}
		totalN := en + int(entryLen)
		eb := b[en:totalN]
		var key string
		var valChild pointer
		if arena != nil && arena.lastIdx != 0 {
			e := &arena.structs[arena.lastIdx-1]
			if e.mi == cmi && e.idx < e.cap {
				valChild = pointer{p: unsafe.Add(e.base, uintptr(e.idx)*cmi.elemSize)}
				e.idx++
			} else {
				valChild = arena.allocStructSlow(cmi)
			}
		} else {
			valChild = arena.allocStructSlow(cmi)
		}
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
					slen, sn = consumeLenPrefixSlow(eb)
					if sn < 0 {
						return 0, errDecode
					}
				}
				if slen > uint64(len(eb)-sn) {
					return 0, errDecode
				}
				var ok bool
				key, ok = decodeStringVal(eb[sn:sn+int(slen)], checkUTF8, aliasStrings, slab)
				if !ok {
					return 0, errInvalidUTF8{}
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
					slen, sn = consumeLenPrefixSlow(eb)
					if sn < 0 {
						return 0, errDecode
					}
				}
				if slen > uint64(len(eb)-sn) {
					return 0, errDecode
				}
				var merr error
				if childFast {
					if entryOpts.depth <= 0 {
						return 0, errRecursionDepth
					}
					childOpts := entryOpts
					childOpts.depth--
					_, merr = cmi.unmarshalPointerFast(eb[sn:sn+int(slen)], valChild, 0, childOpts, arena)
				} else {
					_, merr = cmi.unmarshalPointer(eb[sn:sn+int(slen)], valChild, 0, entryOpts)
				}
				if merr != nil {
					return 0, merr
				}
				eb = eb[sn+int(slen):]
				continue
			}
			enum, ewt, etn := protowire.ConsumeTag(eb)
			if etn < 0 || enum > protowire.MaxValidNumber {
				return 0, errDecode
			}
			eb = eb[etn:]
			switch {
			case enum == genid.MapEntry_Key_field_number && ewt == protowire.BytesType:
				sb, sn := protowire.ConsumeBytes(eb)
				if sn < 0 {
					return 0, errDecode
				}
				var ok bool
				key, ok = decodeStringVal(sb, checkUTF8, aliasStrings, slab)
				if !ok {
					return 0, errInvalidUTF8{}
				}
				eb = eb[sn:]
			case enum == genid.MapEntry_Value_field_number && ewt == protowire.BytesType:
				vb, sn := protowire.ConsumeBytes(eb)
				if sn < 0 {
					return 0, errDecode
				}
				var merr error
				if childFast {
					if entryOpts.depth <= 0 {
						return 0, errRecursionDepth
					}
					childOpts := entryOpts
					childOpts.depth--
					_, merr = cmi.unmarshalPointerFast(vb, valChild, 0, childOpts, arena)
				} else {
					_, merr = cmi.unmarshalPointer(vb, valChild, 0, entryOpts)
				}
				if merr != nil {
					return 0, merr
				}
				eb = eb[sn:]
			default:
				sn := protowire.ConsumeFieldValue(enum, ewt, eb)
				if sn < 0 {
					return 0, errDecode
				}
				eb = eb[sn:]
			}
		}
		m[key] = valChild.p
		b = b[totalN:]
		if wt16 != 0 {
			if wt16 < 0x80 {
				if len(b) > 0 && b[0] == byte(wt16) {
					b = b[1:]
					continue
				}
			} else if len(b) >= 2 && binary.LittleEndian.Uint16(b) == wt16 {
				b = b[2:]
				continue
			}
		}
		break
	}
	return start - len(b), nil
}

//go:noinline
func unmarshalOtherPackedSliceFast(b []byte, fp unsafe.Pointer, op fastOp, wtyp protowire.Type, arena *decodeArena, hint int) (int, bool, error) {
	switch op {
	case opSint64PackedSlice:
		sp := (*[]int64)(fp)
		if wtyp == protowire.BytesType {
			vb, vn := protowire.ConsumeBytes(b)
			if vn < 0 {
				return 0, false, errDecode
			}
			if len(vb) > 0 {
				if vb[len(vb)-1] >= 0x80 {
					return 0, false, errDecode
				}
				cnt := countPackedVarints(vb)
				oldLen := len(*sp)
				if oldLen == 0 {
					var p0 unsafe.Pointer
					if arena != nil {
						p0 = arena.bytes.allocScalarBytes(cnt*8, hint)
					}
					if p0 != nil {
						*sp = unsafe.Slice((*int64)(p0), cnt)
					} else {
						*sp = make([]int64, cnt)
					}
				} else {
					*sp = slices.Grow(*sp, cnt)[:oldLen+cnt]
				}
				if !decodePackedSint64((*sp)[oldLen:], vb) {
					*sp = (*sp)[:oldLen]
					return 0, false, errDecode
				}
			}
			return vn, false, nil
		}
		if wtyp != protowire.VarintType {
			return 0, true, nil
		}
		v, vn := protowire.ConsumeVarint(b)
		if vn < 0 {
			return 0, false, errDecode
		}
		*sp = append(*sp, protowire.DecodeZigZag(v))
		return vn, false, nil

	case opSint32PackedSlice:
		sp := (*[]int32)(fp)
		if wtyp == protowire.BytesType {
			vb, vn := protowire.ConsumeBytes(b)
			if vn < 0 {
				return 0, false, errDecode
			}
			if len(vb) > 0 {
				if vb[len(vb)-1] >= 0x80 {
					return 0, false, errDecode
				}
				cnt := countPackedVarints(vb)
				oldLen := len(*sp)
				if oldLen == 0 {
					var p0 unsafe.Pointer
					if arena != nil {
						p0 = arena.bytes.allocScalarBytes(cnt*4, hint)
					}
					if p0 != nil {
						*sp = unsafe.Slice((*int32)(p0), cnt)
					} else {
						*sp = make([]int32, cnt)
					}
				} else {
					*sp = slices.Grow(*sp, cnt)[:oldLen+cnt]
				}
				if !decodePackedSint32((*sp)[oldLen:], vb) {
					*sp = (*sp)[:oldLen]
					return 0, false, errDecode
				}
			}
			return vn, false, nil
		}
		if wtyp != protowire.VarintType {
			return 0, true, nil
		}
		v, vn := protowire.ConsumeVarint(b)
		if vn < 0 {
			return 0, false, errDecode
		}
		*sp = append(*sp, int32(protowire.DecodeZigZag(v&math.MaxUint32)))
		return vn, false, nil

	case opBoolPackedSlice:
		sp := (*[]bool)(fp)
		if wtyp == protowire.BytesType {
			vb, vn := protowire.ConsumeBytes(b)
			if vn < 0 {
				return 0, false, errDecode
			}
			if len(vb) > 0 {
				if vb[len(vb)-1] >= 0x80 {
					return 0, false, errDecode
				}
				cnt := countPackedVarints(vb)
				oldLen := len(*sp)
				if oldLen == 0 {
					var p0 unsafe.Pointer
					if arena != nil {
						p0 = arena.bytes.allocScalarBytes(cnt, hint)
					}
					if p0 != nil {
						*sp = unsafe.Slice((*bool)(p0), cnt)
					} else {
						*sp = make([]bool, cnt)
					}
				} else {
					*sp = slices.Grow(*sp, cnt)[:oldLen+cnt]
				}
				if !decodePackedBool((*sp)[oldLen:], vb) {
					*sp = (*sp)[:oldLen]
					return 0, false, errDecode
				}
			}
			return vn, false, nil
		}
		if wtyp != protowire.VarintType {
			return 0, true, nil
		}
		v, vn := protowire.ConsumeVarint(b)
		if vn < 0 {
			return 0, false, errDecode
		}
		*sp = append(*sp, v != 0)
		return vn, false, nil
	}
	return 0, true, nil
}

//go:noinline
func (mi *MessageInfo) unmarshalFallbackField(b []byte, p pointer, num protowire.Number, num64 uint64, wtyp protowire.Type, opts unmarshalOptions, exts **map[int32]ExtensionField, requiredMask *uint64, initialized *bool) (int, bool, error) {
	var cf *coderFieldInfo
	if int(num64) < len(mi.denseCoderFields) {
		cf = mi.denseCoderFields[num64]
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
		*requiredMask |= cf.validation.requiredBit
		if cf.funcs.isInit != nil && !o.initialized {
			*initialized = false
		}
	default:
		if *exts == nil && mi.extensionOffset.IsValid() {
			*exts = p.Apply(mi.extensionOffset).Extensions()
			if **exts == nil {
				**exts = make(map[int32]ExtensionField)
			}
		}
		if *exts == nil {
			break
		}
		var o unmarshalOutput
		o, err = mi.unmarshalExtension(b, num, wtyp, **exts, opts)
		if err != nil {
			break
		}
		n = o.n
		if !o.initialized {
			*initialized = false
		}
	}
	if err != nil {
		if err != errUnknown {
			return 0, false, err
		}
		return 0, true, nil
	}
	return n, false, nil
}

//go:noinline
func (mi *MessageInfo) consumeUnknownFast(b []byte, p pointer, num protowire.Number, wtyp protowire.Type, w uint64, aux []fastAuxEntry, opts unmarshalOptions) int {
	if num == 0 {
		wt16 := uint16(w >> 8)
		if wt16 != 0 {
			if wt16 < 0x80 {
				num = protowire.Number(wt16 >> 3)
			} else {
				num = protowire.Number(((uint32(wt16) & 0x7f) | ((uint32(wt16) >> 8) << 7)) >> 3)
			}
		} else {
			num = aux[w>>48].cf.num
		}
	}
	n := protowire.ConsumeFieldValue(num, wtyp, b)
	if n < 0 {
		return -1
	}
	if !opts.DiscardUnknown() && mi.unknownOffset.IsValid() {
		u := mi.mutableUnknownBytes(p)
		*u = protowire.AppendTag(*u, num, wtyp)
		*u = append(*u, b[:n]...)
	}
	return n
}

// validateFast is an inline, field-order-predicted wire validator for fast-VM messages.
func (mi *MessageInfo) validateFast(b []byte, opts unmarshalOptions) (out unmarshalOutput, status ValidationStatus) {
	if mi.numRequiredFields > 0 {
		return out, 0
	}
	if opts.depth--; opts.depth < 0 {
		return out, ValidationInvalid
	}
	start := len(b)
	uops := mi.unmarshalOps
	uopsLen := len(uops)
	fi := 0
	dense := mi.denseIdx
	denseLen := uint64(len(dense))
	aux := mi.fastAux
	initialized := true

	for len(b) > 0 {
		var w uint64
		var wtyp protowire.Type

		b0 := b[0]
		if b0 < 0x80 && fi < uopsLen {
			cw := uops[fi]
			if uint16(cw>>8) == uint16(b0) && fastOp(cw) != opFallback {
				b = b[1:]
				w = cw
				wtyp = protowire.Type(b0 & 7)
				fi++
				goto validateOp
			}
			if fi+1 < uopsLen {
				cw2 := uops[fi+1]
				if uint16(cw2>>8) == uint16(b0) && fastOp(cw2) != opFallback {
					b = b[1:]
					w = cw2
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
				if idx1 := dense[num64]; idx1 != 0 {
					idx := int(idx1 - 1)
					w = uops[idx]
					fi = idx + 1
					if fastOp(w) != opFallback {
						goto validateOp
					}
				}
			}
			return out, 0
		}

	validateOp:
		switch fastOp(w) {
		case opBoolNoZero, opInt32NoZero, opSint32NoZero, opUint32NoZero, opInt64NoZero, opSint64NoZero, opUint64NoZero,
			opPtrBool, opPtrInt32, opPtrSint32, opPtrUint32, opPtrInt64, opPtrSint64, opPtrUint64,
			opOneofBool, opOneofInt32, opOneofSint32, opOneofUint32, opOneofInt64, opOneofSint64, opOneofUint64,
			opInt64Slice, opUint64Slice, opInt32Slice, opUint32Slice:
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
		case opDoubleNoZero, opFixed64NoZero, opSfixed64NoZero, opPtrFixed64, opOneofFixed64:
			if wtyp != protowire.Fixed64Type {
				return out, 0
			}
			if len(b) < 8 {
				return out, ValidationInvalid
			}
			b = b[8:]
		case opFloatNoZero, opFixed32NoZero, opSfixed32NoZero, opPtrFixed32, opOneofFixed32:
			if wtyp != protowire.Fixed32Type {
				return out, 0
			}
			if len(b) < 4 {
				return out, ValidationInvalid
			}
			b = b[4:]
		case opStringNoZeroUTF8, opStringSliceUTF8, opPtrStringUTF8, opOneofStringUTF8:
			if wtyp != protowire.BytesType {
				return out, 0
			}
			var slen uint64
			if len(b) >= 1 && b[0] < 0x80 {
				slen = uint64(b[0])
				b = b[1:]
			} else {
				var sn int
				slen, sn = consumeLenPrefixSlow(b)
				if sn < 0 {
					return out, ValidationInvalid
				}
				b = b[sn:]
			}
			if slen > uint64(len(b)) || !validUTF8Bytes(b[:slen]) {
				return out, ValidationInvalid
			}
			b = b[slen:]
		case opStringNoZero, opStringSlice, opPtrString, opOneofString, opBytesNoZero, opBytesPresence, opBytesSlice, opOneofBytes:
			if wtyp != protowire.BytesType {
				return out, 0
			}
			var slen uint64
			if len(b) >= 1 && b[0] < 0x80 {
				slen = uint64(b[0])
				b = b[1:]
			} else {
				var sn int
				slen, sn = consumeLenPrefixSlow(b)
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
			checkUTF8 := fastOp(w) == opMapStringStringUTF8
			wt16 := uint16(w >> 8)
			for {
				var elen uint64
				if len(b) >= 1 && b[0] < 0x80 {
					elen = uint64(b[0])
					b = b[1:]
				} else {
					var en int
					elen, en = consumeLenPrefixSlow(b)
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
							sl, sn = consumeLenPrefixSlow(eb)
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
				if wt16 != 0 && wt16 < 0x80 && len(b) > 0 && b[0] == byte(wt16) {
					b = b[1:]
					continue
				}
				break
			}
		case opMessage, opMessageSlice, opOpaqueMessageSlice, opOneofMessage:
			if wtyp != protowire.BytesType {
				return out, 0
			}
			cmi := aux[w>>48].mi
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
				slen, sn = consumeLenPrefixSlow(b)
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
				slen, sn = consumeLenPrefixSlow(b)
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
				slen, sn = consumeLenPrefixSlow(b)
				if sn < 0 {
					return out, ValidationInvalid
				}
				b = b[sn:]
			}
			if slen > uint64(len(b)) || slen%4 != 0 {
				return out, ValidationInvalid
			}
			b = b[slen:]
		case opInt64PackedSlice, opUint64PackedSlice, opSint64PackedSlice, opInt32PackedSlice, opUint32PackedSlice, opSint32PackedSlice, opBoolPackedSlice:
			if wtyp != protowire.BytesType {
				return out, 0
			}
			var slen uint64
			if len(b) >= 1 && b[0] < 0x80 {
				slen = uint64(b[0])
				b = b[1:]
			} else {
				var sn int
				slen, sn = consumeLenPrefixSlow(b)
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
			slen, sn = consumeLenPrefixSlow(b)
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
func (mi *MessageInfo) unmarshalLazyAliasStringField(b []byte, fp unsafe.Pointer, num protowire.Number, wtyp protowire.Type, opts unmarshalOptions) (o unmarshalOutput, err error, handled bool) {
	if wtyp != protowire.BytesType || num < 0 || int(num) >= len(mi.denseIdx) {
		return o, nil, false
	}
	idx1 := mi.denseIdx[num]
	if idx1 == 0 {
		return o, nil, false
	}
	op := fastOp(mi.unmarshalOps[idx1-1])
	switch op {
	case opStringNoZeroUTF8, opStringNoZero:
		var slen uint64
		var sn int
		if len(b) >= 1 && b[0] < 0x80 {
			slen = uint64(b[0])
			sn = 1
		} else {
			slen, sn = consumeLenPrefixSlow(b)
			if sn < 0 {
				return o, errDecode, true
			}
		}
		if slen > uint64(len(b)-sn) {
			return o, errDecode, true
		}
		sb := b[sn : sn+int(slen)]
		if op == opStringNoZeroUTF8 && !validUTF8Bytes(sb) {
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
			slen, sn = consumeLenPrefixSlow(b)
			if sn < 0 {
				return o, errDecode, true
			}
		}
		if slen > uint64(len(b)-sn) {
			return o, errDecode, true
		}
		sb := b[sn : sn+int(slen)]
		if op == opStringSliceUTF8 && !validUTF8Bytes(sb) {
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
			elen, en = consumeLenPrefixSlow(b)
			if en < 0 {
				return o, errDecode, true
			}
		}
		if elen > uint64(len(b)-en) {
			return o, errDecode, true
		}
		eb := b[en : en+int(elen)]
		checkUTF8 := op == opMapStringStringUTF8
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
					sl, sn = consumeLenPrefixSlow(eb)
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
