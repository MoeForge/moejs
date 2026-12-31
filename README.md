<div align="center">

<img src="docs/assets/moejs-logo.svg" width="160" alt="moejs">

# moejs

A JavaScript runtime in pure Go, for running JavaScript plugins inside Go programs.

<p align="center">
  <a href="./README.zh_CN.md">简体中文</a> |
  <strong>English</strong>
</p>

</div>

moejs supports modern JavaScript and passes all 80,971 test262 tests it runs.
The pure-Go interpreter runs by default, and you can enable an experimental JIT at build time.

## Performance

<p align="center">
  <img src="docs/assets/plugin-bench.en.png" alt="Plugin throughput at 8 workers and memory use at 32 workers for moejs and other engines">
</p>

With 8 workers, the interpreter handled **199,618** small requests per second with `ParseJSONString`
(reads the caller’s string) and **191,290** with `ParseJSON` (copies retained strings).
For those two APIs, enabling the JIT with tier D raised small-request throughput by **13.8%** and **14.6%**,
respectively, and lowered throughput on 100k-token agent requests by **2.0%** and **1.4%**.
With one 8 MiB image per request, 32 workers used **379 MiB** with `ParseJSONString` and **891 MiB** with `ParseJSON`.

[Plugin results and method](docs/performance.md#plugin-scenarios) · 2026-12-31 · Xeon E5-2699A v4 · 8 vCPUs · Go 1.26.6

<p align="center">
  <img src="docs/assets/v8-bench.en.png" alt="V8 benchmark suite v7 scores for the moejs interpreter, baseline JIT, tier D and other engines">
</p>

On the V8 benchmark suite v7, the interpreter scored **1,399**, or **1.34×** the QuickJS (C) score.
The baseline JIT scored **2,356** (**1.68×** the interpreter score) and tier D scored **3,188** (**2.28×**).

[Individual scores and method](docs/performance.md#general-javascript-v8-benchmark-suite-v7) · 2026-12-31 · Xeon E5-2699A v4 · 1 vCPU · Go 1.27.2 · `-tags purego`

## Features

- **[Pure Go interpreter](docs/guide.md#register-bytecode-vm)** — moejs builds with `CGO_ENABLED=0` and needs no C toolchain.
  Add `-tags purego` to disable moego’s SIMD assembly.
- **[Optional JIT](docs/guide.md#jit-optional)** — On amd64 and arm64, `-tags moejs_jit` enables the experimental JIT.
  Disable it with `MOEJS_JIT=0` or call `moejs.SetJIT(false)` before creating the first runtime.
- **[Go interop](docs/guide.md#values)** — `FromGo` converts supported maps, slices and `json.RawMessage` objects or arrays
  on demand and handles simple scalar structs directly. Use `ParseJSON` or `ParseJSONString` for input,
  `Unmarshal` for results and `NativeFunc` for Go functions that can return promises.
- **[Sandbox and isolation](docs/guide.md#isolation)** — Runtimes share frozen intrinsics by default and have their own globals,
  time zone and clock. Go controls `import` and `import()` and can limit or disable `eval` and `Function`.
- **[TypeScript](docs/guide.md#typescript)** — `CompileTS` strips types as Node.js does.
  [`CompileInteractive`](docs/guide.md#interactive-scripts) supports top-level `await` in JavaScript and TypeScript.
- **[Event loop and timers](docs/guide.md#event-loop-and-timers)** — The `eventloop` package adds timers and per-task timeouts.
  [`AsyncContextTracker`](docs/guide.md#host-context-across-asynchronous-jobs) tracks host context across promise callbacks and `await`.
- **[Web APIs](docs/guide.md#web-apis)** — The `webapi` package adds `fetch`, Streams, `URL`, `AbortController` and `performance`.
  The host supplies the HTTP client and controls network access.
- **[Sandboxed Node.js modules](docs/guide.md#nodejs-modules)** — The `node` package provides `node:fs`, `node:fs/promises` and `node:buffer`.
  File access stays under one directory via `os.Root` and, on Linux amd64 and arm64, `openat2`.
- **[Interrupts and errors](docs/guide.md#interrupts)** — Any goroutine can call `Interrupt`, and JavaScript errors carry V8-style stacks.
- **[Memory limits](docs/guide.md#memory-limit)** — Exceeding `Options.MemoryLimit` triggers an interrupt that scripts cannot catch.
  `Stats` reports allocations and other counters.

## Quick start

```sh
go get github.com/MoeForge/moejs
```

moejs requires Go 1.25 or later. Its only runtime dependency is [moego](https://github.com/MoeForge/moego).

This program compiles a plugin once and gives it a Go function, `apiBase`.
The plugin builds a request from JSON, and Go reads the result into a struct.

```go
package main

import (
	"fmt"
	"log"

	"github.com/MoeForge/moejs"
)

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	mod, err := moejs.Compile("plugin.js", `
		export function buildRequest(task) {
			return { url: apiBase() + "/tasks", prompt: task.prompt.trim() }
		}
	`)
	check(err)
	build, err := mod.Hook("buildRequest")
	check(err)

	rt := moejs.NewRuntime(moejs.Options{})
	base := func(*moejs.Realm, moejs.Value, []moejs.Value) (moejs.Value, error) {
		return moejs.String("https://api.example.com"), nil
	}
	check(rt.SetGlobal("apiBase", moejs.NativeFunc(base)))
	check(rt.Load(mod))

	arg, err := rt.ParseJSONString(`{"prompt":" cat "}`)
	check(err)
	result, err := rt.Call(build, arg)
	check(err)
	var req struct{ URL, Prompt string }
	check(rt.Unmarshal(result, &req))
	fmt.Println(req.URL, req.Prompt) // https://api.example.com/tasks cat
}
```

The guide covers [runtime pools](docs/guide.md#runtimes-and-pools), [module graphs](docs/guide.md#module-graphs),
[TypeScript](docs/guide.md#typescript) and the [event loop](docs/guide.md#event-loop-and-timers).
See [pkg.go.dev](https://pkg.go.dev/github.com/MoeForge/moejs) for the API.

This command builds your program with the [PGO profile](docs/performance.md#pgo) recorded from the plugin workload.

```sh
go build -pgo="$(go list -m -f '{{.Dir}}' github.com/MoeForge/moejs)/default.pgo" .
```

## JavaScript support

moejs runs ES modules and classic scripts with classes, generators, async/await, `Proxy`, `BigInt` and typed arrays.
In the [test262 results](bench/test262/RESULTS.md), **80,971 tests passed**, **0 failed** and **14,268 were skipped**.
[TODO.md](TODO.md) lists unsupported features and known limitations.

moejs is in alpha. The API may change between releases before 1.0.

## Testing

Tests that depend on external inputs are skipped until you download them.
The separate `bench` module requires Go 1.26.6 or later and a C compiler.

```sh
bench/testdata/plugins/fetch.sh
bench/test262/fetch.sh
bench/tscorpus/fetch.sh

go test ./...
cd bench && go test -timeout 30m ./...
```

## Acknowledgements

moejs draws on goja and Sobek for Go interop, QuickJS, V8, Lua, JavaScriptCore and SpiderMonkey for VM design,
TypeScript and esbuild for parsing, and SES for frozen intrinsics.
Tests and benchmarks use [test262](https://github.com/tc39/test262), [new-api](https://github.com/QuantumNous/new-api),
Sobek, esbuild, modernc.org/quickjs, quickjs-go and v8go.

Intl uses [Unicode CLDR](https://cldr.unicode.org/) locale data and formatting code ported from [ICU](https://icu.unicode.org/).
moejs ports the `Date.parse` parser, stack trace format and callee text in “is not a function” errors from [V8](https://v8.dev/).

## License

moejs is licensed under the [Apache License 2.0](LICENSE). Unicode CLDR, Unicode Character Database and IDNA data
and code ported from ICU and V8 retain their own licenses.
Programs that embed moejs must include the notices in sections 1–4 of [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES).

The benchmarks use new-api’s AGPL-3.0 task plugins, [downloaded separately](bench/testdata/plugins/README.md).
