<div align="center">

<img src="docs/assets/moejs-logo.svg" width="160" alt="moejs">

# moejs

纯 Go 实现的 JavaScript 运行时，用来在 Go 程序里运行 JS 插件。

<p align="center">
  <strong>简体中文</strong> |
  <a href="./README.md">English</a>
</p>

</div>

moejs 支持现代 JavaScript，运行的 80,971 个 test262 测试全部通过。
默认使用纯 Go 解释器，构建时可开启实验性 JIT。

## 性能

<p align="center">
  <img src="docs/assets/plugin-bench.zh.png" alt="moejs 与其他引擎在 8 并发下的插件吞吐量和 32 并发下的内存占用">
</p>

8 并发时，解释器用 `ParseJSONString`（直接读调用方的字符串）每秒处理 **199,618** 个小请求，
用 `ParseJSON`（复制保留的字符串）每秒处理 **191,290** 个。
开启 JIT 和 tier D 后，这两个接口的小请求吞吐量分别提高 **13.8%** 和 **14.6%**，
处理 10 万 token 的 agent 请求时吞吐量分别降低 **2.0%** 和 **1.4%**。
每个请求带一张 8 MiB 图片时，32 并发下 `ParseJSONString` 占用 **379 MiB** 内存，`ParseJSON` 占用 **891 MiB**。

[插件测试结果与方法](docs/performance.zh_CN.md#插件场景) · 2026-12-31 · Xeon E5-2699A v4 · 8 个 vCPU · Go 1.26.6

<p align="center">
  <img src="docs/assets/v8-bench.zh.png" alt="moejs 解释器、baseline JIT、tier D 和其他引擎在 V8 benchmark suite v7 上的得分">
</p>

在 V8 benchmark suite v7 上，解释器得分 **1,399**，是 QuickJS (C) 的 **1.34 倍**。
baseline JIT 得分 **2,356**（解释器的 **1.68 倍**），启用 tier D 后得分 **3,188**（**2.28 倍**）。

[各项得分与测试方法](docs/performance.zh_CN.md#通用-javascriptv8-benchmark-suite-v7) · 2026-12-31 · Xeon E5-2699A v4 · 1 个 vCPU · Go 1.27.2 · `-tags purego`

## 功能

- **[纯 Go 解释器](docs/guide.zh_CN.md#寄存器字节码虚拟机)** — 使用 `CGO_ENABLED=0` 构建，无需 C 工具链。
  加上 `-tags purego` 可关闭 moego 的 SIMD 汇编。
- **[可选 JIT](docs/guide.zh_CN.md#jit可选)** — 在 amd64 和 arm64 上，`-tags moejs_jit` 开启实验性 JIT。
  设置 `MOEJS_JIT=0` 或在创建第一个运行时前调用 `moejs.SetJIT(false)` 即可关闭。
- **[Go 互操作](docs/guide.zh_CN.md#值)** — `FromGo` 按需转换支持的 map、切片和 `json.RawMessage` 中的对象或数组，直接转换只含简单标量字段的结构体。
  用 `ParseJSON` 或 `ParseJSONString` 读入 JSON，用 `Unmarshal` 读出结果，用 `NativeFunc` 注册可返回 Promise 的 Go 函数。
- **[沙箱与隔离](docs/guide.zh_CN.md#隔离)** — 运行时默认共享冻结的内建对象，各自有独立的全局变量、时区和时钟。
  Go 宿主控制 `import` 和 `import()`，还可以限制或禁用 `eval` 和 `Function`。
- **[TypeScript](docs/guide.zh_CN.md#typescript)** — `CompileTS` 按 Node.js 的方式剥离类型。
  [`CompileInteractive`](docs/guide.zh_CN.md#交互式脚本) 支持 JavaScript 和 TypeScript 中的顶层 `await`。
- **[事件循环和定时器](docs/guide.zh_CN.md#事件循环和定时器)** — `eventloop` 包提供定时器和单个任务的超时限制。
  [`AsyncContextTracker`](docs/guide.zh_CN.md#异步任务的宿主上下文) 在 Promise 回调和 `await` 前后跟踪宿主上下文。
- **[Web API](docs/guide.zh_CN.md#web-api)** — `webapi` 包提供 `fetch`、Streams、`URL`、`AbortController` 和 `performance`。
  宿主提供 HTTP 客户端并控制网络访问。
- **[沙箱中的 Node.js 模块](docs/guide.zh_CN.md#nodejs-模块)** — `node` 包提供 `node:fs`、`node:fs/promises` 和 `node:buffer`。
  文件访问通过 `os.Root` 限制在一个目录内，在 Linux 的 amd64 和 arm64 上还使用 `openat2`。
- **[中断与错误](docs/guide.zh_CN.md#中断)** — 任意 goroutine 都能调用 `Interrupt`，JavaScript 错误带有 V8 风格的调用栈。
- **[内存上限](docs/guide.zh_CN.md#内存上限)** — 超过 `Options.MemoryLimit` 会触发脚本无法捕获的中断。
  `Stats` 报告内存分配量和其他计数。

## 快速上手

```sh
go get github.com/MoeForge/moejs
```

moejs 需要 Go 1.25 或更高版本。唯一的运行时依赖是 [moego](https://github.com/MoeForge/moego)。

下面的程序只编译一次插件，并向插件提供 Go 函数 `apiBase`。
插件根据 JSON 输入构造请求，Go 将结果读入结构体。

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

使用指南介绍了[运行时池](docs/guide.zh_CN.md#运行时与运行时池)、[模块图](docs/guide.zh_CN.md#模块图)、
[TypeScript](docs/guide.zh_CN.md#typescript) 和[事件循环](docs/guide.zh_CN.md#事件循环和定时器)。
API 说明见 [pkg.go.dev](https://pkg.go.dev/github.com/MoeForge/moejs)。

下面的命令用插件负载录制的 [PGO profile](docs/performance.zh_CN.md#pgo) 构建程序。

```sh
go build -pgo="$(go list -m -f '{{.Dir}}' github.com/MoeForge/moejs)/default.pgo" .
```

## JavaScript 支持

moejs 支持 ES 模块和经典脚本，可使用类、生成器、async/await、`Proxy`、`BigInt` 和类型化数组。
[test262 测试结果](bench/test262/RESULTS.md)中，**80,971 个通过**，**0 个失败**，**14,268 个跳过**。
[TODO.md](TODO.md) 列出尚未支持的特性和已知限制。

moejs 目前处于 alpha 阶段。1.0 之前，API 可能随版本变化。

## 测试

尚未下载外部数据时，依赖这些数据的测试会跳过。
独立的 `bench` 模块需要 Go 1.26.6 或更高版本和 C 编译器。

```sh
bench/testdata/plugins/fetch.sh
bench/test262/fetch.sh
bench/tscorpus/fetch.sh

go test ./...
cd bench && go test -timeout 30m ./...
```

## 致谢

moejs 的 Go 互操作参考了 goja 和 Sobek，虚拟机设计参考了 QuickJS、V8、Lua、JavaScriptCore 和 SpiderMonkey，
解析器参考了 TypeScript 和 esbuild，冻结内建对象的做法参考了 SES。
测试和基准使用 [test262](https://github.com/tc39/test262)、[new-api](https://github.com/QuantumNous/new-api)、
Sobek、esbuild、modernc.org/quickjs、quickjs-go 和 v8go。

Intl 的区域数据来自 [Unicode CLDR](https://cldr.unicode.org/)，格式化代码移植自 [ICU](https://icu.unicode.org/)。
`Date.parse` 的解析器、调用栈格式和 “is not a function” 报错中的被调用者文本移植自 [V8](https://v8.dev/)。

## 许可证

moejs 采用 [Apache License 2.0](LICENSE) 许可。Unicode CLDR、Unicode 字符数据库和 IDNA 数据，
以及从 ICU 和 V8 移植的代码，各自适用其许可证。
嵌入 moejs 的程序需要附带 [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES) 第 1 至 4 节的声明。

基准测试使用的 new-api 任务插件采用 AGPL-3.0 许可，需要[单独下载](bench/testdata/plugins/README.md)。
