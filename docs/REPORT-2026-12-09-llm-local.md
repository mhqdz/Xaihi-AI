# 探查报告：vision 走 CPU / 长会话首字慢（2026-12-09）

> 用户 2026-12-09 提出两个问题，本机实测。
> 结论先说：**vision 走 CPU 是配置里显式关掉的（`"gpu": false`），要走 A770 缺 oneAPI 编译器**；
> **长会话首字慢是 Strata 的检查点粒度问题，不是 xaihi 也不是硬件**，客户端改不动。

---

## 一、vision 完全走 CPU

### 现状（实测）

```
进程   strata-vision  /home/mhqdz/Workspace/Strata/build-vision-cpu/bin/strata-vision
       --threads 28 --mmproj ... Qwen4-35B-A3B-Q8_0.gguf --model ... qwen4-35b-trunk40.gguf
配置   ~/Workspace/Strata/strata-qwen4.json
       "vision": { "exe": ".../build-vision-cpu/bin/strata-vision",
                   "gpu": false, "threads": 28, "max_tokens": 300 }
```

`"gpu": false` 是显式的，所以不是"没识别到显卡"，是**配置就选了 CPU**。

### 代价（实测）

对同一张 `1920×558` 的截图，直接请求 8082：

| 请求 | TTFT | prompt_tokens |
|---|---|---|
| 纯文本 | 0.22 s | 24 |
| 带一张图 | 1.38 s | 318 |

也就是说**单张图多花约 1.16 秒**，同时占满 28 个 CPU 线程。图越大/越多，线性变差。

### 为什么不能直接用现成的 Vulkan 版

`~/Workspace/Strata` 下有四个构建目录：

```
build-fn           旧
build-q4lite       当前 LLM 引擎（strata-host）
build-vision-cpu   当前 vision（CPU）
build-vision-vk    Vulkan 版 vision —— 2026-10-19 的产物
```

关键事实：**从 Strata 0.2.16 起，`strata-vision` 换成了 Strata 自己的视觉塔，不再链接 ggml**，
`terminal/tools/vision/CMakeLists.txt` 里可选的 GPU 后端只有三个：

```
-DSTRATA_VISION_CUDA=ON   NVIDIA（cuBLAS）
-DSTRATA_VISION_HIP=ON    AMD（hipBLAS）
-DSTRATA_VISION_SYCL=ON   Intel GPU（oneMKL，需要 oneAPI 的 icx/icpx）
```

**没有 Vulkan。** 所以 `build-vision-vk`（10-19，ggml 时代）对当前源码是过期的，
拿它配新引擎不成立。

### 走 A770 需要什么

```bash
# 1) 装 oneAPI 编译器（当前本机没有：which icx → 空，/opt/intel/oneapi 不存在）
#     Arch: intel-oneapi-compiler-dpcpp-cpp（或官方 install.sh）
source /opt/intel/oneapi/setvars.sh

# 2) 只编译 vision 的 SYCL 版，不碰引擎
cmake -S terminal/tools/vision -B build-vision-sycl -G Ninja \
      -DCMAKE_BUILD_TYPE=Release \
      -DSTRATA_VISION_SYCL=ON \
      -DCMAKE_C_COMPILER=icx -DCMAKE_CXX_COMPILER=icpx
cmake --build build-vision-sycl --target strata-vision-sycl

# 3) 配置指过去，并打开 gpu
"vision": { "exe": ".../build-vision-sycl/strata-vision-sycl", "gpu": true, "threads": 8 }
```

相对安全的点：`serve/server.py` 在 GPU 版返回 `ERR ... found no GPU` 时会**自动回退到 CPU reader**，
所以试错成本不高；验证方式是看 `strata-vision-sycl` 进程是否出现在 Intel 卡上。

### 为什么不放 2080 Ti

```
nvidia-smi: RTX 2080 Ti  22528 MiB 总，21435 MiB 已用
```

22G 魔改卡已经被 LLM 引擎占满，再塞视觉塔会把引擎的 expert cache 挤掉（源码注释里也写了这一点：
CPU 模式会主动 `CUDA_VISIBLE_DEVICES=-1`，正是为了给引擎省显存）。**A770 是正确目标**，
`vulkaninfo` 已确认它在：`Intel(R) Arc(tm) A770 Graphics (DG2)`，Mesa 驱动。

---

## 二、长会话首字慢

### 先说结论

不是 xaihi 的问题，也不是"硬件到头了"：
**Strata 的前缀复用只在 16K token 的检查点上生效，而 `--prompt-cache-tail` 没开**，
所以会话短于 16K 时每轮都整段重算，长于 16K 时每轮也要重算"最后一个检查点到末尾"那一段。

### 实测：prefill 速度

直接打 8082（绕开 xaihi 和代理），`max_tokens=6`，只测首字：

| 上下文 tokens | TTFT | 说明 |
|---|---|---|
| 302 | 0.22 s | |
| 2206 | 1.39 s | |
| 4398 | 2.56 s | |
| 8775 | 4.73 s | |
| 17550 | 8.93 s | |
| 21927 | 11.14 s | |

线性，约 **1970 tokens/s** 的 prefill 速度。所以：

```
TTFT ≈ 需要重算的 token 数 / 1970
```

60K 上下文整段重算 ≈ 30 s，120K ≈ 60 s —— 和"长会话首字几十秒"完全对得上。

### 实测：缓存到底怎么命中的

同一台机器，四个实验：

| # | 请求 | TTFT | 解释 |
|---|---|---|---|
| 1 | 8775 tok，session=A，冷 | 4.73 s | 全量 prefill |
| 2 | 完全相同，再发一次 | **0.05 s** | 整段命中 |
| 3 | 同内容 + 追加 5 tok，session=A | **4.72 s** | **仍然全量重算** |
| 4 | 同 8775 tok，换 session=B | 0.09 s | 命中 —— 说明缓存按**内容**认，不按会话 |

第 2、4 条说明缓存是内容寻址的，第 3 条说明**没有部分前缀复用**。
但换个更大的提示词，行为又不一样：

| # | 请求 | TTFT |
|---|---|---|
| A | 21927 tok，session=C，冷 | 11.14 s |
| B | 完全相同，再发 | 0.05 s |
| C | 同内容 + 追加 3 tok | **2.19 s** |

追加 3 个 token 只花 2.19 s（≈4300 token 的重算），而不是 11 s。

### 解释

`strata --help` 里相关参数：

```
--prompt-cache N            --serve: keep N conversation checkpoints between requests (default 6)
--prompt-cache-every N      --serve: also checkpoint every N fresh prompt tokens (default 16384)
--prompt-cache-tail         --serve, single GPU: one extra checkpoint near the prompt's end
--conversation-cache-mib    --serve: RAM budget for parked conversations（当前 22272）
--conversation-cache-slots  --serve: at most N parked conversations (default 4)
```

当前启动参数里**没有** `--prompt-cache-every`、也**没有** `--prompt-cache-tail`，所以：

- 检查点间隔 = 默认 16384 token；
- 上下文 < 16384 时**一个检查点都没有** → 每轮 100% 重算（实验 3）；
- 上下文 ≥ 16384 时，能回退到 16K 的倍数那个检查点 → 每轮最多还要重算 16K（约 8 s，实验 C）。

这正好解释了两个现象：

1. 短会话没问题（本来就只有几千 token，全算也快）；
2. 长会话每轮都卡几秒到几十秒，而且**在 DSH 里一样**——因为这是服务端行为。

### 可以调的（都需要重启 Strata，由你决定）

| 参数 | 作用 | 代价 |
|---|---|---|
| `--prompt-cache-tail` | 在 prompt 末尾再打一个检查点，下一轮只需重算新增的那几十 token | 每会话多一块 KV 内存 |
| `--prompt-cache-every 4096` | 把检查点密度从 16K 降到 4K，长会话最多重算 4K（约 2 s） | 检查点数量 ×4 |
| `--conversation-cache-slots` 调大 | 会话在多个对话之间来回切时不至于被逐出（逐出 = 冷启动，全量重算） | 内存 |

### 客户端这边已经没什么可做的

xaihi 的前缀已经是稳定的：

- 系统提示里不放时间（时间走尾部临时消息，10 分钟一条）；
- 全局 system prompt、人格、记忆、todo 都是慢变内容。

也就是说**即使客户端一个字节都不变，也还是会被服务端的检查点粒度卡住**。
把时间注入挪到尾部那次的收益是"同一内容的重复请求能命中"，
真正让每轮变快的是服务端的 `--prompt-cache-tail`。

---

## 三、建议的处理顺序

1. **先调 Strata 的检查点**（改启动参数 + 重启）—— 影响所有客户端，收益最大，不动代码；
2. **再给 vision 编 SYCL 版**（要先装 oneAPI）—— 属于"把 A770 用起来"，不解决 TTFT；
3. 两件事都做完后，用同一张图和同一个长会话复测，对比本报告的基线。
