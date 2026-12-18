# Production Readiness Guide (`tillknuesting/protobuf-go`)

This document describes how to adopt `tillknuesting/protobuf-go` safely in production, what safety and memory invariants it enforces, how it is tested against upstream `google.golang.org/protobuf`, and how to roll back instantaneously.

---

## 1. Drop-In Usage & Instant Rollback

Because this repository preserves the upstream module path (`module google.golang.org/protobuf`), **zero code changes, zero import changes, and zero `.pb.go` regeneration** are required. Every direct and transitive dependency in your binary (`google.golang.org/grpc`, `cel-go`, OpenTelemetry, etc.) uses the fast runtime automatically.

### Enable (1 line in `go.mod`)

```go
replace google.golang.org/protobuf => github.com/tillknuesting/protobuf-go v1.37.0-rc.1.fast.2
```

Then run:

```bash
go mod tidy
```

### Rollback (1 line)

Delete the `replace` line from `go.mod` and run `go mod tidy`. Because wire encodings and generated types are 100% identical to upstream `google.golang.org/protobuf`, rolling forward or back requires no schema, storage, or RPC changes.

### Runtime Escape Hatch

Building with `-tags=protoreflect` disables the table-driven fast path completely and routes every `Marshal`/`Unmarshal` call through the pure `protoreflect` reference implementation.

---

## 2. Upstream Base & Diff Surface

| Property | Value |
|---|---|
| Upstream repository | `github.com/protocolbuffers/protobuf-go` |
| Upstream base commit | `f523cf3` (`v1.37.0-rc.1.devel`, post-`v1.36.11`) |
| Minimum Go version | Go `1.26` (matches upstream `go.mod`) |
| Production files modified | 4 new internal files (`codec_fast.go`, `codec_map_fast.go`, `utf8_fast.go`) + 10 small hooks (**39 lines deleted** vs upstream) |
| Public API changes | **None** (all internal flags live under `internal/flags`) |

Fields or messages that use legacy/rare features (`MessageSet`, extensions, oneofs, custom `protoreflect` types, `dynamicpb`) automatically fall back to the unmodified upstream coder paths.

---

## 3. Memory, GC, and Buffer-Ownership Guarantees

| Concern | Guarantee |
|---|---|
| **Input wire-buffer aliasing (`Unmarshal`)** | **Never aliases `in.Buf` by default.** Callers may reuse, pool, or mutate the input slice immediately after `proto.Unmarshal` returns (safe with gRPC pooled buffers and `sync.Pool`). Opt-in `UnmarshalAliasStringsAndBytes` uses 3-index slicing (`s[:n:n]`) on `[]byte` fields so caller `append()` cannot overwrite the wire buffer. |
| **Worst-case slab retention (`decodeArena`)** | `decodeArena` is stack-allocated per `Unmarshal` call and **never pooled across calls**. Every backing slab is a normal GC-managed object with strict upper bounds: **≤ 8 KiB** for string and submessage struct slabs, **≤ 1 KiB** for `[]string` slabs, **≤ 512 B** for `[]*T` slabs. Retaining one field out of a multi-MB message can pin at most 8 KiB. |
| **Slice-append isolation** | All slab-backed slices (`[]string`, `[]*T`) are returned with `cap == len` (3-index slicing), so `append(msg.Items, x)` always reallocates and never corrupts neighboring slices. |
| **Lazy/Opaque submessage buffer pinning** | `unmarshalLazyFastMessageSlice` checks `cap(b) <= 4096` (not only `len(b)`) before string aliasing, ensuring a small lazy field inside a large parent wire buffer never pins the parent buffer. |
| **Marshal scratch pool (`marshalBufPool`)** | Per-P `sync.Pool` scratch starts at **4 KiB** and is capped at **256 KiB**. Messages larger than 256 KiB allocate an exact-sized output buffer directly and are never returned to the pool. |

---

## 4. Security, Wire-Spec, and Concurrency Invariants

- **Strict Proto3 UTF-8 validation:** Every string field, repeated string, and `map<string, *>` key/value enforces UTF-8 on both `Unmarshal` and `Marshal` (deterministic and non-deterministic). The fused SWAR validator falls back to stdlib `unicode/utf8` on the first non-ASCII byte and is fuzzed across all alignment offsets `0..7`.
- **Hostile-input / DoS resilience:**
  - Recursion depth (`opts.depth <= 0`) is enforced uniformly across nested messages, maps, and `validateFast` (opaque lazy validation).
  - Tag field numbers are validated against `[protowire.MinValidNumber, protowire.MaxValidNumber]` everywhere, including map-entry tags in lazy alias decoders.
  - Partially populated repeated slices (`opMessageSlice`, `opStringSlice`, `opInt64PackedSlice`) are rolled back cleanly on decode errors.
  - `marshalBackward`'s `default:` branch fails closed (`errFallbackTwoPass`) so an unclassified opcode can never silently drop a field.
- **Concurrency safety:**
  - Concurrent `proto.Marshal` and `proto.Size` on a shared immutable message are data-race free (`sizecache` updates guard `atomic.StoreInt32` with `atomic.LoadInt32(scPtr) != want`, avoiding both races and cross-core MESI cache-line invalidation).
  - Opaque lazy fields use atomic pointer loads (`AtomicGetPointer`) and pass all upstream `internal/race_test/lazy` tests under `-race`.
- **Endianness & pointer safety:**
  - Bulk packed `double`/`float`/`fixed32`/`fixed64` copies are gated on `isLittleEndian` with portable `binary.LittleEndian` fallbacks on big-endian architectures (`s390x`, `ppc64`).
  - All `unsafe` pointer conversions pass `go test -gcflags=all=-d=checkptr ./...` across the entire repository.

---

## 5. Hardening Audit Findings Resolved

Before tagging `v1.37.0-rc.1.fast.1` / `v1.37.0-rc.1.fast.2`, a line-by-line audit of the entire diff against `upstream/master`, differential fuzzing, and real CNCF production schema benchmarks (`etcd`, `cilium`, `containerd`, `opentelemetry-go`) identified and resolved:

1. **Over-32-bit `sint32` wire varints (`codec_fast.go`, `codec_map_fast.go`):** Caught by `FuzzFastBackwardScalars` — masked `v & math.MaxUint32` before `protowire.DecodeZigZag` to match upstream `codec_gen.go` so bit 32 never leaks into bit 31.
2. **Empty proto3 `bytes` decoding (`codec_fast.go`):** Matched upstream `consumeBytesNoZero` so empty proto3 `bytes` decode to `nil` (not `emptyBuf[:]`).
3. **Aliased `[]byte` capacity isolation (`codec_fast.go`, `codec_map_fast.go`):** Added 3-index slicing (`sb[:len(sb):len(sb)]`) under `UnmarshalAliasStringsAndBytes`.
4. **Map-entry tag range validation in opaque lazy alias decoder (`codec_fast.go`):** Added `MinValidNumber..MaxValidNumber` rejection on malformed map entry tags.
5. **Lazy slice parent-buffer pinning (`codec_fast.go`):** Changed `len(b) <= 4096` to `cap(b) <= 4096` before enabling string aliasing in `unmarshalLazyFastMessageSlice`.
6. **Map recursion depth in `validateFast` (`codec_fast.go`):** Enforced `opts.depth <= 0` on `opMapStringString*` during opaque lazy wire validation.
7. **`SupportUnmarshalReset` struct layout guard (`codec_fast.go`):** Verified `Field(0).Offset == 0 && Field(0).Type == reflect.TypeFor[MessageState]()` before enabling fast reset.
8. **Packed `int64` slice error rollback (`codec_fast.go`):** Rolled back `*sp = (*sp)[:oldLen]` if `decodePackedInt64` fails on malformed varints.
9. **Lazy pointer nil guard & fail-closed backward default (`codec_fast.go`):** Guarded `lazy != nil && *lazy != nil` before dereference, replaced magic flag literal with `piface.MarshalUseCachedSize`, and made `marshalBackward`'s `default:` return `errFallbackTwoPass`.
10. **Zero-alloc `opFallback` / `oneof` backward marshaling & `opUint64PackedSlice` (`v1.37.0-rc.1.fast.2`, `codec_fast.go`):** Eliminated double-marshal fallbacks when a parent message contains a `oneof` or fallback child (`cilium` `flow.Flow` Marshal improved `0.84× → 1.79×`; `containerd` `ListContainers` Marshal `2.83× → 4.61×`; OTLP Traces/Logs Marshal `1.46× → 2.47×`).
11. **Tail-aware & progressive `decodeArena` slab sizing (`v1.37.0-rc.1.fast.2`, `codec_fast.go`):** Passed remaining element count `count - k` to `refillStructSlab`, progressed slice slabs `16 → 32 → 64`, and tightened small-payload thresholds (`cilium` `flow.Flow` Unmarshal improved `1.02× → 1.40×` with `B/op` `4.98 K → 2.94 K`; OTLP `otlpmetrichttp` flipped `0.89× → 1.11×` with `-10.9 KiB B/op`).

---

## 6. Verification Matrix

All checks below run automatically in [`.github/workflows/ci.yml`](./.github/workflows/ci.yml) and passed prior to releasing `v1.37.0-rc.1.fast.2`:

| Verification Check | Result |
|---|---|
| `go vet -composites=false -copylocks=false` (all modified packages) | **PASS** |
| `go test ./...` (entire upstream + fork suite) | **PASS** |
| `go test -tags=protoreflect ./...` | **PASS** |
| `go test -tags=purego ./...` | **PASS** |
| `go test -gcflags=all=-d=checkptr ./...` (full repo pointer checker) | **PASS** |
| `go test -race ./...` (full repo including `internal/race_test/lazy`) | **PASS** |
| 10-target cross-compile (`linux/{amd64,arm64,386,arm,s390x,ppc64,riscv64}`, `js/wasm`, `darwin/arm64`, `windows/amd64`) | **10 / 10 PASS** |
| Cross-engine gRPC interop (`tillknuesting/grpc-protobuf-perf-demo`, `bufconn` & `tcp`, `-race`) | **PASS** |
| CNCF real-schema & built-in suites (`etcd`, `cilium`, `containerd`, `opentelemetry-go`) | **12 / 12 wire wins (1.30×–4.61×)** |
| Differential fuzzing (10 targets: `FuzzSWARUTF8`, `FuzzSWARPackedInt64`, `FuzzFastVMVsUpstreamEager`, `FuzzFastBackward{Scalars,Article,Map,AllTypesAndOneofs}`, `FuzzFastVM{Proto3Open,Proto3Opaque,Proto2Open}`) | **1,060,960 execs · 0 failures** |

---

## 7. Operational Notes & Maintenance

- **Upstream security & bug fixes:** This is an independent community performance fork. Monitor [`protocolbuffers/protobuf-go` releases](https://github.com/protocolbuffers/protobuf-go/releases) and sync/rebase when upstream ships security advisories or new edition features.
- **Re-running fuzzers locally:**
  ```bash
  go test -fuzz=^FuzzFastVMVsUpstreamEager$ -fuzztime=60s ./internal/impl
  go test -fuzz=^FuzzFastBackwardScalars$ -fuzztime=60s ./internal/impl
  go test -fuzz=^FuzzFastVMProto3Open$ -fuzztime=60s ./proto
  go test -fuzz=^FuzzFastVMProto3Opaque$ -fuzztime=60s ./proto
  ```
