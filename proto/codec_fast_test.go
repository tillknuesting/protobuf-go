// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package proto_test

import (
	"runtime"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	test3pb "google.golang.org/protobuf/internal/testprotos/test3"
)

func TestDecodeArenaSliceIsolationAndGC(t *testing.T) {
	// Build a large (> 4 KiB) message so decodeArena slabs (strings, structs,
	// []string, []*NestedMessage) are all exercised.
	const N = 80
	src := &test3pb.TestAllTypes{
		SingularString: strings.Repeat("x", 64),
	}
	for i := 0; i < N; i++ {
		child := &test3pb.TestAllTypes{
			SingularString: "child-str-" + strings.Repeat("a", i%25),
			RepeatedString: []string{"tag-a", "tag-b", "tag-c"},
			RepeatedNestedMessage: []*test3pb.TestAllTypes_NestedMessage{
				{A: int32(i * 2)},
				{A: int32(i*2 + 1)},
			},
			MapStringString: map[string]string{
				"k1": "v1-" + strings.Repeat("b", i%17),
				"k2": "v2",
			},
			RepeatedDouble: []float64{1.25, 2.5, 3.75},
			RepeatedFloat:  []float32{0.5, 1.5, 2.5, 3.5, 4.5},
			RepeatedInt64:  []int64{1735689600000 + int64(i), -int64(i), 7},
		}
		src.RepeatedNestedMessage = append(src.RepeatedNestedMessage, &test3pb.TestAllTypes_NestedMessage{
			A:           int32(i),
			Corecursive: child,
		})
	}

	wire, err := proto.Marshal(src)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if len(wire) <= 4096 {
		t.Fatalf("expected wire > 4096 bytes to exercise slabs, got %d", len(wire))
	}

	// Mutate wire after Unmarshal to verify zero aliasing.
	wireCopy := slices.Clone(wire)
	var got test3pb.TestAllTypes
	if err := proto.Unmarshal(wireCopy, &got); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	for i := range wireCopy {
		wireCopy[i] = 0xff
	}
	if !proto.Equal(src, &got) {
		t.Fatalf("roundtrip mismatch after mutating wire buffer")
	}

	// Verify 3-index slice cap isolation: appending to any child's RepeatedString
	// or RepeatedNestedMessage must NOT corrupt any sibling slice.
	for i := 0; i < N; i++ {
		c := got.RepeatedNestedMessage[i].Corecursive
		c.RepeatedString = append(c.RepeatedString, "appended")
		c.RepeatedNestedMessage = append(c.RepeatedNestedMessage, &test3pb.TestAllTypes_NestedMessage{A: 9999})
	}
	for i := 0; i < N; i++ {
		c := got.RepeatedNestedMessage[i].Corecursive
		wantTags := []string{"tag-a", "tag-b", "tag-c", "appended"}
		if !slices.Equal(c.RepeatedString, wantTags) {
			t.Fatalf("child %d RepeatedString corrupted: got %v, want %v", i, c.RepeatedString, wantTags)
		}
		if len(c.RepeatedNestedMessage) != 3 ||
			c.RepeatedNestedMessage[0].A != int32(i*2) ||
			c.RepeatedNestedMessage[1].A != int32(i*2+1) ||
			c.RepeatedNestedMessage[2].A != 9999 {
			t.Fatalf("child %d RepeatedNestedMessage corrupted", i)
		}
	}

	// Retain a single nested pointer + string across forced GC cycles.
	retainedMsg := got.RepeatedNestedMessage[N/2]
	retainedStr := retainedMsg.Corecursive.MapStringString["k1"]
	got = test3pb.TestAllTypes{}
	runtime.GC()
	runtime.GC()
	if retainedMsg.A != N/2 || !strings.HasPrefix(retainedStr, "v1-") {
		t.Fatalf("retained values corrupted after GC: A=%d str=%q", retainedMsg.A, retainedStr)
	}
}

func TestUseCachedSizeMarshalSmallAndEmpty(t *testing.T) {
	msgs := []*test3pb.ForeignMessage{
		{},
		{C: 42, D: -7},
	}
	for _, m := range msgs {
		sz := proto.Size(m)
		b, err := proto.MarshalOptions{UseCachedSize: true}.Marshal(m)
		if err != nil {
			t.Fatalf("UseCachedSize Marshal(%v): %v", m, err)
		}
		if len(b) != sz {
			t.Fatalf("len(b)=%d != Size=%d", len(b), sz)
		}
		if b == nil {
			t.Fatalf("Marshal of valid message returned nil slice")
		}
		prefix := []byte("HDR:")
		b2, err := proto.MarshalOptions{UseCachedSize: true}.MarshalAppend(prefix, m)
		if err != nil {
			t.Fatalf("UseCachedSize MarshalAppend: %v", err)
		}
		if string(b2[:4]) != "HDR:" || !slices.Equal(b2[4:], b) {
			t.Fatalf("MarshalAppend mismatch: got %x, want HDR:+%x", b2, b)
		}
	}
}

func TestFastZeroCheckReset(t *testing.T) {
	src := &test3pb.TestAllTypes{
		SingularInt64:  1234567890123,
		SingularString: "fresh",
		MapStringString: map[string]string{
			"a": "b",
		},
	}
	wire, err := proto.Marshal(src)
	if err != nil {
		t.Fatal(err)
	}

	// Dirty destination must be completely reset.
	dst := &test3pb.TestAllTypes{
		SingularInt32:   999,
		SingularString:  "stale",
		RepeatedString:  []string{"old1", "old2"},
		MapStringString: map[string]string{"stale": "val"},
	}
	dst.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 999, protowire.VarintType), 1))

	if err := proto.Unmarshal(wire, dst); err != nil {
		t.Fatalf("Unmarshal into dirty message: %v", err)
	}
	if !proto.Equal(src, dst) {
		t.Fatalf("dirty message not properly reset:\ngot  %v\nwant %v", dst, src)
	}
	if len(dst.ProtoReflect().GetUnknown()) != 0 {
		t.Fatalf("unknown fields not cleared on reset")
	}

	// Unmarshal empty wire into dirty struct must clear everything.
	if err := proto.Unmarshal(nil, dst); err != nil {
		t.Fatalf("Unmarshal empty into dirty: %v", err)
	}
	if !proto.Equal(&test3pb.TestAllTypes{}, dst) {
		t.Fatalf("expected empty message after Unmarshal(nil, dst), got %v", dst)
	}
}
