// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package impl_test

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"google.golang.org/protobuf/internal/impl"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	newspb "google.golang.org/protobuf/internal/testprotos/news"
	test3pb "google.golang.org/protobuf/internal/testprotos/test3"
	"google.golang.org/protobuf/internal/testprotos/textpb3"
)

func FuzzFastVMVsUpstreamEager(f *testing.F) {
	seed, _ := proto.Marshal(&test3pb.TestAllTypes{
		SingularInt64:         -123456789,
		SingularString:        "hello-world",
		SingularBytes:         []byte{1, 2, 3},
		RepeatedInt64:         []int64{0, 1, -1, 100000},
		RepeatedDouble:        []float64{1.5, -0.0, 2.5},
		RepeatedString:        []string{"a", "b", "c"},
		MapStringString:       map[string]string{"k": "v", "": "empty"},
		SingularNestedMessage: &test3pb.TestAllTypes_NestedMessage{A: 7},
		RepeatedNestedMessage: []*test3pb.TestAllTypes_NestedMessage{{A: 1}, {A: 2}},
	})
	f.Add(seed)
	f.Add([]byte{0x92, 0x00, 0x00})
	f.Add([]byte{0x00, 0x00})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		impl.DiffFastVsEager(
			t,
			func() (any, any) { return &test3pb.TestAllTypes{}, &test3pb.TestAllTypes{} },
			func(a, b any) bool { return proto.Equal(a.(proto.Message), b.(proto.Message)) },
			data,
		)
	})
}

func FuzzFastBackwardScalars(f *testing.F) {
	seed, _ := proto.Marshal(&textpb3.Scalars{
		SBool:     true,
		SInt32:    -42,
		SInt64:    -1 << 50,
		SUint32:   1 << 30,
		SUint64:   1 << 62,
		SSint32:   -99999,
		SSint64:   -999999999999,
		SFixed32:  0xdeadbeef,
		SFixed64:  0x0102030405060708,
		SSfixed32: -123456,
		SSfixed64: -9876543210,
		SFloat:    float32(math.Copysign(0, -1)),
		SDouble:   math.Copysign(0, -1),
		SBytes:    []byte{0, 1, 2, 255},
		SString:   strings.Repeat("héllo", 40),
	})
	f.Add(seed)
	f.Add([]byte{0x30, 0x80, 0x80, 0x80, 0x80, 0x30}) // >32-bit sint32 varint must mask to uint32 before DecodeZigZag
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		impl.DiffFastBackward(
			t,
			func() any { return &textpb3.Scalars{} },
			func(a, b any) bool { return proto.Equal(a.(proto.Message), b.(proto.Message)) },
			data,
		)
	})
}

func FuzzFastBackwardArticle(f *testing.F) {
	seed, _ := proto.Marshal(&newspb.Article{
		Author:  "Ada Lovelace",
		Date:    &timestamppb.Timestamp{Seconds: 1700000000, Nanos: 123456789},
		Title:   "Notes on the Analytical Engine",
		Content: strings.Repeat("computation ", 20),
		Status:  newspb.Article_PUBLISHED,
		Tags:    []string{"math", "computing", "", strings.Repeat("x", 150)},
		Attachments: []*anypb.Any{
			{TypeUrl: "type.googleapis.com/a", Value: []byte{1, 2, 3}},
			{},
		},
	})
	f.Add(seed)
	f.Add([]byte{0x30, 0x80, 0x80, 0x80, 0x80, 0x30}) // >32-bit sint32 varint must mask to uint32 before DecodeZigZag
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		impl.DiffFastBackward(
			t,
			func() any { return &newspb.Article{} },
			func(a, b any) bool { return proto.Equal(a.(proto.Message), b.(proto.Message)) },
			data,
		)
	})
}

func FuzzFastBackwardMap(f *testing.F) {
	seed, _ := proto.Marshal(&newspb.KeyValueAttachment{
		Name: "headers",
		Data: map[string]string{
			"":                       "",
			"short":                  "val",
			strings.Repeat("k", 200): strings.Repeat("v", 200),
		},
	})
	f.Add(seed)
	f.Add([]byte{0x30, 0x80, 0x80, 0x80, 0x80, 0x30}) // >32-bit sint32 varint must mask to uint32 before DecodeZigZag
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		impl.DiffFastBackward(
			t,
			func() any { return &newspb.KeyValueAttachment{} },
			func(a, b any) bool { return proto.Equal(a.(proto.Message), b.(proto.Message)) },
			data,
		)
	})
}

func FuzzFastBackwardAllTypesAndOneofs(f *testing.F) {
	seed, _ := proto.Marshal(&test3pb.TestAllTypes{
		SingularInt64:   -123456789,
		SingularUint64:  1<<63 + 7,
		SingularString:  "hello-world",
		SingularBytes:   []byte{1, 2, 3},
		RepeatedUint64:  []uint64{0, 1, 127, 128, 1 << 40, math.MaxUint64},
		RepeatedInt64:   []int64{0, -1, 1, 100000},
		RepeatedDouble:  []float64{1.5, math.Copysign(0, -1), 2.5},
		RepeatedString:  []string{"a", "b", "c"},
		MapInt32Int32:   map[int32]int32{1: -2, 0: 5},
		MapStringString: map[string]string{"k": "v", "": "empty"},
		OneofField: &test3pb.TestAllTypes_OneofNestedMessage{
			OneofNestedMessage: &test3pb.TestAllTypes_NestedMessage{A: 99},
		},
		SingularNestedMessage: &test3pb.TestAllTypes_NestedMessage{A: 7},
		RepeatedNestedMessage: []*test3pb.TestAllTypes_NestedMessage{{A: 1}, {A: 2}},
	})
	seed2, _ := proto.Marshal(&test3pb.TestAllTypes{
		OneofField: &test3pb.TestAllTypes_OneofString{OneofString: "oneof-str"},
	})
	f.Add(seed)
	f.Add(seed2)
	f.Add([]byte{0xca, 0x02, 0x08, 0x30, 0x30, 0x30, 0x30, 0x30, 0x30, 0xa0, 0x7f}) // packed float32 signaling NaN must match upstream bit-for-bit
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		impl.DiffFastBackward(
			t,
			func() any { return &test3pb.TestAllTypes{} },
			func(a, b any) bool { return proto.Equal(a.(proto.Message), b.(proto.Message)) },
			data,
		)
	})
}

func TestFastBackwardLargeAndEdgeCases(t *testing.T) {
	// 1. Oversized payloads: both > 4 KiB (grows pooled scratch) and > 300 KiB (exceeds marshalPoolMaxCap=256 KiB).
	for _, contentLen := range []int{0, 100, 8192, 300 * 1024} {
		art := &newspb.Article{
			Author:  "bench",
			Date:    &timestamppb.Timestamp{Seconds: 42, Nanos: 99},
			Title:   "big",
			Content: strings.Repeat("a", contentLen),
			Status:  newspb.Article_REVOKED,
			Tags:    []string{"t1", "t2"},
			Attachments: []*anypb.Any{
				nil,
				{},
				{TypeUrl: "u", Value: []byte{1, 2, 3}},
			},
		}
		det, err := (proto.MarshalOptions{Deterministic: true}).Marshal(art)
		if err != nil {
			t.Fatalf("contentLen=%d Deterministic Marshal failed: %v", contentLen, err)
		}
		impl.DiffFastBackward(
			t,
			func() any { return &newspb.Article{} },
			func(a, b any) bool { return proto.Equal(a.(proto.Message), b.(proto.Message)) },
			det,
		)

		// Also verify non-deterministic Marshal + MarshalAppend into small & exact buffers.
		nd, err := proto.Marshal(art)
		if err != nil || len(nd) != len(det) {
			t.Fatalf("contentLen=%d non-det mismatch: err=%v len=%d/%d", contentLen, err, len(nd), len(det))
		}
		var rt newspb.Article
		if err := proto.Unmarshal(nd, &rt); err != nil {
			t.Fatalf("contentLen=%d non-det roundtrip unmarshal failed: %v", contentLen, err)
		}
		if !proto.Equal(&rt, art) {
			t.Fatalf("contentLen=%d non-det semantic mismatch", contentLen)
		}
		appSmall, err := (proto.MarshalOptions{Deterministic: true}).MarshalAppend(make([]byte, 0, 16), art)
		if err != nil || !bytes.Equal(appSmall, det) {
			t.Fatalf("contentLen=%d MarshalAppend(cap=16) mismatch: err=%v", contentLen, err)
		}
		appFit, err := (proto.MarshalOptions{Deterministic: true}).MarshalAppend(make([]byte, 0, len(det)+32), art)
		if err != nil || !bytes.Equal(appFit, det) {
			t.Fatalf("contentLen=%d MarshalAppend(fit) mismatch: err=%v", contentLen, err)
		}
	}

	// 2. Invalid UTF-8 rejected in both deterministic and non-deterministic backward paths.
	badStr := string([]byte{0xff, 0xfe})
	badMsgs := []proto.Message{
		&newspb.Article{Author: badStr},
		&newspb.Article{Tags: []string{"ok", badStr}},
		&newspb.KeyValueAttachment{Data: map[string]string{badStr: "ok"}},
		&newspb.KeyValueAttachment{Data: map[string]string{"ok": badStr}},
		&newspb.KeyValueAttachment{Data: map[string]string{strings.Repeat("k", 200): badStr}},
	}
	for i, m := range badMsgs {
		if _, err := proto.Marshal(m); err == nil {
			t.Errorf("case %d: non-deterministic Marshal accepted invalid UTF-8", i)
		}
		if _, err := (proto.MarshalOptions{Deterministic: true}).Marshal(m); err == nil {
			t.Errorf("case %d: deterministic Marshal accepted invalid UTF-8", i)
		}
	}

	// 3. Negative zero float32 / float64 must be encoded (proto3 signbit rule).
	nz := &textpb3.Scalars{
		SFloat:  float32(math.Copysign(0, -1)),
		SDouble: math.Copysign(0, -1),
	}
	b, err := proto.Marshal(nz)
	if err != nil {
		t.Fatalf("Marshal(-0.0) failed: %v", err)
	}
	if len(b) == 0 {
		t.Fatalf("Marshal(-0.0) dropped negative zero")
	}
	var got textpb3.Scalars
	if err := proto.Unmarshal(b, &got); err != nil {
		t.Fatalf("Unmarshal(-0.0) failed: %v", err)
	}
	if !math.Signbit(float64(got.SFloat)) || !math.Signbit(got.SDouble) {
		t.Fatalf("signbit lost across roundtrip: float=%v double=%v", got.SFloat, got.SDouble)
	}
}
