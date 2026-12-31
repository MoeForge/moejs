<div align="center">

<img src="docs/assets/moejs-logo.svg" width="160" alt="moejs">

# moejs

纯 Go 实现的 JavaScript 运行时，用来在 Go 程序里运行 JS 插件。

<p align="center">
  <strong>简体中文</strong> |
  <a href="./README.md">English</a>
</p>

</div>

moejs 支持 ES 模块、类、async/await、Proxy、BigInt 等现代 JavaScript 特性，在 test262 一致性测试集上运行的 80,971 个测试全部通过。

默认构建使用纯 Go 解释器。需要时可单独开启实验性 JIT；下面分别列出两种配置的性能。

## 性能

<p align="center">
  <img src="docs/assets/plugin-bench.zh.png" alt="moejs 默认解释器和可选 JIT 与其他引擎的插件吞吐及内存对比">
</p>

**2026-12-31** 在 Xeon E5-2699A v4 KVM 虚拟机上测量，使用 CPU 0–7、`GOMAXPROCS=8` 和 Go 1.26.6。图表给出 8 并发下吞吐量的中位数，以及 32 并发处理单张 8 MiB 图片时 5 次内存快照的峰值。吞吐量通常取 3 轮中位数，使用 `ParseJSON` 的 JIT 行在单张 8 MiB 图片上取全部 11 次测量的中位数。

`moejs` 使用默认解释器，`moejs + JIT` 使用 `-tags moejs_jit` 并启用 tier D。标有 “no copy” 的行用 `ParseJSONString` 直接读取调用方的字符串。其他 moejs 行用 `ParseJSON` 直接读取字节，只复制需要保留的字符串数据。JIT 内存包含机器码页。modernc 没有占用内存统计。

| Engine | 小请求/秒 | agent 请求/秒 | 8 MiB 图请求/秒 | 32 并发内存（MiB） |
|---|--:|--:|--:|--:|
| moejs (no copy) | 199,618 | 6,311 | 802 | 379 |
| moejs | 191,290 | 4,665 | 291 | 891 |
| moejs + JIT (no copy) | 227,221 | 6,185 | 680 | 379 |
| moejs + JIT | 219,131 | 4,600 | 278 | 891 |
| Sobek | 20,099 | 489 | 15.7 | 1,100 |
| QuickJS pure Go (modernc) | 38,886 | 356 | 12.2 | — |
| quickjs-go (default) | 4,484 | 921 | 34.7 | 1,109 |
| quickjs-go (check off) | 83,105 | 952 | 34.4 | 1,108 |
| QuickJS (C) | 223,369 | 2,041 | 66.7 | 1,138 |
| quickjs-ng (C) | 107,677 | 1,473 | 69.4 | 1,140 |

8 并发时，启用 tier D 的 JIT 比默认解释器每秒多处理 13.8%（`ParseJSONString`）和 14.6%（`ParseJSON`）的小请求。对于 10 万 token 的 agent 请求，JIT 吞吐量分别降低 2.0%（`ParseJSONString`）和 1.4%（`ParseJSON`）。完整的 1、8、32 并发表、8 张 1 MiB 图结果和方法见 [docs/performance.zh_CN.md](docs/performance.zh_CN.md#插件场景)。

<p align="center">
  <img src="docs/assets/v8-bench.zh.png" alt="V8 benchmark suite v7：moejs 默认解释器、可选 baseline JIT、tier D 及其他引擎">
</p>

在 [V8 benchmark suite v7](docs/performance.zh_CN.md#通用-javascriptv8-benchmark-suite-v7) 上，**默认解释器得分为 1,399**，是 QuickJS (C) 的 **1.34 倍**。

可选的 baseline JIT 得分 **2,356（默认解释器的 1.68×）**，启用 tier D 后得分 **3,188（2.28×）**。使用 `-tags moejs_jit` 构建时，JIT 和 tier D 默认开启。设置 `MOEJS_JIT_OPT=0` 可仅使用 baseline JIT。

2026-12-31 在 CPU 0 上逐个运行引擎，设置 `GOMAXPROCS=1`。Go 程序用 Go 1.27.2 构建，moejs 另加 `-tags purego`。每轮轮换引擎顺序，取 3 轮中总分居中的一轮。各程序得分和版本见性能文档。

| Engine | 得分 |
|---|--:|
| moejs | 1,399 |
| moejs + JIT (baseline) | 2,356 |
| moejs + JIT (tier D) | 3,188 |
| go-quickjs | 973 |
| modernc | 324 |
| goant | 212 |
| goja | 154 |
| Sobek | 155 |
| QuickJS (C) | 1,044 |

## 功能

### 纯 Go

moejs 默认构建是纯 Go，自身 package 没有汇编，也不用 cgo。可以用
`CGO_ENABLED=0` 编译，交叉编译不需要 C 工具链。依赖 moego 在 amd64 和
arm64 上使用 SIMD 汇编，加 `-tags purego` 可一并关闭。可选 JIT 见下节。

### JIT（可选）

JIT 仍处于实验阶段，只存在于用 `go build -tags moejs_jit` 编译的宿主程序中
（amd64 和 arm64）。这样的构建默认开启 JIT；用 `MOEJS_JIT=0` 启动宿主即可关闭，
也可以在创建第一个 `Runtime` 之前调用 `moejs.SetJIT(false)`（或 `true`）。
此后 `SetJIT` 不再改变任何设置，只返回当前状态；`moejs.JITEnabled()` 报告该状态。
不带此 tag 时两者都返回 `false`。带此 tag 的构建包含少量汇编，
并在运行时生成机器码，不需要 cgo。环境变量在 package 初始化时读取一次，早于 `main`。

| 设置 | 默认值 | 作用 |
|---|---|---|
| `MOEJS_JIT` | 开启 | `0` 关闭 JIT；其他值保持开启。 |
| `MOEJS_JIT_THRESHOLD` | `1000` | 编译前的调用次数。含循环的函数通常使用此阈值的六十四分之一。经常回退到解释器的大型函数可能使用完整阈值。`0` 在首次调用时编译符合条件的函数。 |
| `MOEJS_JIT_OPT` | 开启 | `0` 关闭优化层 tier D，仅使用 baseline JIT。 |
| `MOEJS_JIT_STATS` | 关闭 | `1` 开启诊断计数，并向 stderr 输出编译进度；`2` 还按位置统计退出次数。 |
| `MOEJS_JIT_WBEXIT` | 关闭 | `1` 在 GC 标记期间退出到 Go 写入堆指针，不使用缓冲写屏障。 |
| `MOEJS_JIT_NOLIGHT` | 空 | 调试选项：`all` 或逗号分隔的 opcode 名称强制完整退出，不使用轻量 helper。 |

其他诊断开关通常无需设置：`MOEJS_JIT_PERFMAP=1` 写入 `/tmp/perf-<pid>.map`；
`MOEJS_JIT_DUMP=<dir>` 还会写入机器码文件（开启 stats 时输出 tier D 诊断；
值为 `2` 时增加拒绝编译的详情，同时以 `2` 为目录名）。
`MOEJS_JIT_NOMERGE=1` 禁用 guard 和 load 合并，`MOEJS_JIT_DFUNC=1`
开启整函数 D region，`MOEJS_JIT_STRICT=1` 使优化编译器的 panic 向外传播。

可执行内存 backend 支持 Linux、macOS、FreeBSD 和 Windows 的 amd64、arm64。
arm64 仅在 QEMU 下测试过。其他平台或禁止分配可执行内存的系统使用解释器。
JIT 不支持启用 hardened runtime 的 macOS 应用和 iOS。

每个进程映射的机器码内存上限为 256 MiB，没有单独的已编译函数数量上限，
也没有公开的内存上限设置。template tree 被回收时释放机器码。
编译后的 frame 最多支持 256 个寄存器，每个函数最多有 16 个 D region。
设置内存限制后，D 层仍可优化热点循环。JIT 会禁用对象池，由 Go 逐次计入
分配的内存。阈值过低时，编译开销可能超过执行节省的时间，尤其是只运行一次的脚本。

2026-12-31 在单核上运行了 3 轮 V8 suite v7，每个配置取总分居中的一轮。
默认解释器得分 **1,399**，baseline JIT 得分 **2,356（1.68×）**，
启用 tier D 后得分 **3,188（2.28×）**。倍数均以默认解释器为基准。
Splay 的得分会随 GC 阶段变化。

8 并发时，启用 tier D 的 JIT 比默认解释器每秒多处理 13.8%（`ParseJSONString`）和 14.6%（`ParseJSON`）的小请求。对于 10 万 token 的 agent 请求，JIT 吞吐量分别降低 2.0%（`ParseJSONString`）和 1.4%（`ParseJSON`）。
可运行的示例见 [guide](docs/guide.zh_CN.md#jit可选)。

### 和 Go 之间传值

插件函数直接接收 Go 的 map、切片、结构体和自定义类型，或者 JSON。插件读到 map 的哪一层，moejs 才转换哪一层，`json.RawMessage` 里的 JSON 文本也一样。返回值可以读成 Go 值或 JSON，也可以直接写进你自己的结构体，结果和 `json.Unmarshal` 相同。`json.RawMessage` 字段收到结果中对应部分的 JSON 文本，`DecodeOptions` 在解码之前限制结果的大小。宿主函数就是普通的 Go 函数，也可以返回 promise，之后在 Go 里兑现。

### 插件能接触到什么

插件能用的是 JavaScript 标准库和你装进去的全局变量。每个 `import` 和 `import()` 都交给你提供的 Go 函数解析，`eval` 和 `new Function` 可以限制源码长度，也可以关掉。内建对象是冻结的，所有运行时共用一份，所以每个插件看到的 `Array.prototype` 都一样。每个运行时有自己的全局变量和时区。插件需要修改内建对象时，宿主可以给运行时单独建一份可修改的内建对象。

### TypeScript

`CompileTS` 直接运行 TypeScript 模块，做法和 Node 的类型剥离一样：解析器丢掉类型语法，所以错误和调用栈指向 TypeScript 源码。enum、带值的 namespace 和其他会改变运行时行为的 TypeScript 写法会返回 `*SyntaxError`。

### 定时器和事件循环

单独的运行时没有定时器。`eventloop` 包提供 `setTimeout`、`setInterval` 和 `setImmediate`，以及一个事件循环，宿主函数可以在别的 goroutine 里干活，再回到循环上兑现 promise。

### Web API

`webapi` 包在带事件循环的运行时上安装 `fetch`、`Headers`、`Request`、`Response`、Streams、`AbortController`、`URL` 和 `performance`，供基于 fetch 的 SDK 使用。fetch 能访问哪些网络由宿主的 `http.Client` 和放行钩子决定：不提供客户端就没有网络，不提供钩子则客户端能访问的地址都放行，所以不受信任的脚本应当给主机列表。响应体是流式的：Go 最多比 JavaScript 已取走的多读一块，每个字节都计入运行时的内存上限。取消和中止会传到 Go 的请求上。详见[指南](docs/guide.zh_CN.md#web-api)。

### Node.js 文件系统

`node` 包给运行时提供 `node:fs`、`node:fs/promises` 和 `node:buffer`，供读写沙箱文件的程序使用。每个路径都通过 `os.Root`（Linux 上还用带 `RESOLVE_BENEATH` 的 `openat2`）在一个宿主目录内解析，`..` 和链接都出不去。除非宿主允许写入，文件系统是只读的，放行钩子会看到每次访问，程序读到的内容计入它的内存上限。错误带有 Node 的 code 和消息，测试逐个用例与 Node.js 24 比较。详见[指南](docs/guide.zh_CN.md#nodejs-模块)。

### 超时和错误

任意 goroutine 都可以中断正在运行的插件，死循环也能停下。JavaScript 异常、语法错误、中断和宿主函数里的 panic 各自以不同的 Go 错误类型返回，抛出的 `Error` 能取到 V8 格式的调用栈。宿主函数 panic 之后，运行时还能继续使用。

### 内存上限

`Options.MemoryLimit` 限制一次请求的 JavaScript 最多能分配多少内存。超过上限的插件会带着 JavaScript 调用栈停下，脚本捕获不到这个错误。`Stats` 报告运行时的分配量和其他计数。

## 快速上手

```sh
go get github.com/MoeForge/moejs
```

需要 Go 1.25 或更高版本。moejs 唯一的依赖是 [moego](https://github.com/MoeForge/moego)，用于 Base64，以及 `Unmarshal`、`ToGoInto`、`FromGo` 中经过 `encoding/json` 的转换：在 amd64 和 arm64 上用 SIMD，在其他架构上或加 `-tags purego` 时是纯 Go。测试用到 testify。v0.1.0-alpha.10 及更早版本的模块路径是 `github.com/Calcium-Ion/moejs`，
之后的版本是 `github.com/MoeForge/moejs`，从旧版本升级时改一次导入路径即可。

```go
package main

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/MoeForge/moejs"
)

const source = `
export function buildRequest(task) {
  return {
    method: "POST",
    url: "https://api.example.com/v1/tasks",
    headers: { authorization: "Bearer " + utils.env("API_KEY") },
    body: { prompt: task.prompt.trim(), n: task.n ?? 1 },
  };
}
export function spin() { for (;;) {} }
`

// Request is what buildRequest returns.
type Request struct {
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Body    struct {
		Prompt string `json:"prompt"`
		N      int    `json:"n"`
	} `json:"body"`
}

// Plugin is a compiled plugin and a pool of runtimes that have loaded it.
type Plugin struct {
	mod  *moejs.Module
	idle chan *moejs.Runtime
}

func NewPlugin(name, source string, size int) (*Plugin, error) {
	// Compile once. Every runtime in the pool loads the same Module.
	mod, err := moejs.Compile(name, source)
	if err != nil {
		return nil, err
	}
	return &Plugin{mod: mod, idle: make(chan *moejs.Runtime, size)}, nil
}

// Call runs hook with body, a JSON text such as a request body, on a runtime
// from the pool and decodes the result into out. Any number of goroutines can
// call it at once.
func (p *Plugin) Call(ctx context.Context, hook moejs.Hook, body string, out any) error {
	rt, err := p.get()
	if err != nil {
		return err
	}
	defer p.put(rt)

	// Interrupt stops the hook when ctx ends. Any goroutine can call it.
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		rt.Interrupt(context.Cause(ctx))
		close(interrupted)
	})
	defer func() {
		if !stop() {
			<-interrupted // Interrupt must return before rt goes back to the pool.
		}
	}()

	// ParseJSONString parses the text without copying it: strings in the
	// arguments share body's memory.
	arg, err := rt.ParseJSONString(body)
	if err != nil {
		return err
	}
	res, err := rt.Call(hook, arg)
	if err != nil {
		return err
	}
	// Unmarshal writes the result straight into out, with no JSON text in between.
	return rt.Unmarshal(res, out)
}

// get takes an idle runtime or makes a new one: host functions first, then the module.
func (p *Plugin) get() (*moejs.Runtime, error) {
	select {
	case rt := <-p.idle:
		return rt, nil
	default:
	}
	rt := moejs.NewRuntime(moejs.Options{})
	if err := rt.SetGlobal("utils", map[string]any{"env": moejs.NativeFunc(env)}); err != nil {
		return nil, err
	}
	if err := rt.Load(p.mod); err != nil {
		return nil, err
	}
	return rt, nil
}

// put resets the runtime and returns it to the pool.
func (p *Plugin) put(rt *moejs.Runtime) {
	rt.ClearInterrupt()
	rt.ReleaseCallData() // The idle runtime lets go of this call's arguments.
	select {
	case p.idle <- rt:
	default: // The pool is full.
	}
}

var secrets = map[string]string{"API_KEY": "test-key"}

// env is the host function behind utils.env.
func env(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	name, err := r.ToString(moejs.Arg(args, 0))
	if err != nil {
		return moejs.Undefined(), err
	}
	v, ok := secrets[name.GoString()]
	if !ok {
		// A Go error becomes a JavaScript Error with this message.
		return moejs.Undefined(), fmt.Errorf("%s is not set", name.GoString())
	}
	return moejs.String(v), nil
}

func main() {
	p, err := NewPlugin("plugin.js", source, runtime.GOMAXPROCS(0))
	if err != nil {
		panic(err)
	}
	// Look hooks up once and reuse them on every call.
	build, err := p.mod.Hook("buildRequest")
	if err != nil {
		panic(err)
	}
	spin, err := p.mod.Hook("spin")
	if err != nil {
		panic(err)
	}

	// Concurrent calls each get their own runtime.
	reqs := make([]Request, 3)
	var wg sync.WaitGroup
	for i := range reqs {
		wg.Go(func() {
			body := fmt.Sprintf(`{"prompt": " cat %d ", "n": %d}`, i, i+1)
			if err := p.Call(context.Background(), build, body, &reqs[i]); err != nil {
				panic(err)
			}
		})
	}
	wg.Wait()
	for _, req := range reqs {
		fmt.Println(req.Method, req.URL, req.Headers["authorization"], req.Body.Prompt, req.Body.N)
	}
	// POST https://api.example.com/v1/tasks Bearer test-key cat 0 1
	// POST https://api.example.com/v1/tasks Bearer test-key cat 1 2
	// POST https://api.example.com/v1/tasks Bearer test-key cat 2 3

	// A JavaScript throw comes back as *moejs.Exception.
	err = p.Call(context.Background(), build, "{}", &Request{})
	var exc *moejs.Exception
	fmt.Println(errors.As(err, &exc), exc.Name(), exc.Message())
	// true TypeError Cannot read properties of undefined (reading 'trim')

	// A hook still running when ctx ends stops with *moejs.InterruptedError.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = p.Call(ctx, spin, "null", nil)
	var interrupted *moejs.InterruptedError
	fmt.Println(errors.As(err, &interrupted), interrupted.Value)
	// true context deadline exceeded
}
```

`Call` 直接接收 JSON 文本，因为请求带来的参数通常就是这样。`ParseJSONString` 把文本交给插件时不拷贝，也就是上面图里"直接读调用方的字符串"那一行。HTTP 处理函数可以把请求体读进 `strings.Builder`，知道 `r.ContentLength` 时先按它预留空间，再传 `b.String()`，这个字符串和 builder 共用同一块内存。`ParseJSON` 直接读取 `[]byte`，只复制需要保留的字符串数据，返回后调用方就能复用缓冲区。`FromGo` 接收 Go 的 map、切片和结构体。

服务端照 `Plugin` 这样调用插件，每个请求的开销最小。从池里取一个运行时只是一次 channel 接收，新建运行时并加载最大的插件约需 71 µs。
运行时池、模块图、TypeScript、值的转换、Promise、错误和事件循环的细节见[使用指南](docs/guide.zh_CN.md)，每个函数的说明见[包文档](https://pkg.go.dev/github.com/MoeForge/moejs)。

moejs 仓库里有一份按插件负载录制的 `default.pgo`。Go 只自动使用 main 包目录下的 profile，所以构建时要手动传入：

```sh
go build -pgo="$(go list -m -f '{{.Dir}}' github.com/MoeForge/moejs)/default.pgo" .
```

## JavaScript 支持

moejs 运行 ES 模块和经典脚本，包括非严格模式和 Annex B 的网页兼容行为。语言特性有类的字段、私有成员和静态块，
解构、可选链、生成器、async 函数和异步迭代。标准库有 `Proxy`、`Reflect`、`BigInt`、类型化数组、可调整大小的
`ArrayBuffer`、`WeakRef`、`structuredClone`、`TextEncoder`/`TextDecoder`，以及 `Set` 的新方法、`Promise.try`、
`Float16Array`、`Array.fromAsync`、`Math.sumPrecise`、`Error.isError` 这些新近加入标准的 API。正则表达式支持所有标志和
Unicode 17 属性，`Date` 的时区数据来自 Go。

[test262](https://github.com/tc39/test262) 上 80,971 个测试通过，0 个失败。另外 14,268 个测试用到 moejs 没有实现的特性，
测试时跳过。按目录统计的结果见 [bench/test262/RESULTS.md](bench/test262/RESULTS.md)。

未实现的特性有：导入属性和 JSON 模块、`using` 声明和 `DisposableStack`、装饰器、迭代器辅助方法、`Intl.Collator`、
`Intl.RelativeTimeFormat`、`Intl.ListFormat`、`Intl.DisplayNames`、`Intl.DurationFormat`、`Temporal`、
`ShadowRealm`、`FinalizationRegistry` 和 `JSON.rawJSON`。单独的 `Runtime` 没有定时器，`eventloop` 包会安装它们。
完整列表、已知的错误结果和各项限制见 [TODO.md](TODO.md)。

## 状态

moejs 目前是 alpha 版本，API 在版本之间可能会变。

## 测试

```sh
# 测试输入需要单独下载：new-api 的插件、固定版本的 test262 和固定版本的 TypeScript 源码（pi-mono、TypeScript、TypeBox）。
# 没下载时，依赖它们的测试会跳过。
bench/testdata/plugins/fetch.sh
bench/test262/fetch.sh
bench/tscorpus/fetch.sh

# 引擎的单元测试、审计测试和模糊测试语料。
go test ./...

# 和 Sobek、esbuild 的差分测试、表达式语料、基准测试和 test262。
# bench/ 是单独的 Go module，Sobek 和 cgo 引擎只出现在它的依赖里。V8 和 QuickJS 基线需要 cgo。
cd bench && go test -timeout 30m ./...
```

## 致谢

moejs 的设计参考了下面这些项目，代码是独立编写的，[THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES) 列出的部分除外：Intl 的日期、时区和数字格式化移植自
[ICU](https://icu.unicode.org/)，`Date.parse` 的解析器、调用栈的格式和 "is not a function" 报错里的被调用者文本移植自 V8。
Intl 的区域数据来自 [Unicode CLDR](https://cldr.unicode.org/)。

- [goja](https://github.com/dop251/goja) 和 [Sobek](https://github.com/grafana/sobek)：Go 互操作的约定和
  `Export` 规则。Sobek 也是差分测试的参照。
- [QuickJS](https://bellard.org/quickjs/)：16 字节的值布局、atom、形状转移和紧凑的内建表。
- [V8](https://v8.dev/)：hidden class、内联缓存、原型有效性检查（简化成一个计数器）、Ignition 寄存器解释器、
  `Date.parse` 和 `Error.prototype.stack` 的格式。
- [Lua 5.x](https://www.lua.org/)：定宽寄存器指令编码。
- [JavaScriptCore](https://webkit.org/) 和 [SpiderMonkey](https://spidermonkey.dev/)：NaN-boxing。
- [TypeScript](https://github.com/microsoft/TypeScript)：`CompileTS` 遵循的语法和消歧规则。
- [esbuild](https://github.com/evanw/esbuild)：用 Go 写快速 JavaScript 解析器的做法。
- [Hardened JavaScript / SES](https://github.com/endojs/endo/tree/master/packages/ses)：共享冻结内建对象所用的
  `lockdown()` 模型。
- [modernc.org/quickjs](https://pkg.go.dev/modernc.org/quickjs)：基准测试里纯 Go 的 QuickJS 对照。
- [quickjs-go](https://github.com/buke/quickjs-go) 和 [v8go](https://github.com/rogchap/v8go)：基准测试里的 cgo 对照。
- [test262](https://github.com/tc39/test262)：一致性测试集。
- [new-api](https://github.com/QuantumNous/new-api)：插件宿主，它的 `pkg/jsplugin` 决定了 moejs 要支持哪些 API。

## 许可证

moejs 采用 [Apache License 2.0](LICENSE) 许可。其中的 Unicode CLDR 和 Unicode 字符数据库数据，
以及从 ICU 和 V8 移植的代码，各自适用其许可证。[THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES)
列出了它们和许可证全文。嵌入 moejs 的程序也需要附带这些声明。

基准测试用到的 new-api 任务插件采用 AGPL-3.0 许可，需要用
[`bench/testdata/plugins/fetch.sh`](bench/testdata/plugins/README.md) 单独下载。
