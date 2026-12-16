package icachebench

import (
	"fmt"
	"math/rand"
	"testing"

	"buf.build/go/hyperpb"
	"google.golang.org/protobuf/benchmarks/icache/gen"
	"google.golang.org/protobuf/proto"
)

var (
	allMsgs       = gen.AllSampleMessages()
	allFactories  = gen.AllNewFactories()
	allHyperTypes []*hyperpb.MessageType
	allWires      [][]byte
	sinkBytes     []byte
	sinkMsg       gen.VTMessage
	sinkHyper     *hyperpb.Message
)

func init() {
	allWires = make([][]byte, len(allMsgs))
	allHyperTypes = make([]*hyperpb.MessageType, len(allMsgs))
	for i, m := range allMsgs {
		b, err := proto.Marshal(m)
		if err != nil {
			panic(err)
		}
		allWires[i] = b
		dst := allFactories[i]()
		if err := proto.Unmarshal(b, dst); err != nil {
			panic(err)
		}
		if err := dst.UnmarshalVT(b); err != nil {
			panic(err)
		}
		ht := hyperpb.CompileMessageDescriptor(m.ProtoReflect().Descriptor())
		allHyperTypes[i] = ht
		if i == 0 || i == len(allMsgs)-1 {
			hm := hyperpb.NewMessage(ht)
			if err := hm.Unmarshal(b); err != nil {
				panic(err)
			}
			if !proto.Equal(hm, m) {
				panic(fmt.Sprintf("hyperpb mismatch on Msg%03d", i))
			}
		}
	}
}

func makeOrder(n int) []int {
	const seqLen = 4096
	rng := rand.New(rand.NewSource(42))
	order := make([]int, seqLen)
	if n == 1 {
		return order
	}
	perm := make([]int, n)
	for i := range perm {
		perm[i] = i
	}
	pos := 0
	for pos < seqLen {
		rng.Shuffle(n, func(i, j int) { perm[i], perm[j] = perm[j], perm[i] })
		for _, idx := range perm {
			if pos >= seqLen {
				break
			}
			order[pos] = idx
			pos++
		}
	}
	return order
}

var workingSets = []int{1, 8, 16, 32, 64, 128, 256, 512}

func BenchmarkICacheMarshal(b *testing.B) {
	for _, n := range workingSets {
		order := makeOrder(n)
		const mask = 4096 - 1
		b.Run(fmt.Sprintf("N=%03d/protobuf", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				m := allMsgs[order[i&mask]]
				out, err := proto.Marshal(m)
				if err != nil {
					b.Fatal(err)
				}
				sinkBytes = out
			}
		})
		b.Run(fmt.Sprintf("N=%03d/vtprotobuf", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				m := allMsgs[order[i&mask]]
				out, err := m.MarshalVT()
				if err != nil {
					b.Fatal(err)
				}
				sinkBytes = out
			}
		})
	}
}

func BenchmarkICacheUnmarshal(b *testing.B) {
	for _, n := range workingSets {
		order := makeOrder(n)
		const mask = 4096 - 1
		b.Run(fmt.Sprintf("N=%03d/protobuf", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				idx := order[i&mask]
				dst := allFactories[idx]()
				if err := proto.Unmarshal(allWires[idx], dst); err != nil {
					b.Fatal(err)
				}
				sinkMsg = dst
			}
		})
		b.Run(fmt.Sprintf("N=%03d/vtprotobuf", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				idx := order[i&mask]
				dst := allFactories[idx]()
				if err := dst.UnmarshalVT(allWires[idx]); err != nil {
					b.Fatal(err)
				}
				sinkMsg = dst
			}
		})
		b.Run(fmt.Sprintf("N=%03d/hyperpb", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				idx := order[i&mask]
				m := hyperpb.NewMessage(allHyperTypes[idx])
				if err := m.Unmarshal(allWires[idx]); err != nil {
					b.Fatal(err)
				}
				sinkHyper = m
			}
		})
		b.Run(fmt.Sprintf("N=%03d/hyperpb-arena", n), func(b *testing.B) {
			b.ReportAllocs()
			shared := new(hyperpb.Shared)
			opt := hyperpb.WithAllowAlias(true)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				idx := order[i&mask]
				m := shared.NewMessage(allHyperTypes[idx])
				if err := m.Unmarshal(allWires[idx], opt); err != nil {
					b.Fatal(err)
				}
				sinkHyper = m
				shared.Free()
			}
			sinkHyper = nil
		})
	}
}
