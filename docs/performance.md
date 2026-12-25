# moejs performance

How moejs compares with Sobek, QuickJS and V8 on the workload it was built
for, and how to reproduce the numbers.

[简体中文](performance.zh_CN.md)

## Setup

Unless a section says otherwise, numbers are medians of 5 runs on 2026-10-01: 13th Gen Intel Core
i5-13500H (6 performance + 6 efficiency cores, hyperthreaded to 16 logical
CPUs), Linux, go1.26.6 linux/amd64. Serial rows are pinned to 8 threads
(`taskset -c 0-7 GOMAXPROCS=8`). The machine was not idle, so treat
differences under about 10% as noise. The baselines are Sobek
`v0.0.0-20260708062710` (pure Go), modernc.org/quickjs `v0.25.0` (QuickJS
translated to pure Go, measured on 2026-10-08 on the same machine),
quickjs-go `v0.7.7` (QuickJS, cgo) and v8go `v0.9.0` (V8, cgo).

The workload is new-api's 10 task plugins (6,358 lines) and 269 hook calls
recorded on Sobek, 47 of which throw. Every measurement is taken from the Go
caller's side and includes converting the arguments and the result. The cgo
engines exchange JSON text, and a host that uses them pays for it too. Every iteration checks
the result.

## Hook calls

All 269 cases in a loop, one goroutine, mean per call:

| Engine | Time | Bytes | Allocations |
|---|--:|--:|--:|
| **moejs** | **6.86 µs** | 4.7 KB | 30 |
| Sobek | 14.32 µs | 11.1 KB | 163 |
| modernc-quickjs | 35.16 µs | 5.4 KB | 100 |
| v8go | 56.64 µs ¹ | 5.3 KB | 104 |
| quickjs-go | 104.50 µs | 7.6 KB | 118 |

¹ v8go's timings varied widely on this machine. Read them as an order of
magnitude.

A few of moejs's 30 allocations are the benchmark adapter's own: boxing the
arguments and the result into the harness's interface types.
`Runtime.Call` itself allocates nothing. The rest come from the plugins'
objects and the conversions.

## Host path

`BenchmarkHostFlow`: the same 269 calls with everything new-api's host does
around them, mean per call. With Sobek's API the host deep-copies every
argument, because Sobek wraps Go maps live, and decodes a result through
`Export`, `json.Marshal` and `json.Unmarshal` into its struct. With moejs it
passes its maps as they are and unmarshals the bytes of `AppendJSON`. The
second row starts from each argument's JSON bytes, as the host holds stored
task data (`json.Unmarshal` + `ToValue` for Sobek, `ParseJSON` for moejs):

| Arguments | moejs | Sobek |
|---|--:|--:|
| Go values | 12.92 µs / 5.1 KB / 37 allocs | 22.80 µs / 13.8 KB / 206 |
| JSON bytes | 17.45 µs / 8.4 KB / 79 | 36.30 µs / 15.0 KB / 252 |

A 10 KiB JSON-shaped host round trip (`identity(v) { return v }`, no
property reads) is 177 ns / 6 allocs in moejs against Sobek's 308 ns / 10
allocs, although Sobek's live-proxy `ToValue` pays nothing until JavaScript
reads a field.

## Runtimes

A new runtime with new-api's host globals, then evaluating a plugin module
in it. Memory is the Go heap retained per live runtime:

| | moejs | Sobek | modernc-quickjs | quickjs-go | v8go |
|---|--:|--:|--:|--:|--:|
| New runtime | 1.39 µs / 27 allocs | 2.20 µs / 47 | 179.8 µs / 87 | 381.7 µs / 135 | 1152.7 µs ¹ / 54 |
| + largest plugin (alibaba) | 71.0 µs / 479 | 321.8 µs / 4,499 | 4,326 µs ² | 3,230 µs ² | 2,493 µs ¹ ² |
| + smallest plugin (sora) | 7.0 µs / 81 | 37.6 µs / 672 | 1,124 µs ² | 1,070 µs ² | 1,349 µs ¹ ² |
| Retained, alibaba, 512 runtimes | 80.5 KiB | 263.6 KiB | 226.8 KiB ⁴ | 347.9 KiB ³ | 1,544 KiB ³ |
| Retained, sora, 64 runtimes | 11.8 KiB | 49.2 KiB | | | |

¹ v8go, see the note above. ² Includes compiling the script, which the
QuickJS engines and V8 do per context. ³ The engine's own heap (QuickJS
`malloc_size`, V8 used heap size). ⁴ How much the resident set grew per
runtime: modernc.org/quickjs allocates outside the Go heap and keeps no
in-use count. The figure also moves with memory the process freed earlier,
so the smaller plugins, measured after other runtimes were closed, are left
out.

Compiling the largest plugin takes 2.2 ms in moejs and 2.6 ms in Sobek, once
per process. With `Options{MutableIntrinsics: true}` a new runtime costs
35.9 µs and a live alibaba runtime retains 229.4 KiB.

## Micro-benchmarks

moejs vs Sobek, 100 iterations per operation:

| Case | moejs | Sobek | Speed-up | Allocations (moejs / Sobek) |
|---|--:|--:|--:|--:|
| Property read, monomorphic | 6.4 µs | 18.9 µs | 2.9x | 9 / 96 |
| Property read, polymorphic | 6.6 µs | 13.3 µs | 2.0x | 8 / 11 |
| Function call | 6.4 µs | 12.0 µs | 1.9x | 9 / 89 |
| Closure | 17.6 µs | 58.9 µs | 3.3x | 211 / 1,094 |
| Array push + for-of | 7.3 µs | 64.7 µs | 8.9x | 15 / 719 |
| String concatenation | 20.7 µs | 34.5 µs | 1.7x | 399 / 712 |
| String methods | 181 µs | 791 µs | 4.4x | 909 / 11,811 |
| `JSON.parse` | 7.3 ms | 43.3 ms | 5.9x | 66k / 807k |
| `JSON.stringify` | 4.7 ms | 14.5 ms | 3.1x | 1,415 / 237k |
| `Object.keys` + `Object.assign` | 268 µs | 777 µs | 2.9x | 609 / 17,302 |
| RegExp test + replace | 193 µs | 552 µs | 2.9x | 2,210 / 9,503 |
| `new Error` + throw + catch | 30.2 µs | 72.8 µs | 2.4x | 300 / 1,393 |

## Plugin scenarios


The default moejs no-copy, 8 MiB image, 8-worker cell was unstable. Its median uses all 11 collected trials (three original trials, five automatic retries, and one complete three-trial recheck), rather than discarding the slower attempts. All other throughput cells use three trials. The protocol, binaries, warmup, duration and canary limits were unchanged.

| Attempt | Start time (UTC+08:00) | req/s |
|---|---|---:|
| 1 | 2026-11-29T22:52:53.179434+08:00 | 560.377 |
| 2 | 2026-11-29T23:17:28.785015+08:00 | 618.407 |
| 3 | 2026-11-29T23:42:05.145710+08:00 | 609.154 |
| 4 | 2026-11-29T23:57:57.473806+08:00 | 552.140 |
| 5 | 2026-11-29T23:58:12.290683+08:00 | 565.684 |
| 6 | 2026-11-29T23:58:27.103072+08:00 | 561.244 |
| 7 | 2026-11-29T23:58:41.940701+08:00 | 563.148 |
| 8 | 2026-11-29T23:58:56.850492+08:00 | 512.861 |
| 9 | 2026-11-30T00:02:53.545476+08:00 | 598.719 |
| 10 | 2026-11-30T00:03:08.329120+08:00 | 584.271 |
| 11 | 2026-11-30T00:03:23.095402+08:00 | 581.806 |

The complete V8 and plugin measurement session ran **2026-11-29 22:03 – 2026-11-30 00:03 (UTC+08:00)**. Charts use its start date, 2026-11-29; every row comes from this uninterrupted session.

![moejs plugin benchmark: interpreter and optional JIT](assets/plugin-bench.en.png)

Every row was remeasured in one session starting on 2026-11-29, including the default interpreter, optional JIT and all other engines. The chart shows throughput at 8 workers and memory at 32 workers. CPU placement, Go version and warm-up follow the previous plugin chart; the tables include every configuration.

- Intel Xeon E5-2699A v4 (Broadwell, 2.4 GHz), a KVM guest with 48 vCPUs, one thread per core and 16 MiB L3, with the benchmark pinned to 8 of the vCPUs (taskset 0-7, GOMAXPROCS=8), Debian 13, Go 1.26.6, gcc 14.2.
- One runtime per worker. A call hands JSON bytes to the engine to parse, calls the plugin, and serializes the result into bytes the host owns. Each run warms up for 2 s and measures 6 s (small and agent requests) or 8 s (large requests). Runs are sequential, the engine order changes for every cell, and throughput cells use the median of 3 runs, except the disclosed 11-trial image cell above.
- Each run records competing CPU time on the benchmark's 8 pinned vCPUs; runs averaging more than a quarter of a core are repeated. A short CPU-bound canary gates every run; image throughput and memory measurements also require a memory-bound canary to pass, screening for load from other guests on the host. A run more than 5% slower than both other runs of its cell is repeated.
- Small requests are 269 real calls to new-api's 10 task plugins. Agent requests are 8 different coding sessions of 100k tokens each (o200k_base): a system prompt, 12 tool definitions, a user task and the results of 67 to 102 tool calls (Go source, grep hits and test output). The agent plugin was written for this benchmark against the interface of new-api's task plugin buildSubmitRequest: it converts every message, renames the model, prefixes the system prompt, drops parameters and JSON Schema keywords the upstream rejects, and returns url, headers and body. Large requests take 25 MB in and 17 MB out.
- Memory is the Go heap still live after a GC plus the bytes glibc malloc has in use and mapped JIT code pages, read while every worker is stopped right after its last call. It reports the largest of 5 snapshots, includes the 32 runtimes and leaves out garbage waiting for collection.
- quickjs-go v0.7.7 turns its goroutine check on by default, which reads a goroutine stack on every API call. The charts show both settings. Both serialize with JSON.stringify, because Value.JSONStringify leaks. Sobek is the 2026-07-08 version.
- modernc.org/quickjs v0.25.0 is QuickJS translated to pure Go by the modernc toolchain, with no cgo. It has no JSON API, so the argument goes in as text that JSON.parse reads inside the engine, and JSON.stringify writes the result. It allocates through its own allocator, which gives no in-use figure, so it has no memory number.
- The C hosts are built with gcc 14.2: QuickJS 2026-06-04 with -O2, quickjs-ng 0.15.1 (the copy shipped in quickjs-go) with -O3.
- ParseJSONString reads the caller's string in place, so the caller must not change those bytes while the call's values are in use.
- JIT rows use `-tags moejs_jit` with the JIT on (the default), the default threshold of 1000 and tier D enabled. Input copying matches the corresponding default row. One timing lock covers each complete round. Memory runs warm for 2 s and report the peak of 5 snapshots over 3 s.

At 8 workers, JIT increases small-call throughput by 10.5% without input copying and 11.4% with copying, but reduces large agent-request throughput by 5.4% and 5.1%, respectively. Frequent Go fallbacks for dynamic property writes, iteration and builtins cost more than the compiled code saves on the agent workload.


Requests per second, median of 3 runs (11 for the disclosed unstable image cell):

| Scenario | Workers | moejs (no copy) | moejs | moejs + JIT (no copy) | moejs + JIT | Sobek | QuickJS pure Go (modernc) | quickjs-go (default) | quickjs-go (check off) | QuickJS (C) | quickjs-ng (C) |
|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|
| Small requests | 1 | 32,718 | 31,965 | 37,837 | 36,852 | 4,259 | 8,876 | 5,315 | 12,007 | 27,930 | 13,542 |
| Small requests | 8 | 209,123 | 195,739 | 231,033 | 218,101 | 20,854 | 41,433 | 4,616 | 84,826 | 222,136 | 108,431 |
| Small requests | 32 | 208,431 | 198,700 | 227,090 | 214,912 | 21,687 | 39,155 | 4,747 | 83,307 | 220,279 | 108,241 |
| Agent requests, 100k tokens | 1 | 969 | 896 | 917 | 849 | 85 | 93 | 133 | 135 | 256 | 186 |
| Agent requests, 100k tokens | 8 | 5,969 | 4,651 | 5,649 | 4,413 | 504 | 375 | 930 | 968 | 2,040 | 1,472 |
| Agent requests, 100k tokens | 32 | 6,438 | 5,268 | 6,075 | 4,964 | 494 | 344 | 889 | 947 | 2,008 | 1,459 |
| One 8 MiB image | 1 | 89.5 | 60.4 | 87.4 | 60.6 | 2.1 | 2.6 | 4.9 | 4.9 | 8.6 | 9.5 |
| One 8 MiB image | 8 | 566 | 275 | 574 | 275 | 16.0 | 13.0 | 35.9 | 35.7 | 67.2 | 71.2 |
| One 8 MiB image | 32 | 679 | 298 | 680 | 293 | 15.9 | 13.9 | 36.4 | 36.1 | 66.7 | 69.3 |
| Eight 1 MiB images | 1 | 88.7 | 60.1 | 86.7 | 60.5 | 2.2 | 2.5 | 4.9 | 4.9 | 8.6 | 8.6 |
| Eight 1 MiB images | 8 | 593 | 270 | 592 | 272 | 16.1 | 12.7 | 36.1 | 35.9 | 66.9 | 64.6 |
| Eight 1 MiB images | 32 | 667 | 295 | 671 | 290 | 16.6 | 13.1 | 35.7 | 35.9 | 66.6 | 69.7 |

Memory in use at 32 workers, MiB, including JIT code; modernc has no in-use figure:

| Scenario | moejs (no copy) | moejs | moejs + JIT (no copy) | moejs + JIT | Sobek | QuickJS pure Go (modernc) | quickjs-go (default) | quickjs-go (check off) | QuickJS (C) | quickjs-ng (C) |
|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|
| One 8 MiB image | 379 | 1,147 | 379 | 891 | 1,100 | — | 1,109 | 1,109 | 1,138 | 1,140 |
| Eight 1 MiB images | 361 | 1,129 | 361 | 874 | 1,104 | — | 1,109 | 1,109 | 1,138 | 1,141 |

## General JavaScript: V8 benchmark suite v7

![V8 benchmark suite v7: interpreter and optional JIT](assets/v8-bench.en.png)

Every engine was remeasured in the same session starting on 2026-11-29 using the suite's own `run.js` score. Xeon E5-2699A v4 KVM guest, 48 vCPUs, one thread per core, 16 MiB L3; Go 1.27.2. Engines run sequentially on CPU 10 with `GOMAXPROCS=1`, holding the timing lock for each complete round. Engine order rotates over 3 rounds. Each column keeps the run with the median total, including that run's eight program scores.

Go runners use `CGO_ENABLED=0` and `-trimpath`. moejs uses `-tags purego`; the JIT rows additionally use `moejs_jit` and start with `MOEJS_JIT=1`. Baseline sets `MOEJS_JIT_OPT=0`, tier D sets `1`; both keep the default threshold of 1000. Other engines use their default interpreter configurations.

| Engine | Version | Score |
|---|---|--:|
| moejs | 2026-11-29 snapshot | 1,442 |
| moejs + JIT (baseline) | 2026-11-29 snapshot | 2,486 |
| moejs + JIT (tier D) | 2026-11-29 snapshot | 3,367 |
| go-quickjs | github.com/go-quickjs/go-quickjs v0.28.0 | 1,045 |
| modernc | modernc.org/quickjs v0.25.0 | 330 |
| goant | github.com/robomotionio/goant v0.2.1 | 226 |
| goja | github.com/dop251/goja v0.0.0-20261020172427-7b1a02208696 | 172 |
| Sobek | github.com/grafana/sobek v0.0.0-20260708062710-267a0e055bb4 | 167 |
| QuickJS (C) | 2026-06-04 | 1,064 |

Each column comes from its engine's median-total run; every total is the geometric mean of its eight scores:

| Program | moejs | moejs + JIT (baseline) | moejs + JIT (tier D) | go-quickjs | modernc | goant | goja | Sobek | QuickJS (C) |
|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|
| Richards | 930 | 2,118 | 2,496 | 584 | 200 | 140 | 143 | 144 | 774 |
| DeltaBlue | 901 | 1,428 | 1,818 | 597 | 218 | 148 | 165 | 168 | 703 |
| Crypto | 1,020 | 2,321 | 6,571 | 934 | 200 | 143 | 71.1 | 70.8 | 884 |
| RayTrace | 1,376 | 2,697 | 2,877 | 1,070 | 409 | 183 | 154 | 153 | 1,246 |
| EarleyBoyer | 2,049 | 3,310 | 3,298 | 1,283 | 545 | 294 | 259 | 254 | 1,667 |
| RegExp | 1,179 | 1,214 | 1,205 | 975 | 141 | 182 | 154 | 155 | 317 |
| Splay | 2,768 | 3,368 | 3,072 | 1,768 | 1,028 | 843 | 590 | 472 | 2,665 |
| NavierStokes | 2,372 | 5,696 | 15,768 | 1,843 | 495 | 275 | 127 | 126 | 1,945 |
| **Total** | **1,442** | **2,486** | **3,367** | **1,045** | **330** | **226** | **172** | **167** | **1,064** |

The default interpreter scores 1.36× QuickJS (C). JIT is a separate opt-in configuration. `docs/assets/v8-bench-runs.jsonl` retains all three rounds; `docs/assets/v8-bench.json` is the chart input. `bench/scripts/v8_chart.py --table` prints this table and validates the totals.

## Intl

![moejs Intl against Node.js](assets/intl-bench.en.png)

Intl against Node.js 24.22 (V8, ICU 78.3), measured on 2026-10-25 with Go 1.26.6 on an Intel Xeon E5-2667 v4 (KVM guest, 14 vCPUs), pinned to 8 vCPUs. Both engines run the same modules of `bench/testdata` with TZ=UTC and the en-US locale: BenchmarkIntlFormat and BenchmarkIntlSegmenter for moejs, `bench/scripts/intl_format_node.mjs` and `intl_node.mjs` for Node.js. Every figure is the median of 7 runs. Each pair runs moejs and Node.js in turn, the first engine alternating, between canary runs that catch load from other guests on the host.

moejs formats 1.2 to 3.3 times as fast as Node.js and creates a formatter 4 to 15 times as fast. Per segment, Intl.Segmenter runs at 0.85x of Node.js on graphemes, 1.2x on words and 0.96x on sentences.

Time per call, median of 7 rounds. Speed is Node.js's time over moejs's:

| Case | moejs | Node.js | Speed |
|---|--:|--:|--:|
| NumberFormat ja-JP yen, format | 398 ns | 554 ns | 1.4x |
| NumberFormat ja-JP yen, formatToParts | 1.36 µs | 2.36 µs | 1.7x |
| NumberFormat de-DE decimal, format | 381 ns | 552 ns | 1.4x |
| DateTimeFormat Asia/Tokyo, format | 393 ns | 1.25 µs | 3.2x |
| DateTimeFormat Asia/Tokyo, formatToParts | 1.78 µs | 3.09 µs | 1.7x |
| `(n).toLocaleString()` | 386 ns | 464 ns | 1.2x |
| `date.toLocaleString()` | 462 ns | 1.54 µs | 3.3x |
| `new Intl.NumberFormat` | 4.86 µs | 20.0 µs | 4.1x |
| `new Intl.DateTimeFormat` | 5.66 µs | 86.4 µs | 15x |
| `new Intl.Segmenter` | 1.18 µs | 13.0 µs | 11x |
| Segmenter, per grapheme | 135 ns | 114 ns | 0.85x |
| Segmenter, per word | 187 ns | 219 ns | 1.2x |
| Segmenter, per sentence | 324 ns | 310 ns | 0.96x |
| First `toLocaleString` in a fresh process | 224 µs | 17.3 ms | 77x |

`bench/scripts/intl_webapi_bench.sh` builds the benchmarks and runs new rounds, and `uv run --with matplotlib bench/scripts/intl_webapi_chart.py` redraws this chart and the Web API chart below from `docs/assets/intl-webapi-bench.jsonl` (`--table` prints the numbers).

## Web APIs

![moejs Web APIs against Node.js](assets/webapi-bench.en.png)

The same fetch script runs in moejs and in Node.js 24 against a local loopback server, measured with `bench/cmd/webapibench` in the same rounds as Intl, on 2026-10-25. moejs is faster on small requests and on a streamed body, and server-sent events are the row where it is slower.

## node:fs

![moejs node:fs against Node.js](assets/nodefs-bench.en.png)

The same script, `bench/cmd/nodefsbench/fs-bench.mjs`, runs in moejs with package `node` and in Node.js 24.22 over the same tree of files, measured on 2026-10-25 like the Intl rounds, every figure the median of 7 rounds. moejs runs it in the default sandbox, with every path confined to the tree's root through `openat2` (or `os.Root`) and a read-only file system. It is faster on the promise forms, on reading 1 MiB as text, on recursive listings and on glob, level with Node.js on a flat `readdir`, and slower on `statSync`, on `readFileSync` of a small file and on base64.

`OUT=docs/assets/nodefs-bench.jsonl sh bench/scripts/intl_webapi_bench.sh -sections nodefs` runs new rounds, and `uv run --with matplotlib bench/scripts/intl_webapi_chart.py` redraws the chart from `docs/assets/nodefs-bench.jsonl` with the other two (`--table` prints the numbers).

## Another machine

hanxi measured these numbers for [#1](https://github.com/MoeForge/moejs/pull/1), which added modernc.org/quickjs to
the benchmarks: Intel Xeon E5-2650 v3 (2 × 10 cores, hyperthreaded to 40
logical CPUs), Linux, go1.26.0 linux/amd64, medians of 3 runs on 2026-10-08.
quickjs-go ran with its default settings, and V8 was not run.

| | moejs | Sobek | modernc-quickjs | quickjs-go |
|---|--:|--:|--:|--:|
| One plugin call | 21.4 µs / 4.8 KB / 29 | 45.8 µs / 11.3 KB / 163 | 111.6 µs / 5.4 KB / 100 | 316 µs / 7.8 KB / 118 |
| New runtime | 4.27 µs | 6.17 µs | 556 µs | 1,126 µs |
| + largest plugin (alibaba) | 247 µs | 931 µs | 10,666 µs | 7,530 µs |
| + smallest plugin (sora) | 22.2 µs | 111 µs | 2,944 µs | 2,694 µs |
| Retained, alibaba, 512 runtimes | 75.7 KiB | 264.2 KiB | 456 KiB ¹ | 347.9 KiB ² |

¹ How much the resident set grew. ² The engine's own heap.

## Reproducing

The benchmarks live in `bench/` and run new-api's plugins, which
`bench/testdata/plugins/fetch.sh` downloads at a pinned commit:

```sh
bench/testdata/plugins/fetch.sh
cd bench
go test -run xxx -bench 'Benchmark(HookSuite|HostFlow|NewRuntime|Instantiate|Compile|Micro)$' -benchmem -count 5 .
go test -run TestFootprint -v .
```

`bench/scripts/run_all.sh` runs the full set, including the parallel
throughput and per-phase benchmarks.

The plugin scenarios run in `bench/cmd/pluginbench`. `bench/scenarios/gen.py`
writes their inputs into `bench/testdata/scenarios` (git-ignored) and checks
them against `bench/scenarios/SHA256SUMS`, the hashes of the files the
figures above were measured with. No input is kept as data: the small
requests are the calls of `bench/testdata/fixtures`, the images are seeded
random bytes, and the agent sessions' tool results are lines of the Go 1.26.6
source tree, which gen.py finds with `GOTOOLCHAIN=go1.26.6 go env GOROOT`. It
needs the plugins and Python 3.9 or later:

```sh
python3 bench/scenarios/gen.py
cd bench
go run ./cmd/pluginbench -engine moejs -scenario agent100k -workers 8
```

`bench/scripts/plugin_ab.sh <base> <head>` runs the scenarios with moejs at
two git revisions or checkouts, after checking that both return the same
results. The C QuickJS and quickjs-ng columns come from a C host that is not
in the repository.

The November 29 charts use `bench/scripts/readme_bench.py` to run the
existing suite and plugin runners in rotated rounds. V8 runners use Go
1.27.2, `CGO_ENABLED=0`, `-trimpath`, and `-tags purego` for moejs; add
`moejs_jit` for its tagged runner. Plugin runners use Go 1.26.6,
`CGO_ENABLED=1` (for quickjs-go), `-trimpath`, `-ldflags=-funcalign=64`,
and only the JIT runner adds `-tags moejs_jit`. Plugin timing retains
CPUs 0–7, `GOMAXPROCS=8`, and 1/8/32 workers. The fixed CPU and memory
canaries require 211,000 and 440 requests/s, respectively. V8 runs on CPU
10 with `GOMAXPROCS=1`. One lock covers each full round; compilation and
checks run outside timing rounds on CPUs 0–9, 11–19 and 24–47. The runner accepts the binary, suite, scenario,
C-host and fixed memory-canary paths; `--help` lists the arguments. Raw
plugin measurements and output checksums are in `docs/assets/plugin-bench.jsonl`
and `docs/assets/plugin-bench-checks.jsonl`. The C hosts and the calibrated
reference binary are external inputs, as in the earlier plugin chart.

Render both languages with the existing chart scripts:

```sh
uv run --no-project --with matplotlib==3.11.2 bench/scripts/v8_chart.py
uv run --no-project --with matplotlib==3.11.2 bench/scripts/plugin_chart.py docs/assets/plugin-bench.jsonl
```

## PGO

`default.pgo` is recorded from the whole hook workload
(`go run -trimpath ./cmd/pgo` in `bench/` regenerates it). Go applies a
`default.pgo` automatically only in the main package's directory, so an
embedding program passes `-pgo=<path to moejs>/default.pgo` or copies the
profile into its own main package.

## JIT (optional)

The JIT is experimental and only in hosts built with
`go build -tags moejs_jit` (amd64 and arm64). In such a build it is on by
default; start the host with `MOEJS_JIT=0` to turn it off, or call
`moejs.SetJIT(false)` (or `true`) before creating the first `Runtime`.
After that, `SetJIT` changes nothing and returns the current state;
`moejs.JITEnabled()` reports it. Without the tag both report `false`.
The tagged build contains a small amount of assembly and generates machine
code at runtime; it does not need cgo. Environment settings are read once
at package initialization, before `main`.

| Setting | Default | Effect |
|---|---|---|
| `MOEJS_JIT` | on | `0` disables the JIT; any other value leaves it on. |
| `MOEJS_JIT_THRESHOLD` | `1000` | Calls before compilation. Functions with loops usually use one sixty-fourth of this threshold. Large functions with frequent interpreter fallbacks may use the full threshold. `0` compiles eligible functions on their first call. |
| `MOEJS_JIT_OPT` | on | `0` disables the optimizing tier D, leaving the baseline JIT. |
| `MOEJS_JIT_STATS` | off | `1` enables diagnostic counters and compilation progress on stderr; `2` also counts exits by site. |
| `MOEJS_JIT_WBEXIT` | off | `1` uses exits to Go for heap pointer stores during GC marking instead of the buffered write barrier. |
| `MOEJS_JIT_NOLIGHT` | empty | Debugging: `all` or comma-separated opcode names force full exits instead of light helpers. |

Further diagnostic switches, normally left unset: `MOEJS_JIT_PERFMAP=1`
writes `/tmp/perf-<pid>.map`; `MOEJS_JIT_DUMP=<dir>` also writes native code
files (with stats enabled, it prints tier D diagnostics; `2` adds refusal
details and is also the directory name). `MOEJS_JIT_NOMERGE=1` disables
merging guards and loads, `MOEJS_JIT_DFUNC=1` enables whole-function D
regions, and `MOEJS_JIT_STRICT=1` exposes optimizing compiler panics.

Executable memory backends support Linux, macOS, FreeBSD and Windows on
amd64 and arm64. arm64 has been tested only under QEMU. Other platforms,
or systems that deny executable memory, use the interpreter. Hardened
macOS applications and iOS are unsupported by the JIT.

Mapped code memory is capped at 256 MiB per process, with no separate
compiled-function count cap or public setting for the memory cap. Code is
released when its template tree is collected. Compiled frames support up
to 256 registers and each function has at most 16 D regions. With a
memory limit, tier D can still optimize hot loops. The JIT disables its
object pool so Go charges each allocation. Low thresholds can spend more
time compiling than they save, especially when scripts run once.

V8 suite v7, session started on 2026-11-29: single core, 3 rounds, keeping each
configuration's run with the median total. The default interpreter scored
**1,442**, baseline JIT **2,486 (1.72×)**, and baseline JIT + tier D
**3,367 (2.33×)**. Splay's score moves with GC phase. These results do
not predict short plugin-call performance; the plugin benchmark measures
those workloads separately.

At 8 workers, JIT increases small-call throughput by 10.5% without input copying and 11.4% with copying, but reduces large agent-request throughput by 5.4% and 5.1%, respectively. Frequent Go fallbacks for dynamic property writes, iteration and builtins cost more than the compiled code saves on the agent workload. See the [guide](guide.md#jit-optional)
for a runnable example.
