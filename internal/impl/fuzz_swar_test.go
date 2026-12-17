// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package impl

import (
	"bytes"
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
	piface "google.golang.org/protobuf/runtime/protoiface"
)

func FuzzSWARUTF8(f *testing.F) {
	seeds := [][]byte{
		{},
		[]byte("a"),
		[]byte("hello world"),
		[]byte("0123456789abcdef0123456789abcdef0123456789"),
		[]byte("café 日本語 🌍"),
		{0x80},                   // stray continuation
		{0xc0, 0xaf},             // overlong 2-byte
		{0xe0, 0x80, 0xaf},       // overlong 3-byte
		{0xed, 0xa0, 0x80},       // UTF-16 surrogate U+D800
		{0xed, 0xbf, 0xbf},       // UTF-16 surrogate U+DFFF
		{0xf4, 0x90, 0x80, 0x80}, // > U+10FFFF
		{0xf0, 0x9f, 0x98},       // truncated 4-byte
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		want := utf8.Valid(data)
		// Test across alignment offsets 0..7 to catch any unaligned load/tail bugs.
		padded := make([]byte, len(data)+16)
		for off := 0; off < 8; off++ {
			sub := padded[off : off+len(data)]
			copy(sub, data)
			if got := validUTF8Bytes(sub); got != want {
				t.Fatalf("validUTF8Bytes(off=%d, len=%d, %x) = %v, want %v", off, len(data), data, got, want)
			}
			if got := validUTF8String(string(sub)); got != want {
				t.Fatalf("validUTF8String(off=%d, len=%d, %x) = %v, want %v", off, len(data), data, got, want)
			}
			dst := make([]byte, len(data)+16)
			dsub := dst[off : off+len(data)]
			if got := copyAndValidateUTF8Bytes(dsub, sub); got != want {
				t.Fatalf("copyAndValidateUTF8Bytes(off=%d, %x) = %v, want %v", off, data, got, want)
			}
			if want && !bytes.Equal(dsub, data) {
				t.Fatalf("copyAndValidateUTF8Bytes corrupted bytes at off=%d", off)
			}
			if got := copyAndValidateUTF8String(dsub, string(sub)); got != want {
				t.Fatalf("copyAndValidateUTF8String(off=%d, %x) = %v, want %v", off, data, got, want)
			}
		}
	})
}

func FuzzSWARPackedInt64(f *testing.F) {
	f.Add([]byte{0x00})
	f.Add([]byte{0x7f, 0x80, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x02})
	f.Add([]byte{0x80})
	f.Fuzz(func(t *testing.T, vb []byte) {
		if len(vb) == 0 {
			return
		}
		// Reference decode using protowire.ConsumeVarint.
		var want []int64
		wantOK := true
		rem := vb
		for len(rem) > 0 {
			v, n := protowire.ConsumeVarint(rem)
			if n < 0 {
				wantOK = false
				break
			}
			want = append(want, int64(v))
			rem = rem[n:]
		}

		// Fast path requires vb[len(vb)-1] < 0x80.
		if vb[len(vb)-1] >= 0x80 {
			if wantOK {
				t.Fatalf("reference accepted trailing continuation byte in %x", vb)
			}
			return
		}

		cnt := countPackedVarints(vb)
		dst := make([]int64, cnt)
		gotOK := decodePackedInt64(dst, vb)
		if gotOK != wantOK {
			t.Fatalf("decodePackedInt64(%x): gotOK=%v wantOK=%v (cnt=%d)", vb, gotOK, wantOK, cnt)
		}
		if wantOK {
			if len(dst) != len(want) {
				t.Fatalf("len mismatch: got %d want %d on %x", len(dst), len(want), vb)
			}
			for i := range want {
				if dst[i] != want[i] {
					t.Fatalf("idx %d mismatch on %x: got %d want %d", i, vb, dst[i], want[i])
				}
			}
		}
	})
}

// DiffFastVsEager is an internal test helper comparing FastVM directly against
// unmodified upstream unmarshalPointerEager and marshalAppendPointer.
func DiffFastVsEager(t *testing.T, newPair func() (any, any), equal func(any, any) bool, data []byte) {
	t.Helper()
	fastMsg, eagerMsg := newPair()
	pr := fastMsg.(interface{ ProtoReflect() protoreflect.Message }).ProtoReflect()
	mi := pr.(*messageState).messageInfo()
	mi.init()

	opts := unmarshalOptions{depth: 100}
	var arena decodeArena
	arena.str.hint = len(data)
	fastOut, fastErr := mi.unmarshalPointerFast(data, pointerOfIface(fastMsg), 0, opts, &arena)
	eagerOut, eagerErr := mi.unmarshalPointerEager(data, pointerOfIface(eagerMsg), 0, opts)

	if (fastErr == nil) != (eagerErr == nil) {
		t.Fatalf("error mismatch on %x: fast=%v eager=%v", data, fastErr, eagerErr)
	}
	if fastErr != nil {
		return
	}
	if fastOut != eagerOut {
		t.Fatalf("unmarshalOutput mismatch on %x: fast=%+v eager=%+v", data, fastOut, eagerOut)
	}
	if !equal(fastMsg, eagerMsg) {
		t.Fatalf("proto.Equal mismatch on %x:\n  fast =%v\n  eager=%v", data, fastMsg, eagerMsg)
	}
	mopts := marshalOptions{flags: piface.MarshalDeterministic}
	mo, e1 := mi.marshal(piface.MarshalInput{
		Message: fastMsg.(interface{ ProtoReflect() protoreflect.Message }).ProtoReflect(),
		Flags:   piface.MarshalDeterministic,
	})
	bFast := mo.Buf
	bEager, e2 := mi.marshalAppendPointer(nil, pointerOfIface(eagerMsg), mopts)
	if (e1 == nil) != (e2 == nil) {
		t.Fatalf("marshal error mismatch on %x: fast=%v eager=%v", data, e1, e2)
	}
	if e1 == nil && !bytes.Equal(bFast, bEager) {
		t.Fatalf("deterministic marshal byte mismatch on %x:\n  fast =%x\n  eager=%x", data, bFast, bEager)
	}
}

// DiffFastBackward verifies a canFastBackward==true message across all backward
// marshaling entry points (marshalOnePass, marshalOnePassInto fit/overflow,
// UseCachedSize with prefix, and non-deterministic marshalOnePass) against
// unmodified upstream marshalAppendPointer.
func DiffFastBackward(t *testing.T, newMsg func() any, equal func(any, any) bool, data []byte) {
	t.Helper()
	msg := newMsg()
	pr := msg.(interface{ ProtoReflect() protoreflect.Message }).ProtoReflect()
	mi := pr.(*messageState).messageInfo()
	mi.init()
	if !mi.canFastBackward {
		t.Fatalf("message %v unexpectedly has canFastBackward=false", mi.Desc.FullName())
	}

	opts := unmarshalOptions{depth: 100}
	var arena decodeArena
	arena.str.hint = len(data)
	fastOut, fastErr := mi.unmarshalPointerFast(data, pointerOfIface(msg), 0, opts, &arena)

	eagerMsg := newMsg()
	eagerOut, eagerErr := mi.unmarshalPointerEager(data, pointerOfIface(eagerMsg), 0, opts)
	if (fastErr == nil) != (eagerErr == nil) {
		t.Fatalf("unmarshal error mismatch on %x: fast=%v eager=%v", data, fastErr, eagerErr)
	}
	if fastErr != nil {
		return
	}
	if fastOut != eagerOut || !equal(msg, eagerMsg) {
		t.Fatalf("unmarshal mismatch on %x:\n  fast =%v\n  eager=%v", data, msg, eagerMsg)
	}

	ep := pointerOfIface(eagerMsg)
	mopts := marshalOptions{flags: piface.MarshalDeterministic}
	want, wantErr := mi.marshalAppendPointer(nil, ep, mopts)

	// 1. marshalOnePass (deterministic)
	o1, e1 := mi.marshal(piface.MarshalInput{Message: pr, Flags: piface.MarshalDeterministic})
	if (e1 == nil) != (wantErr == nil) {
		t.Fatalf("marshalOnePass err mismatch: got=%v want=%v", e1, wantErr)
	}
	if e1 != nil {
		return
	}
	if !bytes.Equal(o1.Buf, want) {
		t.Fatalf("marshalOnePass byte mismatch:\n  got =%x\n  want=%x", o1.Buf, want)
	}

	// 2. marshalOnePassInto (exact-fit/oversized caller buffer)
	fitBuf := make([]byte, 0, len(want)+8)
	o2, e2 := mi.marshal(piface.MarshalInput{Message: pr, Buf: fitBuf, Flags: piface.MarshalDeterministic})
	if e2 != nil || !bytes.Equal(o2.Buf, want) {
		t.Fatalf("marshalOnePassInto(fit) mismatch: err=%v got=%x want=%x", e2, o2.Buf, want)
	}

	// 3. marshalOnePassInto (undersized caller buffer -> fallback growth)
	smallBuf := make([]byte, 0, 1)
	o3, e3 := mi.marshal(piface.MarshalInput{Message: pr, Buf: smallBuf, Flags: piface.MarshalDeterministic})
	if e3 != nil || !bytes.Equal(o3.Buf, want) {
		t.Fatalf("marshalOnePassInto(small) mismatch: err=%v got=%x want=%x", e3, o3.Buf, want)
	}

	// 4. Size() + Marshal(UseCachedSize) with existing prefix bytes
	sz := mi.size(piface.SizeInput{Message: pr, Flags: piface.MarshalDeterministic}).Size
	if sz != len(want) {
		t.Fatalf("sizePointerFast=%d != len(want)=%d", sz, len(want))
	}
	prefix := []byte{0xde, 0xad}
	o4, e4 := mi.marshal(piface.MarshalInput{
		Message: pr,
		Buf:     append([]byte(nil), prefix...),
		Flags:   piface.MarshalDeterministic | piface.MarshalUseCachedSize,
	})
	if e4 != nil || !bytes.Equal(o4.Buf, append(prefix, want...)) {
		t.Fatalf("marshal(UseCachedSize+prefix) mismatch: err=%v got=%x want=%x", e4, o4.Buf, append(prefix, want...))
	}

	// 5. Non-deterministic marshalOnePass -> exact size + semantic roundtrip
	o5, e5 := mi.marshal(piface.MarshalInput{Message: pr})
	if e5 != nil {
		t.Fatalf("marshalOnePass(non-det) failed: %v", e5)
	}
	if len(o5.Buf) != len(want) {
		t.Fatalf("marshalOnePass(non-det) len=%d != want len=%d", len(o5.Buf), len(want))
	}
	rt := newMsg()
	if _, rerr := mi.unmarshalPointerEager(o5.Buf, pointerOfIface(rt), 0, opts); rerr != nil {
		t.Fatalf("marshalOnePass(non-det) produced undecodable wire %x: %v", o5.Buf, rerr)
	}
	if !equal(rt, eagerMsg) {
		t.Fatalf("marshalOnePass(non-det) semantic mismatch:\n  rt  =%v\n  want=%v", rt, eagerMsg)
	}
}
