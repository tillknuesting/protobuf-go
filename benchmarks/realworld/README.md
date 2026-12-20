# Real-World CNCF & L1 Cache-Thrashing Benchmark Suite

Measures `proto.Marshal` and `proto.Unmarshal` throughput and heap allocations across:

1. **Real-World CNCF Production Schemas (`BenchmarkCNCFMarshal`, `BenchmarkCNCFUnmarshal`):**
   - **OpenTelemetry (`go.opentelemetry.io/proto/otlp` v1.10.0):**
     - `OTelTraces` (~9.4 KB): `ExportTraceServiceRequest` with multi-span traces, events, trace/span ID `bytes`, and `KeyValue`/`AnyValue` `oneof` attributes.
     - `OTelMetrics` (~6.7 KB): `ExportMetricsServiceRequest` with `Sum` and `Histogram` `oneof` data points, `optional` flags/bounds, and packed `bucket_counts`/`explicit_bounds` slices.
     - `OTelLogs` (~7.2 KB): `ExportLogsServiceRequest` with nested structured `AnyValue` log bodies and resource/log attributes.
   - **etcd v3 (`go.etcd.io/etcd/api/v3` v3.6.9):**
     - `EtcdRangeResp` (~15.6 KB): `RangeResponse` with 100 `mvccpb.KeyValue` pairs (`[]byte` keys/values + revision varints).
     - `EtcdTxnReq` (~2.0 KB): `TxnRequest` with `Compare` + `RequestOp` `oneof` success/failure branches.
   - **Envoy xDS v3 (`github.com/envoyproxy/go-control-plane/envoy` v1.40.0):**
     - `EnvoyCLA` (~7.5 KB): `ClusterLoadAssignment` with 8 localities × 8 `LbEndpoint`s, `Address` `oneof`s, and `Metadata` (`map<string, *structpb.Struct>` / `map<string, *structpb.Value>`), compared directly against Envoy's built-in `vtprotobuf` `MarshalVTStrict()`.
   - **Prometheus (`github.com/prometheus/client_model` v0.6.2, Proto2):**
     - `PromMetricFamily` (~8.9 KB): Proto2 `MetricFamily` exercising `*string`, `*float64`, `*uint64` presence pointers and histogram buckets.

2. **Synthetic L1i + L1d Cache-Thrashing Schemas (`BenchmarkL1ThrashMarshal`, `BenchmarkL1ThrashUnmarshal` vs `vtprotobuf`):**
   - `MegaWide256`: Single 256-field message (> 2 KB Go struct = 32+ cache lines) mixing sparse skips, 2-byte tags (`>= 16`), `proto3 optional` pointers, `oneof`s, maps, and packed slices.
   - `Proto2Wide128`: 128-field Proto2 message with `*int64`, `*int32`, `*double`, `*bool`, `*string`, and `bytes` presence pointers.
   - `DeepGraph` (~17.9 KB): 4-level heterogeneous message graph combining `oneof` variants, `map<string, *Leaf>`, `map<string, string>`, and packed `[]int64`/`[]double` slices.
   - `Poly256Types_2048Set`: **256 distinct compiled message schemas** × **2,048 pre-allocated live message instances** (> 2 MiB working set) visited in pseudo-random order to thrash both L1i (48 KiB) and L1d/L2 (32 KiB / 1 MiB) simultaneously.

## Run

```bash
# Ensure protoc, protoc-gen-go, and protoc-gen-go-vtproto are on PATH:
export PATH="/usr/local/go/bin:$HOME/go/bin:$PATH"

cd benchmarks/realworld

# Generate the synthetic L1-thrashing .pb.go + _vtproto.pb.go files into ./gen (gitignored):
go run ./cmd/genl1thrash

# Run the full CNCF + L1-thrashing benchmark suite pinned to 1 CPU core:
go test -tags=vtprotobuf -bench=. -benchmem -benchtime=300ms -cpu=1 -run=^$
```
