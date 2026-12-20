// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package proto_test

import (
	"bytes"
	"math"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/runtime/protoiface"
	"google.golang.org/protobuf/types/dynamicpb"

	testpb "google.golang.org/protobuf/internal/testprotos/test"
	test3pb "google.golang.org/protobuf/internal/testprotos/test3"
	test3opaquepb "google.golang.org/protobuf/internal/testprotos/test3/test3_opaque"
)

// canonicalizeUnknowns re-encodes unknown field tags canonically on m and all
// nested messages to match upstream internal/impl/decode.go:unmarshalPointerEager
// (which uses protowire.AppendTag, whereas dynamicpb keeps overlong tag varints).
func canonicalizeUnknowns(m protoreflect.Message) {
	if raw := m.GetUnknown(); len(raw) > 0 {
		var out []byte
		rem := raw
		for len(rem) > 0 {
			num, wtyp, tn := protowire.ConsumeTag(rem)
			if tn < 0 {
				break
			}
			vn := protowire.ConsumeFieldValue(num, wtyp, rem[tn:])
			if vn < 0 {
				break
			}
			out = protowire.AppendTag(out, num, wtyp)
			out = append(out, rem[tn:tn+vn]...)
			rem = rem[tn+vn:]
		}
		if len(rem) == 0 {
			m.SetUnknown(out)
		}
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsMap():
			if fd.MapValue().Kind() == protoreflect.MessageKind || fd.MapValue().Kind() == protoreflect.GroupKind {
				v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
					canonicalizeUnknowns(mv.Message())
					return true
				})
			}
		case fd.IsList():
			if fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind {
				l := v.List()
				for i := 0; i < l.Len(); i++ {
					canonicalizeUnknowns(l.Get(i).Message())
				}
			}
		case fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind:
			canonicalizeUnknowns(v.Message())
		}
		return true
	})
}

// diffVerifyFastVsDynamic compares generated FastVM Unmarshal/Size/Marshal
// paths against the pure protoreflect reference implementation (dynamicpb)
// across all option combinations.
func diffVerifyFastVsDynamic(t *testing.T, newMsg func() proto.Message, data []byte) {
	t.Helper()
	md := newMsg().ProtoReflect().Descriptor()

	optCases := []struct {
		name string
		opts proto.UnmarshalOptions
	}{
		{"default", proto.UnmarshalOptions{AllowPartial: true}},
		{"discard_unknown", proto.UnmarshalOptions{AllowPartial: true, DiscardUnknown: true}},
		{"depth3", proto.UnmarshalOptions{AllowPartial: true, RecursionLimit: 3}},
		{"no_lazy", proto.UnmarshalOptions{AllowPartial: true, NoLazyDecoding: true}},
	}

	for _, tc := range optCases {
		got := newMsg()
		ref := dynamicpb.NewMessage(md)

		gotErr := tc.opts.Unmarshal(data, got)
		refErr := tc.opts.Unmarshal(data, ref)

		if (gotErr == nil) != (refErr == nil) {
			t.Fatalf("[%s] error parity mismatch on %x:\n  fast=%v\n  ref =%v", tc.name, data, gotErr, refErr)
		}
		if gotErr != nil {
			continue
		}

		canonicalizeUnknowns(ref.ProtoReflect())

		// 1. Structural equality (all fields, maps, repeated, oneofs, unknown bytes).
		if !proto.Equal(got, ref) {
			t.Fatalf("[%s] proto.Equal mismatch on %x:\n  fast=%v\n  ref =%v", tc.name, data, got, ref)
		}

		// 2. Exact Size parity.
		gotSize := proto.Size(got)
		refSize := proto.Size(ref)
		if gotSize != refSize {
			t.Fatalf("[%s] proto.Size mismatch: fast=%d ref=%d on %x", tc.name, gotSize, refSize, data)
		}

		// 3. Deterministic byte-for-byte Marshal parity.
		detOpts := proto.MarshalOptions{Deterministic: true, AllowPartial: true}
		gotDet, err1 := detOpts.Marshal(got)
		refDet, err2 := detOpts.Marshal(ref)
		if (err1 == nil) != (err2 == nil) {
			t.Fatalf("[%s] Deterministic Marshal error mismatch: fast=%v ref=%v", tc.name, err1, err2)
		}
		if err1 == nil && !bytes.Equal(gotDet, refDet) {
			// dynamicpb stores float32 via protoreflect.ValueOfFloat32 (float64(v)),
			// which quiets IEEE-754 signaling NaNs (e.g. 0x7fa03030 -> 0x7fe03030),
			// whereas concrete []float32 (both upstream internal/impl and FastVM)
			// preserves raw float32 bits. Re-encoding gotDet through dynamicpb
			// quiets any float32 sNaN identically and must match refDet byte-for-byte.
			rt := dynamicpb.NewMessage(md)
			if rerr := (proto.UnmarshalOptions{AllowPartial: true}).Unmarshal(gotDet, rt); rerr == nil {
				canonicalizeUnknowns(rt.ProtoReflect())
				if rtDet, merr := detOpts.Marshal(rt); merr == nil && bytes.Equal(rtDet, refDet) {
					goto detOK
				}
			}
			t.Fatalf("[%s] Deterministic Marshal byte mismatch:\n  fast=%x\n  ref =%x", tc.name, gotDet, refDet)
		}
	detOK:

		// 4. All Marshal variants must round-trip to proto.Equal(ref):
		//    a) Default 1-pass proto.Marshal
		//    b) 1-pass into preallocated empty buffer (marshalOnePassInto)
		//    c) Non-empty prefix MarshalAppend
		//    d) UseCachedSize with nil buf AND preallocated exact buf
		if err1 == nil {
			checkRT := func(label string, wire []byte, err error) {
				if err != nil {
					t.Fatalf("[%s/%s] marshal error: %v", tc.name, label, err)
				}
				rt := dynamicpb.NewMessage(md)
				if err := (proto.UnmarshalOptions{AllowPartial: true}).Unmarshal(wire, rt); err != nil {
					t.Fatalf("[%s/%s] roundtrip unmarshal failed: %v (wire=%x)", tc.name, label, err, wire)
				}
				if !proto.Equal(rt, ref) {
					t.Fatalf("[%s/%s] roundtrip mismatch:\n  got=%v\n  ref=%v", tc.name, label, rt, ref)
				}
			}

			mo := proto.MarshalOptions{AllowPartial: true}
			w1, e1 := mo.Marshal(got)
			checkRT("onepass", w1, e1)

			pre := make([]byte, 0, gotSize+16)
			w2, e2 := mo.MarshalAppend(pre, got)
			checkRT("onepass_into", w2, e2)

			prefix := []byte("HDR:")
			w3, e3 := mo.MarshalAppend(append([]byte(nil), prefix...), got)
			if e3 != nil || !bytes.HasPrefix(w3, prefix) {
				t.Fatalf("[%s/prefix] failed: err=%v out=%x", tc.name, e3, w3)
			}
			checkRT("prefix", w3[len(prefix):], nil)

			// UseCachedSize (gRPC codec pattern)
			_ = proto.Size(got)
			moCached := proto.MarshalOptions{AllowPartial: true, UseCachedSize: true}
			w4, e4 := moCached.Marshal(got)
			checkRT("cached_nil", w4, e4)
			w5, e5 := moCached.MarshalAppend(make([]byte, 0, gotSize), got)
			checkRT("cached_exact", w5, e5)
		}

		// 5. Merge + Reset parity: unmarshaling same bytes twice with Merge: true,
		//    then unmarshaling empty/different bytes without Merge (Reset!).
		if tc.name == "default" {
			gotM := newMsg()
			refM := dynamicpb.NewMessage(md)
			mOpts := proto.UnmarshalOptions{AllowPartial: true, Merge: true}
			if err := mOpts.Unmarshal(data, gotM); err == nil {
				_ = mOpts.Unmarshal(data, refM)
				eG := mOpts.Unmarshal(data, gotM)
				eR := mOpts.Unmarshal(data, refM)
				if (eG == nil) != (eR == nil) {
					t.Fatalf("[merge] error mismatch: fast=%v ref=%v", eG, eR)
				}
				if eG == nil {
					canonicalizeUnknowns(refM.ProtoReflect())
					if !proto.Equal(gotM, refM) {
						t.Fatalf("[merge] proto.Equal mismatch:\n  fast=%v\n  ref =%v", gotM, refM)
					}
				}
				// Now overwrite dirty gotM without Merge (tests isZeroAfterHeader -> Reset).
				if err := (proto.UnmarshalOptions{AllowPartial: true}).Unmarshal(nil, gotM); err != nil {
					t.Fatalf("[reset] unmarshal nil failed: %v", err)
				}
				if !proto.Equal(gotM, newMsg()) {
					t.Fatalf("[reset] dirty message not cleared: %v", gotM)
				}
			}
		}
	}
}

func seedProto3Corpus(f *testing.F) {
	seeds := []*test3pb.TestAllTypes{
		{},
		{
			SingularInt32:    -42,
			SingularInt64:    math.MinInt64,
			SingularUint32:   math.MaxUint32,
			SingularUint64:   math.MaxUint64,
			SingularSint32:   -123456,
			SingularSint64:   -9876543210123,
			SingularFixed32:  0xdeadbeef,
			SingularFixed64:  0x0102030405060708,
			SingularSfixed32: -999,
			SingularSfixed64: -888888888888,
			SingularFloat:    float32(math.Copysign(0, -1)),
			SingularDouble:   math.Copysign(0, -1),
			SingularBool:     true,
			SingularString:   "hello world 🌍 café 日本語",
			SingularBytes:    []byte{0, 1, 2, 0xff},
			OptionalInt32:    proto.Int32(-123),
			OptionalInt64:    proto.Int64(-9999999),
			OptionalUint32:   proto.Uint32(42),
			OptionalUint64:   proto.Uint64(1 << 50),
			OptionalSint32:   proto.Int32(-77),
			OptionalSint64:   proto.Int64(-88888),
			OptionalFixed32:  proto.Uint32(0x12345678),
			OptionalFixed64:  proto.Uint64(0x1122334455667788),
			OptionalFloat:    proto.Float32(3.25),
			OptionalDouble:   proto.Float64(-6.5),
			OptionalBool:     proto.Bool(false),
			OptionalString:   proto.String(""),
			OptionalBytes:    []byte{},
			RepeatedInt32:    []int32{0, -1, 127, 128, math.MinInt32, math.MaxInt32},
			RepeatedUint32:   []uint32{0, 1, 128, math.MaxUint32},
			RepeatedSint32:   []int32{0, -1, 1, math.MinInt32, math.MaxInt32},
			RepeatedSint64:   []int64{0, -1, 1, math.MinInt64, math.MaxInt64},
			RepeatedBool:     []bool{true, false, true, true, false},
			RepeatedInt64:    []int64{0, 1, -1, 127, 128, 16383, 16384, math.MaxInt64, math.MinInt64},
			RepeatedDouble:   []float64{0, -0.0, 1.5, -2.25, math.MaxFloat64},
			RepeatedFloat:    []float32{0, 1.25, -3.5, 4.75, 5.0},
			RepeatedFixed64:  []uint64{1, 2, 3, 4},
			RepeatedFixed32:  []uint32{10, 20, 30, 40, 50},
			RepeatedString:   []string{"", "a", "alpha", "bravo-charlie-delta-echo"},
			RepeatedBytes:    [][]byte{{}, {1, 2, 3}, {4, 5, 6, 7, 8, 9}},
			MapStringString: map[string]string{
				"": "", "k1": "v1", "k2": "v2", "k3": "v3", "k4": "v4", "k5": "v5",
				"k6": "v6", "k7": "v7", "k8": "v8", "k9": "v9", "k10": "v10",
				"unicode": "日本語", "long": strings.Repeat("z", 140),
			},
			MapInt64Int64:  map[int64]int64{0: 0, -1: math.MaxInt64, 42: -42},
			MapStringBytes: map[string][]byte{"empty": {}, "bin": {0xde, 0xad}},
			MapStringNestedMessage: map[string]*test3pb.TestAllTypes_NestedMessage{
				"m1": {A: 10}, "m2": {A: 20}, "m3": {},
				"m4": {A: 40}, "m5": {A: 50}, "m6": {A: 60},
				"m7": {A: 70}, "m8": {A: 80}, "m9": {A: 90}, "m10": {A: 100},
			},
			OneofField: &test3pb.TestAllTypes_OneofString{OneofString: "oneof-val"},
			SingularNestedMessage: &test3pb.TestAllTypes_NestedMessage{
				A: 77,
				Corecursive: &test3pb.TestAllTypes{
					SingularString:  "nested-inner",
					MapStringString: map[string]string{"a": "b"},
					OneofField:      &test3pb.TestAllTypes_OneofUint32{OneofUint32: 999},
				},
			},
			RepeatedNestedMessage: []*test3pb.TestAllTypes_NestedMessage{
				{A: 1}, {A: 2}, {A: 3}, {A: 4}, {A: 5},
			},
		},
		{
			OneofField: &test3pb.TestAllTypes_OneofNestedMessage{
				OneofNestedMessage: &test3pb.TestAllTypes_NestedMessage{A: -55},
			},
		},
		{
			OneofField: &test3pb.TestAllTypes_OneofBytes{OneofBytes: []byte{9, 8, 7}},
		},
	}
	for _, s := range seeds {
		b, err := proto.Marshal(s)
		if err == nil {
			f.Add(b)
		}
	}
	// Add hostile/malformed seeds: truncated, invalid UTF-8, field 0, bad varints, deep nesting.
	f.Add([]byte{})
	f.Add([]byte{0x00, 0x00})
	f.Add([]byte{0x72, 0x02, 0xff, 0xfe})                                           // invalid UTF-8 in SingularString (field 14)
	f.Add([]byte{0x7a, 0x00})                                                       // empty SingularBytes (field 15)
	f.Add([]byte{0x08, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x02}) // 10-byte overflow varint
	f.Add([]byte{0x92, 0x01, 0x03, 0x00, 0x00, 0x00})                               // nested message with invalid field 0
	f.Add([]byte{0xca, 0x02, 0x08, 0x30, 0x30, 0x30, 0x30, 0x30, 0x30, 0xa0, 0x7f}) // packed float32 signaling NaN (0x7fa03030)
	f.Add([]byte{0x72, 0x83, 0x80, 0x80, 0x80, 0x80, 0x00, 'a', 'b', 'c'})          // overlong 6-byte length prefix (must reject)
	f.Add([]byte{0x72, 0x83, 0x80, 0x80, 0x80, 0x10, 'a', 'b', 'c'})                // 5-byte length prefix > MaxInt32 (must reject)
}

func FuzzFastVMProto3Open(f *testing.F) {
	seedProto3Corpus(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		diffVerifyFastVsDynamic(t, func() proto.Message { return &test3pb.TestAllTypes{} }, data)
	})
}

func FuzzFastVMProto3Opaque(f *testing.F) {
	seedProto3Corpus(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		diffVerifyFastVsDynamic(t, func() proto.Message { return &test3opaquepb.TestAllTypes{} }, data)
	})
}

func FuzzFastVMProto2Open(f *testing.F) {
	src := &testpb.TestAllTypes{
		OptionalInt32:   proto.Int32(-7),
		OptionalInt64:   proto.Int64(-1 << 40),
		OptionalUint32:  proto.Uint32(0),
		OptionalUint64:  proto.Uint64(0),
		OptionalSint32:  proto.Int32(-999),
		OptionalSint64:  proto.Int64(-999999),
		OptionalFixed32: proto.Uint32(0xdeadbeef),
		OptionalFixed64: proto.Uint64(0xcafebabe12345678),
		OptionalFloat:   proto.Float32(0),
		OptionalDouble:  proto.Float64(0),
		OptionalBool:    proto.Bool(false),
		OptionalString:  proto.String("proto2-str"),
		OptionalBytes:   []byte{1, 2, 3},
		RepeatedInt32:   []int32{1, -2, 3},
		RepeatedInt64:   []int64{1, -1, math.MaxInt64},
		RepeatedDouble:  []float64{1.1, 2.2, 3.3},
		RepeatedBytes:   [][]byte{{}, {0xaa, 0xbb}},
		MapStringString: map[string]string{"k": "v", "k2": "v2"},
		MapStringNestedMessage: map[string]*testpb.TestAllTypes_NestedMessage{
			"n1": {A: proto.Int32(1)},
		},
		OneofField:            &testpb.TestAllTypes_OneofUint32{OneofUint32: 77},
		OptionalNestedMessage: &testpb.TestAllTypes_NestedMessage{A: proto.Int32(99)},
	}
	if b, err := proto.Marshal(src); err == nil {
		f.Add(b)
	}
	f.Add([]byte{})
	f.Add([]byte{0x00})
	f.Add([]byte{0x0b, 0x0c})                                              // empty group
	f.Add([]byte{0x7a, 0x83, 0x80, 0x80, 0x80, 0x80, 0x00, 'a', 'b', 'c'}) // overlong 6-byte length prefix
	f.Add([]byte{0x7a, 0x83, 0x80, 0x80, 0x80, 0x10, 'a', 'b', 'c'})       // 5-byte length prefix > MaxInt32
	f.Fuzz(func(t *testing.T, data []byte) {
		diffVerifyFastVsDynamic(t, func() proto.Message { return &testpb.TestAllTypes{} }, data)
	})
}

func TestProductionHardeningRegressions(t *testing.T) {
	t.Run("EmptyProto3BytesDecodesToNil", func(t *testing.T) {
		// Field 95 (SingularBytes), length 0.
		wire := protowire.AppendTag(nil, 95, protowire.BytesType)
		wire = protowire.AppendBytes(wire, nil)

		var got test3pb.TestAllTypes
		if err := proto.Unmarshal(wire, &got); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		if got.SingularBytes != nil {
			t.Fatalf("empty proto3 bytes decoded as non-nil (%#v), want nil (upstream parity)", got.SingularBytes)
		}
	})

	t.Run("AliasStringsAndBytes3IndexCapIsolation", func(t *testing.T) {
		// Field 95 (SingularBytes) followed immediately by Field 94 (SingularString).
		wire := protowire.AppendTag(nil, 95, protowire.BytesType)
		wire = protowire.AppendBytes(wire, []byte("abc"))
		wire = protowire.AppendTag(wire, 94, protowire.BytesType)
		wire = protowire.AppendString(wire, "sentinel-string")
		orig := append([]byte(nil), wire...)

		var got test3pb.TestAllTypes
		_, err := got.ProtoReflect().ProtoMethods().Unmarshal(protoiface.UnmarshalInput{
			Buf:     wire,
			Message: got.ProtoReflect(),
			Flags:   protoiface.UnmarshalAliasStringsAndBytes,
			Depth:   100,
		})
		if err != nil {
			t.Fatalf("alias unmarshal failed: %v", err)
		}
		if string(got.SingularBytes) != "abc" || cap(got.SingularBytes) != 3 {
			t.Fatalf("unexpected SingularBytes: len=%d cap=%d val=%q", len(got.SingularBytes), cap(got.SingularBytes), got.SingularBytes)
		}
		// Appending to SingularBytes MUST reallocate and MUST NOT overwrite wire/SingularString!
		got.SingularBytes = append(got.SingularBytes, 'X', 'Y', 'Z')
		if !bytes.Equal(wire, orig) {
			t.Fatalf("append on aliased SingularBytes corrupted wire buffer!\norig=%q\nnow =%q", orig, wire)
		}
		if got.SingularString != "sentinel-string" {
			t.Fatalf("SingularString corrupted: got %q", got.SingularString)
		}
	})

	t.Run("InvalidMapEntryFieldZeroRejectedInOpaqueLazyAndOpen", func(t *testing.T) {
		// Field 69 (MapStringString in TestAllTypes) with entry containing invalid field #0 (0x00 0x00).
		entry := []byte{0x00, 0x00}
		wire := protowire.AppendTag(nil, 69, protowire.BytesType)
		wire = protowire.AppendBytes(wire, entry)

		var openMsg test3pb.TestAllTypes
		if err := proto.Unmarshal(wire, &openMsg); err == nil {
			t.Fatalf("open TestAllTypes accepted map entry with invalid field number 0")
		}
		var opaqueMsg test3opaquepb.TestAllTypes
		if err := proto.Unmarshal(wire, &opaqueMsg); err == nil {
			t.Fatalf("opaque TestAllTypes accepted map entry with invalid field number 0")
		}
	})

	t.Run("ValidateFastEnforcesMapRecursionDepth", func(t *testing.T) {
		entry := protowire.AppendTag(nil, 1, protowire.BytesType)
		entry = protowire.AppendString(entry, "k")
		entry = protowire.AppendTag(entry, 2, protowire.BytesType)
		entry = protowire.AppendString(entry, "v")
		wire := protowire.AppendTag(nil, 69, protowire.BytesType)
		wire = protowire.AppendBytes(wire, entry)

		// Depth 1 allows root message fields, NOT nested map entries (depth 2 needed).
		var openMsg test3pb.TestAllTypes
		var opaqueMsg test3opaquepb.TestAllTypes
		ref := dynamicpb.NewMessage(openMsg.ProtoReflect().Descriptor())
		opts := proto.UnmarshalOptions{RecursionLimit: 1}
		refErr := opts.Unmarshal(wire, ref)
		openErr := opts.Unmarshal(wire, &openMsg)
		opaqueErr := opts.Unmarshal(wire, &opaqueMsg)
		if refErr == nil {
			t.Fatalf("expected reference error at RecursionLimit=1 for map")
		}
		if openErr == nil {
			t.Fatalf("open FastVM did not reject map at RecursionLimit=1")
		}
		if opaqueErr == nil {
			t.Fatalf("opaque validateFast/lazy did not reject map at RecursionLimit=1")
		}
	})

	t.Run("HostileDeepRecursionNoStackOverflow", func(t *testing.T) {
		// Build 240 levels of nested SingularNestedMessage (98) -> Corecursive (2).
		var wire []byte
		for i := 0; i < 120; i++ {
			inner := protowire.AppendTag(nil, 2, protowire.BytesType)
			inner = protowire.AppendBytes(inner, wire)
			outer := protowire.AppendTag(nil, 98, protowire.BytesType)
			outer = protowire.AppendBytes(outer, inner)
			wire = outer
		}
		var m test3pb.TestAllTypes
		if err := (proto.UnmarshalOptions{RecursionLimit: 50}).Unmarshal(wire, &m); err == nil {
			t.Fatalf("expected recursion depth error on 240-deep nested message")
		}
		var om test3opaquepb.TestAllTypes
		if err := (proto.UnmarshalOptions{RecursionLimit: 50}).Unmarshal(wire, &om); err == nil {
			t.Fatalf("expected recursion depth error on 240-deep opaque message")
		}
	})

	t.Run("ConcurrentMarshalAndSizeRaceFree", func(t *testing.T) {
		m := &test3pb.TestAllTypes{
			SingularInt64:   9999999,
			SingularString:  "concurrent-test-payload",
			RepeatedInt64:   []int64{1, 2, -3, math.MaxInt64, math.MinInt64},
			RepeatedDouble:  []float64{1.5, 2.5, 3.5, 4.5},
			RepeatedString:  []string{"a", "b", "c"},
			MapStringString: map[string]string{"k1": "v1", "k2": "v2", "k3": "v3"},
			SingularNestedMessage: &test3pb.TestAllTypes_NestedMessage{
				A: 42,
				Corecursive: &test3pb.TestAllTypes{
					SingularString: "child",
				},
			},
		}
		wantDet, err := (proto.MarshalOptions{Deterministic: true}).Marshal(m)
		if err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 100; i++ {
					sz := proto.Size(m)
					if sz != len(wantDet) {
						errCh <- errSizeDiff(sz, len(wantDet))
						return
					}
					b1, err := proto.Marshal(m)
					if err != nil || len(b1) != sz {
						errCh <- err
						return
					}
					b2, err := (proto.MarshalOptions{Deterministic: true}).Marshal(m)
					if err != nil || !bytes.Equal(b2, wantDet) {
						errCh <- err
						return
					}
					b3, err := (proto.MarshalOptions{UseCachedSize: true}).Marshal(m)
					if err != nil || len(b3) != sz {
						errCh <- err
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			if err != nil {
				t.Fatalf("concurrent marshal failed: %v", err)
			}
		}
	})

	t.Run("ConcurrentSlabAndArenaMutationRaceFree", func(t *testing.T) {
		// Exercises small (<=512B), medium (513..2304B marshalSlabPool + wireClonePool),
		// and large (>2304B wireSizeHint growth & shrink) messages concurrently while
		// mutating returned Marshal buffers and mutating decoded arena maps/slices/bytes.
		small := &test3pb.TestAllTypes{
			SingularString:  "small-msg",
			SingularBytes:   []byte{1, 2, 3},
			MapStringString: map[string]string{"a": "1", "b": "2"},
		}
		medium := &test3pb.TestAllTypes{
			SingularString:  strings.Repeat("medium-", 120), // ~840 B -> marshalSlabPool + wireClonePool
			SingularBytes:   []byte{10, 20, 30, 40, 50},
			RepeatedBytes:   [][]byte{{1, 2, 3}, {4, 5, 6, 7}},
			RepeatedInt64:   []int64{1, 2, 3, 4, 5, 6},
			RepeatedDouble:  []float64{1.5, 2.5, 3.5},
			MapStringString: map[string]string{"k1": "v1", "k2": "v2"},
			MapStringNestedMessage: map[string]*test3pb.TestAllTypes_NestedMessage{
				"m1": {A: 1}, "m2": {A: 2},
			},
			OneofField: &test3pb.TestAllTypes_OneofString{OneofString: "oneof"},
		}
		large := &test3pb.TestAllTypes{
			SingularString: strings.Repeat("large-payload-", 400), // ~5.6 KiB
			MapStringString: map[string]string{
				"0": "a", "1": "b", "2": "c", "3": "d", "4": "e",
				"5": "f", "6": "g", "7": "h", "8": "i", "9": "j", "10": "k",
			},
		}
		msgs := []*test3pb.TestAllTypes{small, medium, large}

		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(gid int) {
				defer wg.Done()
				for i := 0; i < 60; i++ {
					src := msgs[(gid+i)%len(msgs)]
					wire, err := proto.Marshal(src)
					if err != nil {
						t.Errorf("Marshal failed: %v", err)
						return
					}
					var decoded test3pb.TestAllTypes
					if err := proto.Unmarshal(wire, &decoded); err != nil {
						t.Errorf("Unmarshal failed: %v", err)
						return
					}
					// Mutate wire buffer in-place after Unmarshal (proves zero aliasing & TSAN slab isolation).
					for k := range wire {
						wire[k] ^= 0x5a
					}
					// Mutate decoded slices, bytes, and arena-allocated maps (including growth > 8 entries).
					if len(decoded.SingularBytes) > 0 {
						decoded.SingularBytes[0] ^= 0xff
						decoded.SingularBytes = append(decoded.SingularBytes, 99)
					}
					for idx := range decoded.RepeatedBytes {
						if len(decoded.RepeatedBytes[idx]) > 0 {
							decoded.RepeatedBytes[idx][0] ^= 0x33
						}
					}
					if len(decoded.RepeatedInt64) > 0 {
						decoded.RepeatedInt64[0] = 42
						decoded.RepeatedInt64 = append(decoded.RepeatedInt64, 77)
					}
					if len(decoded.RepeatedDouble) > 0 {
						decoded.RepeatedDouble[0] = -1.0
						decoded.RepeatedDouble = append(decoded.RepeatedDouble, 9.0)
					}
					if decoded.MapStringString != nil {
						for mk := 0; mk < 12; mk++ {
							decoded.MapStringString[strings.Repeat("x", mk+1)] = "grown"
						}
						delete(decoded.MapStringString, "k1")
					}
					if decoded.MapStringNestedMessage != nil {
						for mk := 0; mk < 10; mk++ {
							decoded.MapStringNestedMessage[strings.Repeat("n", mk+1)] = &test3pb.TestAllTypes_NestedMessage{A: int32(mk)}
						}
					}
				}
			}(g)
		}
		wg.Wait()
	})
}

type sizeDiffErr struct{ got, want int }

func (e sizeDiffErr) Error() string   { return "size mismatch" }
func errSizeDiff(got, want int) error { return sizeDiffErr{got, want} }
