# moejs 性能

moejs 在其目标负载上与 Sobek、QuickJS、V8 的对比，以及如何复现这些数字。

[English](performance.md)

## 测试环境

除非某一节另有说明，以下数字均为 2026-10-01 测得的 5 次运行中位数：13th Gen Intel Core i5-13500H
（6 个性能核 + 6 个能效核，超线程到 16 个逻辑 CPU），Linux，go1.26.6 linux/amd64。
串行各行固定在 8 线程上（`taskset -c 0-7 GOMAXPROCS=8`）。测量时机器上还有别的负载，
10% 以内的差异按噪声看。
对比基线为 Sobek `v0.0.0-20260708062710`（纯 Go）、modernc.org/quickjs `v0.25.0`（翻译成纯 Go 的 QuickJS，2026-10-08 在同一台机器上测得）、quickjs-go `v0.7.7`（QuickJS，cgo）与 v8go `v0.9.0`（V8，cgo）。

负载是 new-api 的 10 个任务插件（6,358 行）与在 Sobek 上录制的 269 个钩子调用，其中 47 个会抛错。
所有测量都在 Go 调用方进行，包含参数与结果的转换。cgo 引擎以 JSON 文本传入传出，宿主用它们时也要付这部分成本。每次迭代都校验结果。

## 钩子调用

全部 269 个用例循环，单 goroutine，每次调用的均值：

| 引擎 | 耗时 | 分配字节 | 分配次数 |
|---|--:|--:|--:|
| **moejs** | **6.86 µs** | 4.7 KB | 30 |
| Sobek | 14.32 µs | 11.1 KB | 163 |
| modernc-quickjs | 35.16 µs | 5.4 KB | 100 |
| v8go | 56.64 µs ¹ | 5.3 KB | 104 |
| quickjs-go | 104.50 µs | 7.6 KB | 118 |

¹ v8go 的耗时在这台机器上波动很大，只能看量级。

moejs 的 30 次分配中有几次属于基准适配器本身：把参数和结果装箱成测试框架的接口类型。
`Runtime.Call` 本身不分配，其余分配来自插件创建的对象和值的转换。

## 宿主路径

`BenchmarkHostFlow`：同样的 269 个调用，加上 new-api 宿主在调用前后做的全部工作，每次调用的均值。
使用 Sobek 的 API 时，宿主要深拷贝每个参数（Sobek 以活引用包装 Go map），结果要经 `Export`、`json.Marshal`、
`json.Unmarshal` 解码到结构体。使用 moejs 时，宿主直接传入 map，再对 `AppendJSON` 的字节做 Unmarshal。
第二行从每个参数的 JSON 字节开始，对应宿主保存的任务数据（Sobek 用 `json.Unmarshal` + `ToValue`，moejs 用 `ParseJSON`）：

| 参数 | moejs | Sobek |
|---|--:|--:|
| Go 值 | 12.92 µs / 5.1 KB / 37 次分配 | 22.80 µs / 13.8 KB / 206 |
| JSON 字节 | 17.45 µs / 8.4 KB / 79 | 36.30 µs / 15.0 KB / 252 |

一次 10 KiB、JSON 形态的宿主往返（`identity(v) { return v }`，不读取任何属性），
moejs 为 177 ns / 6 次分配，Sobek 为 308 ns / 10 次分配，尽管 Sobek 的活代理 `ToValue`
在 JavaScript 读取字段之前不付任何代价。

## 运行时

新建运行时并注入 new-api 的宿主全局，再在其中求值插件模块。内存是每个存活运行时保留的 Go 堆：

| | moejs | Sobek | modernc-quickjs | quickjs-go | v8go |
|---|--:|--:|--:|--:|--:|
| 新建运行时 | 1.39 µs / 27 次分配 | 2.20 µs / 47 | 179.8 µs / 87 | 381.7 µs / 135 | 1152.7 µs ¹ / 54 |
| + 最大插件（alibaba） | 71.0 µs / 479 | 321.8 µs / 4,499 | 4,326 µs ² | 3,230 µs ² | 2,493 µs ¹ ² |
| + 最小插件（sora） | 7.0 µs / 81 | 37.6 µs / 672 | 1,124 µs ² | 1,070 µs ² | 1,349 µs ¹ ² |
| 保留内存，alibaba，512 个运行时 | 80.5 KiB | 263.6 KiB | 226.8 KiB ⁴ | 347.9 KiB ³ | 1,544 KiB ³ |
| 保留内存，sora，64 个运行时 | 11.8 KiB | 49.2 KiB | | | |

¹ v8go，见上方说明。² 含脚本编译，几个 QuickJS 引擎和 V8 按上下文编译。
³ 引擎自身的堆（QuickJS `malloc_size`、V8 已用堆大小）。⁴ 每个运行时让常驻内存增长了多少：modernc.org/quickjs 在 Go 堆之外分配内存，
也不统计正在用的字节。这个数字还受进程之前释放过的内存影响，所以较小的插件（在别的运行时关闭之后才测）没有列出。

编译最大的插件 moejs 需 2.2 ms、Sobek 需 2.6 ms，每个进程只需一次。使用 `Options{MutableIntrinsics: true}`
时，新建运行时需 35.9 µs，存活的 alibaba 运行时保留 229.4 KiB。

## 微基准

moejs 对比 Sobek，每次操作 100 次内循环：

| 用例 | moejs | Sobek | 加速比 | 分配次数（moejs / Sobek） |
|---|--:|--:|--:|--:|
| 属性读取，单态 | 6.4 µs | 18.9 µs | 2.9x | 9 / 96 |
| 属性读取，多态 | 6.6 µs | 13.3 µs | 2.0x | 8 / 11 |
| 函数调用 | 6.4 µs | 12.0 µs | 1.9x | 9 / 89 |
| 闭包 | 17.6 µs | 58.9 µs | 3.3x | 211 / 1,094 |
| 数组 push + for-of | 7.3 µs | 64.7 µs | 8.9x | 15 / 719 |
| 字符串拼接 | 20.7 µs | 34.5 µs | 1.7x | 399 / 712 |
| 字符串方法 | 181 µs | 791 µs | 4.4x | 909 / 11,811 |
| `JSON.parse` | 7.3 ms | 43.3 ms | 5.9x | 66k / 807k |
| `JSON.stringify` | 4.7 ms | 14.5 ms | 3.1x | 1,415 / 237k |
| `Object.keys` + `Object.assign` | 268 µs | 777 µs | 2.9x | 609 / 17,302 |
| RegExp test + replace | 193 µs | 552 µs | 2.9x | 2,210 / 9,503 |
| `new Error` + throw + catch | 30.2 µs | 72.8 µs | 2.4x | 300 / 1,393 |

## 插件场景


默认 moejs no-copy 的 8 MiB image、8 worker 单元出现波动，因此取全部 11 次结果的中位数（三次原始测量、五次自动重试和一次完整的三次复测），保留较慢的结果。其他吞吐量单元仍取三次测量的中位数。测量协议、二进制、预热、时长和 canary 限值均未改变。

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

本次 V8 和 plugin 完整测量会话的实际时间为 **2026-11-29 22:03 – 2026-11-30 00:03 (UTC+08:00)**。图标注会话开始日期 2026-11-29；所有行来自该连续会话。

![moejs 插件基准：默认解释器与可选 JIT](assets/plugin-bench.zh.png)

所有行在始于 2026-11-29 的同一测量会话中重测，包括默认解释器、可选 JIT 和其他引擎。图中吞吐为 8 并发，内存为 32 并发；CPU、Go 版本和预热方法沿用之前的插件图。表中给出全部配置。

- 机器是 Intel Xeon E5-2699A v4（Broadwell，2.4 GHz）上的 KVM 虚拟机，48 个 vCPU，每核单线程，16 MiB L3，测试进程绑定在其中 8 个 vCPU 上（taskset 0-7，GOMAXPROCS=8），Debian 13，Go 1.26.6，gcc 14.2。
- 每个 worker 一个运行时。一次调用把 JSON 字节交给引擎解析，调用插件，再把结果序列化成宿主自己的字节。每次预热 2 秒，小请求和 agent 请求测 6 秒，大请求测 8 秒，各次运行串行进行，引擎顺序每格轮换，吞吐每格取 3 轮中位数，上述波动的 image 单元取全部 11 次。
- 每次运行都记录绑定的 8 个 vCPU 上其他进程占用的 CPU 时间，平均超过四分之一个核就重跑。每次计时前都要通过 CPU 短探针；图片吞吐和内存测量还必须通过内存短探针，筛查宿主机上其他虚拟机的负载。比同一格另外两轮都慢 5% 以上的运行会重跑。
- 小请求是 new-api 10 个任务插件的 269 次真实调用。agent 请求是 8 个不同的编码会话，每个 10 万 token（o200k_base）：系统提示词、12 个工具定义、一条用户任务，以及 67 到 102 次工具调用的结果（Go 源码、grep 和测试输出）。agent 插件为本测试编写，接口和 new-api 任务插件的 buildSubmitRequest 一样：逐条转换消息，改模型名，给系统提示词加前缀，删掉上游不支持的参数和 JSON Schema 字段，返回 url、headers 和 body。大请求每次 25 MB 进、17 MB 出。
- 内存是所有 worker 停在最后一次调用写完输出时，Go 堆 GC 后的存活字节、glibc malloc 正在用的字节和映射的 JIT 机器码页，取 5 次快照中的最大值，包括 32 个运行时本身，不含等待回收的部分。
- quickjs-go v0.7.7 默认开启 goroutine 检查，每次 API 调用都要读一次 goroutine 栈，图里两种配置都测了。两种配置都用 JSON.stringify 输出，因为 Value.JSONStringify 会泄漏。Sobek 为 2026-07-08 版。
- modernc.org/quickjs v0.25.0 是用 modernc 工具链把 QuickJS 翻译成的纯 Go 代码，不需要 cgo。它没有 JSON 接口，参数以文本传入，在引擎里用 JSON.parse 解析、JSON.stringify 输出。它用自己的分配器，统计不到正在用的字节，所以没有内存数字。
- C 宿主用 gcc 14.2 编译，QuickJS 2026-06-04 用 -O2，quickjs-ng 0.15.1（quickjs-go 自带的那份）用 -O3。
- ParseJSONString 直接读调用方的字符串，这次调用的值还在用时，调用方不能改动这些字节。
- JIT 行使用 `-tags moejs_jit`（默认开启 JIT），默认阈值 1000，启用 tier D；输入拷贝方式与对应默认行相同。每个完整轮次持有同一计时锁。内存预热 2 秒、测量 3 秒，取该轮 5 次快照最大值。

8 并发时，JIT 让小调用的吞吐提高 10.5%（不拷贝输入）和 11.4%（拷贝输入），但让大型 agent 请求的吞吐分别降低 5.4% 和 5.1%。agent 负载频繁回退到 Go，处理动态属性写入、迭代和 builtin，这些开销超过了机器码节省的时间。


每秒请求数，3 轮中位数（上述波动的 image 单元取全部 11 次）：

| 场景 | 并发 | moejs (no copy) | moejs | moejs + JIT (no copy) | moejs + JIT | Sobek | QuickJS pure Go (modernc) | quickjs-go (default) | quickjs-go (check off) | QuickJS (C) | quickjs-ng (C) |
|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|
| 小请求 | 1 | 32,718 | 31,965 | 37,837 | 36,852 | 4,259 | 8,876 | 5,315 | 12,007 | 27,930 | 13,542 |
| 小请求 | 8 | 209,123 | 195,739 | 231,033 | 218,101 | 20,854 | 41,433 | 4,616 | 84,826 | 222,136 | 108,431 |
| 小请求 | 32 | 208,431 | 198,700 | 227,090 | 214,912 | 21,687 | 39,155 | 4,747 | 83,307 | 220,279 | 108,241 |
| 10 万 token agent 请求 | 1 | 969 | 896 | 917 | 849 | 85 | 93 | 133 | 135 | 256 | 186 |
| 10 万 token agent 请求 | 8 | 5,969 | 4,651 | 5,649 | 4,413 | 504 | 375 | 930 | 968 | 2,040 | 1,472 |
| 10 万 token agent 请求 | 32 | 6,438 | 5,268 | 6,075 | 4,964 | 494 | 344 | 889 | 947 | 2,008 | 1,459 |
| 单张 8 MiB 图 | 1 | 89.5 | 60.4 | 87.4 | 60.6 | 2.1 | 2.6 | 4.9 | 4.9 | 8.6 | 9.5 |
| 单张 8 MiB 图 | 8 | 566 | 275 | 574 | 275 | 16.0 | 13.0 | 35.9 | 35.7 | 67.2 | 71.2 |
| 单张 8 MiB 图 | 32 | 679 | 298 | 680 | 293 | 15.9 | 13.9 | 36.4 | 36.1 | 66.7 | 69.3 |
| 8 张 1 MiB 图 | 1 | 88.7 | 60.1 | 86.7 | 60.5 | 2.2 | 2.5 | 4.9 | 4.9 | 8.6 | 8.6 |
| 8 张 1 MiB 图 | 8 | 593 | 270 | 592 | 272 | 16.1 | 12.7 | 36.1 | 35.9 | 66.9 | 64.6 |
| 8 张 1 MiB 图 | 32 | 667 | 295 | 671 | 290 | 16.6 | 13.1 | 35.7 | 35.9 | 66.6 | 69.7 |

32 并发时占用的内存，MiB；包含 JIT 机器码，modernc 无此统计：

| 场景 | moejs (no copy) | moejs | moejs + JIT (no copy) | moejs + JIT | Sobek | QuickJS pure Go (modernc) | quickjs-go (default) | quickjs-go (check off) | QuickJS (C) | quickjs-ng (C) |
|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|--:|
| 单张 8 MiB 图 | 379 | 1,147 | 379 | 891 | 1,100 | — | 1,109 | 1,109 | 1,138 | 1,140 |
| 8 张 1 MiB 图 | 361 | 1,129 | 361 | 874 | 1,104 | — | 1,109 | 1,109 | 1,138 | 1,141 |

## 通用 JavaScript：V8 benchmark suite v7

![V8 benchmark suite v7：默认解释器与可选 JIT](assets/v8-bench.zh.png)

所有引擎在始于 2026-11-29 的同一会话中重测。使用 suite 自带的 `run.js` 得分；Xeon E5-2699A v4 KVM，48 个 vCPU，每核单线程，16 MiB L3，Go 1.27.2。每次只运行一个引擎，绑定 CPU 10，`GOMAXPROCS=1`，完整轮次持有计时锁。轮换引擎顺序，3 轮取总分居中的一轮，并保留该轮全部 8 个程序的得分。

Go runner 使用 `CGO_ENABLED=0`、`-trimpath`；moejs 使用 `-tags purego`，JIT 行再加 `moejs_jit`，启动时设置 `MOEJS_JIT=1`。baseline 使用 `MOEJS_JIT_OPT=0`，tier D 使用 `1`，阈值均为默认值 1000。其他引擎保持默认解释器配置。

| Engine | 版本 | 得分 |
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

每列均来自该引擎总分居中的一轮，总分是 8 项得分的几何平均：

| 程序 | moejs | moejs + JIT (baseline) | moejs + JIT (tier D) | go-quickjs | modernc | goant | goja | Sobek | QuickJS (C) |
|---|--:|--:|--:|--:|--:|--:|--:|--:|--:|
| Richards | 930 | 2,118 | 2,496 | 584 | 200 | 140 | 143 | 144 | 774 |
| DeltaBlue | 901 | 1,428 | 1,818 | 597 | 218 | 148 | 165 | 168 | 703 |
| Crypto | 1,020 | 2,321 | 6,571 | 934 | 200 | 143 | 71.1 | 70.8 | 884 |
| RayTrace | 1,376 | 2,697 | 2,877 | 1,070 | 409 | 183 | 154 | 153 | 1,246 |
| EarleyBoyer | 2,049 | 3,310 | 3,298 | 1,283 | 545 | 294 | 259 | 254 | 1,667 |
| RegExp | 1,179 | 1,214 | 1,205 | 975 | 141 | 182 | 154 | 155 | 317 |
| Splay | 2,768 | 3,368 | 3,072 | 1,768 | 1,028 | 843 | 590 | 472 | 2,665 |
| NavierStokes | 2,372 | 5,696 | 15,768 | 1,843 | 495 | 275 | 127 | 126 | 1,945 |
| **总分** | **1,442** | **2,486** | **3,367** | **1,045** | **330** | **226** | **172** | **167** | **1,064** |

默认解释器得分是 QuickJS (C) 的 1.36 倍。JIT 是单独的可选配置。原始三轮结果在 `docs/assets/v8-bench-runs.jsonl`，绘图输入在 `docs/assets/v8-bench.json`。`bench/scripts/v8_chart.py --table` 输出本表并校验总分。

## Intl

![moejs 的 Intl 对比 Node.js](assets/intl-bench.zh.png)

对比 Node.js 24.22（V8，ICU 78.3），2026-10-25 测量，Go 1.26.6，Intel Xeon E5-2667 v4（KVM 虚拟机，14 个 vCPU），绑定其中 8 个 vCPU。两个引擎跑 `bench/testdata` 里的同一批模块，TZ=UTC，en-US 区域：moejs 用 BenchmarkIntlFormat 和 BenchmarkIntlSegmenter，Node.js 用 `bench/scripts/intl_format_node.mjs` 和 `intl_node.mjs`。每个数字是 7 轮的中位数。每轮轮流跑 moejs 和 Node.js，先后顺序每轮交替，前后各跑一次金丝雀基准，排除宿主机上其他虚拟机的负载。

moejs 格式化的速度是 Node.js 的 1.2 到 3.3 倍，创建格式化器是 4 到 15 倍。Intl.Segmenter 按每段算是 Node.js 的：字素 0.85x，词 1.2x，句 0.96x。

每次调用的耗时，7 轮中位数。速度是 Node.js 的耗时除以 moejs 的耗时：

| 场景 | moejs | Node.js | 速度 |
|---|--:|--:|--:|
| NumberFormat ja-JP 日元，format | 398 ns | 554 ns | 1.4x |
| NumberFormat ja-JP 日元，formatToParts | 1.36 µs | 2.36 µs | 1.7x |
| NumberFormat de-DE 小数，format | 381 ns | 552 ns | 1.4x |
| DateTimeFormat Asia/Tokyo，format | 393 ns | 1.25 µs | 3.2x |
| DateTimeFormat Asia/Tokyo，formatToParts | 1.78 µs | 3.09 µs | 1.7x |
| `(n).toLocaleString()` | 386 ns | 464 ns | 1.2x |
| `date.toLocaleString()` | 462 ns | 1.54 µs | 3.3x |
| `new Intl.NumberFormat` | 4.86 µs | 20.0 µs | 4.1x |
| `new Intl.DateTimeFormat` | 5.66 µs | 86.4 µs | 15x |
| `new Intl.Segmenter` | 1.18 µs | 13.0 µs | 11x |
| Segmenter，每个字素 | 135 ns | 114 ns | 0.85x |
| Segmenter，每个词 | 187 ns | 219 ns | 1.2x |
| Segmenter，每个句子 | 324 ns | 310 ns | 0.96x |
| 新进程里第一次 `toLocaleString` | 224 µs | 17.3 ms | 77x |

`bench/scripts/intl_webapi_bench.sh` 编译基准并测新的几轮，`uv run --with matplotlib bench/scripts/intl_webapi_chart.py` 从 `docs/assets/intl-webapi-bench.jsonl` 重画这张图和下面的 Web API 图（`--table` 打印数字）。

## Web API

![moejs 的 Web API 对比 Node.js](assets/webapi-bench.zh.png)

在 moejs 和 Node.js 24 里跑同一个 fetch 脚本，服务端在本机回环地址上，用 `bench/cmd/webapibench` 和 Intl 在同样的几轮里测量，时间是 2026-10-25。小请求和流式读响应体是 moejs 更快，SSE 是 moejs 更慢的一行。

## node:fs

![moejs 的 node:fs 对比 Node.js](assets/nodefs-bench.zh.png)

moejs（`node` 包）和 Node.js 24.22 在同一棵文件树上跑同一个脚本 `bench/cmd/nodefsbench/fs-bench.mjs`，2026-10-25 和 Intl 的几轮一样测量，每个数字是 7 轮的中位数。moejs 在默认的沙箱里跑，每个路径都经 `openat2`（或 `os.Root`）限制在树根之内，文件系统只读。promise 形式、按文本读 1 MiB、递归列目录和 glob 是 moejs 更快，普通的 `readdir` 持平，`statSync`、小文件的 `readFileSync` 和 base64 是 moejs 更慢。

`OUT=docs/assets/nodefs-bench.jsonl sh bench/scripts/intl_webapi_bench.sh -sections nodefs` 测新的几轮，`uv run --with matplotlib bench/scripts/intl_webapi_chart.py` 从 `docs/assets/nodefs-bench.jsonl` 和另外两张图一起重画这张图（`--table` 打印数字）。

## 另一台机器

下面是 hanxi 为 [#1](https://github.com/MoeForge/moejs/pull/1)（把 modernc.org/quickjs 加进基准测试）测的数字：Intel Xeon E5-2650 v3（2 × 10 核，超线程到 40 个逻辑 CPU），
Linux，go1.26.0 linux/amd64，2026-10-08 测得的 3 次运行中位数。quickjs-go 用的是默认配置，没有测 V8。

| | moejs | Sobek | modernc-quickjs | quickjs-go |
|---|--:|--:|--:|--:|
| 一次插件调用 | 21.4 µs / 4.8 KB / 29 | 45.8 µs / 11.3 KB / 163 | 111.6 µs / 5.4 KB / 100 | 316 µs / 7.8 KB / 118 |
| 新建运行时 | 4.27 µs | 6.17 µs | 556 µs | 1,126 µs |
| + 最大插件（alibaba） | 247 µs | 931 µs | 10,666 µs | 7,530 µs |
| + 最小插件（sora） | 22.2 µs | 111 µs | 2,944 µs | 2,694 µs |
| 保留内存，alibaba，512 个运行时 | 75.7 KiB | 264.2 KiB | 456 KiB ¹ | 347.9 KiB ² |

¹ 常驻内存的增长。² 引擎自身的堆。

## 复现

基准测试位于 `bench/`，运行的是 new-api 的插件，由 `bench/testdata/plugins/fetch.sh` 按固定提交下载：

```sh
bench/testdata/plugins/fetch.sh
cd bench
go test -run xxx -bench 'Benchmark(HookSuite|HostFlow|NewRuntime|Instantiate|Compile|Micro)$' -benchmem -count 5 .
go test -run TestFootprint -v .
```

`bench/scripts/run_all.sh` 运行全部测量，包括并发吞吐与分阶段基准。

插件场景由 `bench/cmd/pluginbench` 运行。`bench/scenarios/gen.py` 把输入生成到 `bench/testdata/scenarios`（不纳入 git），并用 `bench/scenarios/SHA256SUMS` 校验，这些哈希就是上面数据测量时所用文件的哈希。输入都不作为数据保存：小请求来自 `bench/testdata/fixtures` 里的调用，图片是固定种子生成的随机字节，agent 会话里的工具结果取自 Go 1.26.6 源码树，gen.py 通过 `GOTOOLCHAIN=go1.26.6 go env GOROOT` 找到它。运行前需要先下载插件，并装有 Python 3.9 或更高版本：

```sh
python3 bench/scenarios/gen.py
cd bench
go run ./cmd/pluginbench -engine moejs -scenario agent100k -workers 8
```

`bench/scripts/plugin_ab.sh <base> <head>` 先确认两边结果相同，再用两个 git 版本或两份检出的 moejs 跑这些场景。C 版 QuickJS 和 quickjs-ng 两列来自一个不在仓库里的 C 宿主程序。

11 月 29 日的图使用 `bench/scripts/readme_bench.py`，轮换顺序运行现有 suite 和 plugin runner。
V8 runner 使用 Go 1.27.2、`CGO_ENABLED=0`、`-trimpath`，moejs 加 `-tags purego`，
JIT runner 再加 `moejs_jit`。Plugin runner 使用 Go 1.26.6、`CGO_ENABLED=1`（供 quickjs-go 使用）、
`-trimpath`、`-ldflags=-funcalign=64`，只有 JIT runner 加 `-tags moejs_jit`。
Plugin 计时沿用 CPU 0–7、`GOMAXPROCS=8` 和 1/8/32 并发；固定 CPU 与内存 canary 的
最低吞吐分别为 211,000 和 440 请求/秒。V8 使用 CPU 10、`GOMAXPROCS=1`。
每个完整轮次持有同一个锁，编译和正确性检查在计时轮次之外使用 CPU 0–9、11–19 和 24–47。Runner 接收 binary、suite、scenario、
C host 和固定内存 canary 的路径，参数见 `--help`。
原始插件测量和输出校验和分别在 `docs/assets/plugin-bench.jsonl` 和
`docs/assets/plugin-bench-checks.jsonl`。C host 和校准过的参考 binary 与此前插件图一样，来自 repository 外。

用现有 chart scripts 绘制两种语言的图：

```sh
uv run --no-project --with matplotlib==3.11.2 bench/scripts/v8_chart.py
uv run --no-project --with matplotlib==3.11.2 bench/scripts/plugin_chart.py docs/assets/plugin-bench.jsonl
```

## PGO

`default.pgo` 以整套钩子负载录制（在 `bench/` 中运行 `go run -trimpath ./cmd/pgo` 重新生成）。Go 只会自动使用 main 包目录下的
`default.pgo`，因此嵌入方需要传入 `-pgo=<moejs 路径>/default.pgo`，或把该文件复制到自己的 main 包目录。

## JIT（可选）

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

V8 suite v7，测量会话始于 2026-11-29：单核，3 轮，保留每个配置总分居中的那轮。
默认解释器得分 **1,442**，baseline JIT **2,486（1.72×）**，
baseline JIT + tier D **3,367（2.33×）**。Splay 得分随 GC 阶段变化。
这些结果不代表短插件调用的收益；插件基准单独测量了这些负载。

8 并发时，JIT 让小调用的吞吐提高 10.5%（不拷贝输入）和 11.4%（拷贝输入），但让大型 agent 请求的吞吐分别降低 5.4% 和 5.1%。agent 负载频繁回退到 Go，处理动态属性写入、迭代和 builtin，这些开销超过了机器码节省的时间。
可运行的示例见 [guide](guide.zh_CN.md#jit可选)。
