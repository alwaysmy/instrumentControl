# 操作者身份（"我是谁"）

> 归属，**不是**认证。名字由使用者自己填写、随请求一起发给中控；服务端不校验、
> 不据此放行任何操作（授权仍然只看 Bearer 令牌 / 开放模式）。
> 它的唯一用途是让占用记录与事件里能看出"这台仪器现在是谁在用"。

涉及文件：

| 文件 | 职责 |
|---|---|
| `internal/server/identity.go` | 归一化的唯一真源：`sanitizeActor` / `splitActor` |
| `internal/server/identity_test.go` | 跨端契约的表驱动测试 |
| `internal/server/server.go` | `actorOf` 调用 `sanitizeActor`（原实现里的清洗/截断已合并过去） |
| `internal/server/web/identity.js` | 浏览器端：读写 `localStorage`、头像控件、首屏提示 |
| `internal/server/web/app.js` | `api()` 加身份头；占用页渲染归属胶囊 |
| `internal/server/web/app.css` | 末尾追加 `/* 操作者身份 */` 段（`.identity-*` / `.lease-owner`） |
| `TEST_SCRIPTS/instrument_hub/verify_hub_identity.py` | 服务端契约验收（28 项） |
| `TEST_SCRIPTS/instrument_hub/verify_hub_identity.mjs` | 浏览器行为验收（31 项） |

---

## 一、身份模型

### 1.1 线上格式（wire format）

一条 actor 字符串只有两种形态：

```
<who>            本机操作者            例如 "张三"、"ops-1"
<node>/<who>     别的中控转发时的形态   例如 "Lab-B/张三"、"TS-ASTATION/李四"
```

`<node>` 是转发方中控的 `config.node_label`（`internal/hub/remote.go::actorHeader()`
在转发每个请求时加上）。**这个格式是既有契约，不要改**：MCP 工具（agent E）与
远程中控的转发都依赖它。

浏览器**只发 `<who>`**（裸操作者名，不带节点前缀）。节点前缀由收到请求的那台
中控在**转发**时自己加——浏览器不知道、也不该猜自己挂在谁下面。

### 1.2 存放位置

| 场景 | 位置 | 说明 |
|---|---|---|
| 浏览器 | `localStorage['ih-operator']` | 每个浏览器配置、每个中控源各一份。"谁坐在这个屏幕前"本来就是本机的属性 |
| 服务端 | **不存储** | 名字随请求到达，写进租约的 `owner`、事件与审计的 `actor`；没有"操作者列表" |
| 默认值 | `local` | 未设置或存的值非法时使用。这是 V2 之前的默认归属，所以没设名字的人看到的东西与以前完全一样 |

刻意**不做**服务端 per-operator 存储：一个中控被几个人共用时，"当前是谁在操作"
由每个浏览器各自声明即可；把名字集中存到服务器反而会造出一个"服务器认为你在用
A、实际你坐在 B 前面"的假象。

### 1.3 校验规则（浏览器与服务端必须一致）

`sanitizeActor`（Go）与 `validate`（JS）是同一套规则的两种实现。规则：

| 规则 | 例子 | 结果 |
|---|---|---|
| 去首尾空白；空串 | `""` / `"   "` | `local` |
| 连续空白压成一个空格 | `"张  三"` | `"张 三"` |
| 允许 Unicode 字母（含 CJK）/ 数字 / 空格 / `_` `-` `.` | `"张三"`、`"lab_02"` | 原样 |
| 白名单外的字符（emoji、`!`、`@`…） | `"张!"` | `local` |
| 控制字符（含内嵌换行、DEL） | `"张\n三"` | `local` |
| 超过 32 个 rune | 33 个汉字 | `local` |
| 恰好一个 `/` | `"Lab-B/张三"` | node=`Lab-B`, who=`张三` |
| 多于一个 `/` | `"a/b/c"` | `local` |
| `<node>/`（没写 who） | `"Lab-B/"` | `"Lab-B/local"`（保留节点归属） |
| `/who`（空 node） | `"/张三"` | `"张三"` |
| 整串超过 128 字节 | 超长转发形态 | 按 UTF-8 边界截断到 128 字节（不截半个字符） |

> 为什么非法输入是"退回 local"而不是"清洗后照用"：静默改写别人的名字比退回
> 默认值更难排查——占用记录里出现一个谁都不认识的拼接串，比出现 `local` 更糟。

> 控制字符通常在**到达 `actorOf` 之前**就被 Go 的 HTTP 头解析器拒掉（400），
> 所以它们根本进不了租约表。`sanitizeActor` 里的控制字符分支是纵深防御。
> 验收脚本对这两种路径都有断言（`S5.1`）。

### 1.4 中文名字与 HTTP 头

`fetch` 要求头值的每个字符码点 ≤ 0xFF，直接把 `"张三"` 塞进头会抛
`TypeError: String contains non ISO-8859-1 code point`（实测 Chrome）。
所以 `IHIdentity.header()` 把名字的 **UTF-8 字节**逐个映射成 latin-1 字符：

```js
for (const byte of new TextEncoder().encode(name)) out += String.fromCharCode(byte);
```

线上发出的就是 UTF-8 字节，Go 的 `net/http` 按 UTF-8 读回，`actorOf` 拿到的仍是
完整中文。纯 ASCII 名字原样返回，行为与以前一致。

---

## 二、给 Agent / 转发中控的契约

### 2.1 任何客户端

```
X-InstrumentHub-Actor: <who>                 # 本机操作者
X-InstrumentHub-Actor: <node>/<who>          # 由转发方中控加节点前缀
```

- 不带这个头 → 归属 `local`。
- 值不合法（按 §1.3）→ 归属 `local`；**请求不会因此被拒**（身份是归属，不是授权）。
- 服务端不会回显原值，而是回显归一后的值（去空白、压空格、截断）。
- 释放租约时**必须带与获取时相同的头**，否则 `409 lease belongs to another actor`。

### 2.2 远程中控转发（`internal/hub/remote.go`）

转发时 `actorHeader()` 把本机 `node_label` 加到前面：

```
浏览器发  X-InstrumentHub-Actor: 张三
本机转发  X-InstrumentHub-Actor: Lab-B/张三
对端存    lease.owner = "Lab-B/张三"
```

对端因此能看出"是 Lab-B 上的张三透过联邦动的这台设备"。本机镜像的 `lease.Owner`
仍是本机的裸 actor（`张三`），本地 fencing 比对用它——这一点没有变。

### 2.3 MCP 工具（agent E）

MCP 工具直接把操作者名字放进同一个头即可；若要表达"某台远程中控上的某人"，
用 `<node>/<who>` 形态。两条注意：

1. **不要自己拼 `IP:端口` 之类的东西进这个头**——它只认 `<node>/<who>`，多了 `/` 就退回 `local`。
2. 服务端只做归一化，不校验真实性。MCP 若需要更强的归属保证，那属于认证话题，
   不在本模块范围内。

---

## 三、UI 行为

### 3.1 侧栏头像控件

`index.html` 在侧栏底部 `.service-state` 之后放了一个 `<span id="identity-mount">`，
`identity.js` 在 DOMContentLoaded 时把它渲染成一个圆头像 + 名字的胶囊：

- 头像取名字的**第一个字符**（按 code point，中文不会被截成半个）；
- 头像色相由名字哈希到 6 个色相之一（避开纯红 `--bad` 与纯绿 `--good`），
  同一个人永远同一色；
- 点击打开**内联弹层**（不是 `prompt()`/`alert()`——本仓库禁止浏览器原生对话框）：
  输入框、保存按钮、校验提示，以及一行说明
  "显示在占用记录里，让其他人知道是谁在用这台仪器"；
- 保存后立即更新头像、写 `localStorage`、派发 `ih-identity-changed` 事件；
- 弹层已开着时点头像**只聚焦输入框、不关掉它**（关掉要显式点"取消"或点弹层外）。

### 3.2 首屏提示

若 `ih-operator` 未设置、且这台中控上已有别人的租约（owner 的 who 段不是
`local`/`system`），`identity.js` 在页面加载 800ms 后自己拉一次 `/v1/leases`，
满足条件就自动弹出一次带说明的弹层：

> 这台中控有其他人在用，设置你的名字以便区分

它**非阻塞**（不挡任何操作）、可关闭，并且用 `localStorage['ih-identity-nudged']`
保证每个浏览器只提示一次。拉取失败（令牌模式未带、服务未起）一律静默跳过——
提示是锦上添花，不能变成报错源。

> 为什么 `identity.js` 自己拉租约而不是让 `app.js` 调它：`app.js` 的改动被刻意
> 限制在"`api()` 加头 + 占用页渲染归属"两处。自己拉一次 GET 成本极低，换来的是
> 这个模块自包含、不需要别人配合。

### 3.3 占用页

每条租约的归属渲染成一枚胶囊：

```
占用者：张三
占用者：李四  经 台架B        ← actor 含 `/` 时显示转发节点
```

- 色相由 who 段哈希，两个人一眼能分开；
- 自己的租约（who == 当前操作者且无节点前缀）带 `is-me` 虚线边框；
- 胶囊 `flex-wrap`，390px 下换行不溢出（验收 `8.1`/`8.2`）。

### 3.4 主题与窄屏

- 颜色全部取既有主题变量（`--raised`/`--line`/`--fg`/`--overlay`…），暗/亮切换不需要重画；
- `lease-owner` 在浅色主题下改用浅底深字（仍是同一色相），由 `@media light` 与
  `:root[data-theme="light"]` 两处规则覆盖；
- 窄屏（≤900px）侧栏变成横向滚动条：身份控件用 `order:-1` + `margin-left:auto`
  顶到横条最右侧，**不会被横向滚动带走**（验收 `8.3b`）；
- 窄屏弹层改成**视口固定**的底部小面板——侧栏的 `overflow-x:auto` 会把绝对定位
  的弹层裁掉。

---

## 四、验收

```bash
# 服务端契约（自己起 hub，只停自己启动的 PID）
python TEST_SCRIPTS/instrument_hub/verify_hub_identity.py \
    --exe instrument_hub/run/agent-f/instrument-hub.exe \
    --home instrument_hub/run/agent-f/identity-verify

# 浏览器行为（需要 playwright-core + Chrome）
PLAYWRIGHT_CORE=<playwright-core> PLAYWRIGHT_CHROMIUM=<chrome.exe> \
    node TEST_SCRIPTS/instrument_hub/verify_hub_identity.mjs --base http://127.0.0.1:18882

# 单元测试
cd instrument_hub && go test ./internal/server/ -run 'TestSanitizeActor|TestSplitActor|TestActorOfHeader'
```

两份脚本的检查项与实测结论见 `docs/TEST_RECORDS.md`（若已合并）。

---

## 五、已知边界

1. **不认证**。任何人都可以把 `X-InstrumentHub-Actor` 设成任何名字。它解决的是
   "多个人共用一台中控时分不清谁是谁"，不是"防止冒名"。
2. **没有服务端操作者列表**。要"最近谁用过这台仪器"请看事件表（每条事件都带
   `source` 与 `payload.actor`），不要指望中控记住一组操作者。
3. **浏览器与服务端各一份校验实现**（JS / Go）。它们靠 `identity_test.go` 与
   `verify_hub_identity.py` 的同一组用例对齐；改规则必须同时改两处并跑两份脚本。
4. 名字只存在浏览器里：换浏览器配置、清 localStorage、换设备都会回到 `local`。
