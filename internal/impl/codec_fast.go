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
	"sync/atomic"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/internal/errors"
	"google.golang.org/protobuf/internal/genid"
	"google.golang.org/protobuf/internal/strs"
	"google.golang.org/protobuf/reflect/protoreflect"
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
	opStringSliceUTF8
	opStringSlice
	opMapStringStringUTF8
	opMapStringStringNoUTF8
)

const (
	fastFlagHasInitCheck uint8 = 1 << 0
	fastFlagIsPointer    uint8 = 1 << 1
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
		return opFallback
	case fd.Cardinality() == protoreflect.Repeated:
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
	if mi.GoReflectType != nil && mi.GoReflectType.Kind() == reflect.Ptr {
		mi.elemType = mi.GoReflectType.Elem()
	}
	if mi.isMessageSet || mi.presenceOffset.IsValid() || mi.lazyOffset.IsValid() {
		return
	}
	fields := mi.Desc.Fields()
	n := len(mi.orderedCoderFields)
	mi.fastFields = make([]fastField, n)
	allFast := !mi.extensionOffset.IsValid()
	for i, cf := range mi.orderedCoderFields {
		fd := fields.ByNumber(cf.num)
		var op fastOp
		if fd != nil {
			op = classifyFastOp(fd, cf.ft, cf.mi)
		}
		if cf.funcs.marshal == nil || cf.funcs.size == nil || cf.funcs.unmarshal == nil {
			op = opFallback
		}
		if op == opFallback {
			allFast = false
		}
		var fl uint8
		if cf.funcs.isInit != nil {
			fl |= fastFlagHasInitCheck
		}
		if cf.isPointer {
			fl |= fastFlagIsPointer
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
	mi.canFastVM = true
	mi.canFastBackward = allFast && mi.sizecacheOffset.IsValid()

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
	for i := range ff {
		f := &ff[i]
		fp := unsafe.Add(base, uintptr(f.offset))
		switch f.op {
		case opStringNoZeroUTF8, opStringNoZero:
			v := *(*string)(fp)
			if len(v) > 0 {
				size += int(f.tagsize) + sizeVarintFast(uint64(len(v))) + len(v)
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
			cp := *(*unsafe.Pointer)(fp)
			if cp != nil {
				cs := f.mi.sizePointer(pointer{p: cp}, opts)
				size += int(f.tagsize) + sizeVarintFast(uint64(cs)) + cs
			}
		case opMessageSlice:
			s := *(*[]pointer)(fp)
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
				size += ts + sizeVarintFast(uint64(len(v))) + len(v)
			}
		case opMapStringStringUTF8, opMapStringStringNoUTF8:
			m := *(*map[string]string)(fp)
			if len(m) > 0 {
				ts := int(f.tagsize)
				for k, v := range m {
					es := 1 + sizeVarintFast(uint64(len(k))) + len(k) + 1 + sizeVarintFast(uint64(len(v))) + len(v)
					size += ts + sizeVarintFast(uint64(es)) + es
				}
			}
		default:
			cf := f.cf
			if cf.funcs.size == nil {
				continue
			}
			fptr := pointer{p: fp}
			if f.flags&fastFlagIsPointer != 0 && fptr.Elem().IsNil() {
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
	i := pos
	for v >= 0x80 {
		buf[i] = byte(v) | 0x80
		v >>= 7
		i++
	}
	buf[i] = byte(v)
	return pos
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
	var err error
	for i := len(ff) - 1; i >= 0; i-- {
		f := &ff[i]
		fp := unsafe.Add(base, uintptr(f.offset))
		switch f.op {
		case opStringNoZeroUTF8:
			v := *(*string)(fp)
			lv := len(v)
			if lv == 0 {
				continue
			}
			if !validUTF8String(v) {
				return 0, errInvalidUTF8{}
			}
			if pos < lv+2 {
				if pos < lv {
					return 0, errSizeMismatch
				}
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
		case opInt64NoZero:
			v := uint64(*(*int64)(fp))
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
		case opUint64NoZero:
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
			cp := *(*unsafe.Pointer)(fp)
			if cp == nil {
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
				if pos < cs {
					return 0, errSizeMismatch
				}
				pos -= cs
				outb, merr := cmi.marshalAppendPointer(buf[pos:pos:pos+cs], pointer{p: cp}, opts)
				if merr != nil {
					return 0, merr
				}
				if len(outb) != cs {
					return 0, errSizeMismatch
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
		case opMessageSlice:
			s := *(*[]pointer)(fp)
			if len(s) == 0 {
				continue
			}
			cmi := f.mi
			cmi.init()
			wt := f.wiretag
			for j := len(s) - 1; j >= 0; j-- {
				end := pos
				if !s[j].IsNil() {
					if cmi.canFastBackward {
						pos, err = cmi.marshalBackward(buf, pos, s[j], opts)
						if err != nil {
							return 0, err
						}
					} else {
						cs := cmi.sizePointer(s[j], opts)
						if pos < cs {
							return 0, errSizeMismatch
						}
						pos -= cs
						outb, merr := cmi.marshalAppendPointer(buf[pos:pos:pos+cs], s[j], opts)
						if merr != nil {
							return 0, merr
						}
						if len(outb) != cs {
							return 0, errSizeMismatch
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
				if checkUTF8 && !validUTF8String(v) {
					return 0, errInvalidUTF8{}
				}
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
			}
			continue
		default:
			continue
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
func (mi *MessageInfo) unmarshalPointerFast(b []byte, p pointer, groupTag protowire.Number, opts unmarshalOptions) (out unmarshalOutput, err error) {
	initialized := true
	var requiredMask uint64
	var exts *map[int32]ExtensionField

	base := p.p
	dense := mi.denseFast
	denseLen := uint64(len(dense))
	alias := opts.AliasStringsAndBytes()
	start := len(b)

	for len(b) > 0 {
		// Parse tag (field number + wire type).
		var tag uint64
		if b[0] < 0x80 {
			tag = uint64(b[0])
			b = b[1:]
		} else if len(b) >= 2 && b[1] < 0x80 {
			tag = uint64(b[0]&0x7f) | uint64(b[1])<<7
			b = b[2:]
		} else {
			var n int
			tag, n = protowire.ConsumeVarint(b)
			if n < 0 {
				return out, errDecode
			}
			b = b[n:]
		}
		num64 := tag >> 3
		if num64 < uint64(protowire.MinValidNumber) || num64 > uint64(protowire.MaxValidNumber) {
			return out, errDecode
		}
		num := protowire.Number(num64)
		wtyp := protowire.Type(tag & 7)

		if wtyp == protowire.EndGroupType {
			if num != groupTag {
				return out, errDecode
			}
			groupTag = 0
			break
		}

		if num64 < denseLen {
			f := &dense[num64]
			if f.op != opFallback {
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
					if f.op == opStringNoZeroUTF8 && !validUTF8Bytes(sb) {
						return out, errInvalidUTF8{}
					}
					if alias {
						*(*string)(fp) = strs.UnsafeString(sb)
					} else {
						*(*string)(fp) = string(sb)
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
					} else {
						v, vn = protowire.ConsumeVarint(b)
						if vn < 0 {
							return out, errDecode
						}
					}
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
						*(*int32)(fp) = int32(protowire.DecodeZigZag(v))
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
					if alias {
						*(*[]byte)(fp) = sb
					} else {
						*(*[]byte)(fp) = append(emptyBuf[:], sb...)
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
						child = pointerOfValue(reflect.New(cmi.elemType))
						fptr.SetPointer(child)
					}
					o, merr := cmi.unmarshalPointer(b[sn:sn+int(slen)], child, 0, opts)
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

				case opMessageSlice:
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
					cmi.init()
					child := pointerOfValue(reflect.New(cmi.elemType))
					o, merr := cmi.unmarshalPointer(b[sn:sn+int(slen)], child, 0, opts)
					if merr != nil {
						return out, merr
					}
					if f.flags&fastFlagHasInitCheck != 0 && !o.initialized {
						initialized = false
					}
					sp := (*[]pointer)(fp)
					*sp = append(*sp, child)
					b = b[sn+int(slen):]
					continue

				case opStringSliceUTF8, opStringSlice:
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
					if f.op == opStringSliceUTF8 && !validUTF8Bytes(sb) {
						return out, errInvalidUTF8{}
					}
					sp := (*[]string)(fp)
					if alias {
						*sp = append(*sp, strs.UnsafeString(sb))
					} else {
						*sp = append(*sp, string(sb))
					}
					b = b[sn+int(slen):]
					continue

				case opMapStringStringUTF8, opMapStringStringNoUTF8:
					mp := (*map[string]string)(fp)
					if *mp == nil {
						*mp = make(map[string]string)
					}
					if opts.depth <= 0 {
						return out, errRecursionDepth
					}
					if wtyp != protowire.BytesType {
						goto handleUnknown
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
					checkUTF8 := f.op == opMapStringStringUTF8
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
							if checkUTF8 && !validUTF8Bytes(sb) {
								return out, errInvalidUTF8{}
							}
							if alias {
								key = strs.UnsafeString(sb)
							} else {
								key = string(sb)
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
							if checkUTF8 && !validUTF8Bytes(sb) {
								return out, errInvalidUTF8{}
							}
							if alias {
								val = strs.UnsafeString(sb)
							} else {
								val = string(sb)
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
							if checkUTF8 && !validUTF8Bytes(sb) {
								return out, errInvalidUTF8{}
							}
							if alias {
								key = strs.UnsafeString(sb)
							} else {
								key = string(sb)
							}
							eb = eb[sn:]
						case enum == genid.MapEntry_Value_field_number && ewt == protowire.BytesType:
							sb, sn := protowire.ConsumeBytes(eb)
							if sn < 0 {
								return out, errDecode
							}
							if checkUTF8 && !validUTF8Bytes(sb) {
								return out, errInvalidUTF8{}
							}
							if alias {
								val = strs.UnsafeString(sb)
							} else {
								val = string(sb)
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
					(*mp)[key] = val
					b = b[totalN:]
					continue
				}
			}
		}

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
