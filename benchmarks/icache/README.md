# L1i Cache Thrashing Benchmark (Table-Driven VM vs Codegen)

Measures Marshal and Unmarshal throughput as the number of distinct Protobuf
message types (`N = 1..512`) grows past CPU L1 instruction cache and L2 cache
capacities.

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
/internal\/impl\.\(\*MessageInfo\)\.(marshalBackward|sizePointerFast|unmarshalPointerFast)$/ { vm += $2 }
/internal\/impl\.(validUTF8String|validUTF8Bytes|putVarintBackwardSlow)$/ { vm += $2 }
END {
  printf "vtprotobuf Marshal+Size: %.1f KiB\n", vt_m/1024
  printf "vtprotobuf Unmarshal:    %.1f KiB\n", vt_u/1024
  printf "Table-driven VM (total): %.1f KiB\n", vm/1024
}'
```
