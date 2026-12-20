# L1i Cache Thrashing Benchmark (Table-Driven VMs vs Codegen)

Measures Marshal and Unmarshal throughput as the number of distinct Protobuf
message types (`N = 1..512`) grows past CPU L1 instruction cache and L2 cache
capacities across:

- **`protobuf`** (`tillknuesting/protobuf-go` zero-codegen table-driven VM, Marshal + Unmarshal)
- **`vtprotobuf`** (per-message codegen, Marshal + Unmarshal)
- **`hyperpb`** (`buf.build/go/hyperpb` v0.1.3 read-only dynamic TDP VM, safe default Unmarshal)
- **`hyperpb-arena`** (`hyperpb` with reused `Shared` arena + `WithAllowAlias(true)` zero-copy Unmarshal)

## Run

```bash
# Ensure protoc-gen-go and protoc-gen-go-vtproto are installed:
go install google.golang.org/protobuf/cmd/protoc-gen-go@latest
go install github.com/planetscale/vtprotobuf/cmd/protoc-gen-go-vtproto@latest

# Generate 512 distinct message types into ./gen (gitignored):
go run ./cmd/genproto

# Run pinned to 1 CPU core to isolate that core's L1i cache:
go test -bench=. -benchmem -benchtime=500ms -cpu=1 -run=^$
```

## Measure `.text` code footprint

```bash
go test -c -o /tmp/icache.test .
go tool nm -size /tmp/icache.test | awk '
/MarshalToSizedBufferVT$|MarshalVT$|SizeVT$/ { vt_m += $2 }
/UnmarshalVT$/ { vt_u += $2 }
/internal\/impl\..*\)\.(marshalBackward|marshalOnePass)$|internal\/impl\.fastMarshal$/ { vm_m += $2 }
/internal\/impl\..*\)\.unmarshalPointerFast$|internal\/impl\.fastUnmarshal$/ { vm_u += $2 }
/internal\/impl\..*(Fast|Backward|swiss|copyAndValidateUTF8|validUTF8|fastMap|countConsecutive)/ { vm_all += $2 }
/hyperpb\/internal\/tdp\/(vm|thunks)/ { hvm += $2 }
END {
  printf "vtprotobuf Marshal+Size:  %.1f KiB\n", vt_m/1024
  printf "vtprotobuf Unmarshal:     %.1f KiB\n", vt_u/1024
  printf "protobuf-fast hot Marshal:   %.1f KiB\n", vm_m/1024
  printf "protobuf-fast hot Unmarshal: %.1f KiB\n", vm_u/1024
  printf "protobuf-fast VM+helpers:    %.1f KiB\n", vm_all/1024
  printf "hyperpb TDP VM+thunks:    %.1f KiB\n", hvm/1024
}'
rm -f /tmp/icache.test
```
