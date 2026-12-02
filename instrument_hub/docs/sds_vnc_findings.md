# SDS824X HD 屏幕（VNC）实测记录 — 2026-12-01/02

被测：Siglent `SDS824X HD`，固件 `2.8.12.1.1.6.5`（`*IDN?`：
`Siglent Technologies,SDS824X HD,<serial>,2.8.12.1.1.6.5`），地址 `192.168.31.220`
（`SDS824XHD.local` 同址；本机地址会随 DHCP 变动，以解析层为准）。除明确说明外，
所有测量都是只读动作；`waveform` 对比项会按设计 STOP→RUN（见 §四）。

## 一、结论先行

1. **能正常工作的是 WebSocket 传输**：`ws://<ip>:5900/websockify`，握手必须带
   `Origin: http://<ip>:5900`，子协议 `base64`（老版 noVNC 用 base64 文本帧）。
   示波器自带的 Instrument Control 页面就是 noVNC 走这条路，实测可用。
2. **让 VNC 守护进程退出的不是"连接/断开"，而是编码协商列表**。
   实测：裸 RFB（TCP 5900 直接说 RFB）用短列表
   `[Raw]` / `[Hextile,CopyRect,Raw,DesktopSize]` / `[Hextile,Raw,CopyRect,DesktopSize,LastRect]`
   时，服务端在收到 `SetEncodings` 后断开，随后**整个守护进程退出**（5900 从
   `refused` 变 `timeout`，80/5025/21 正常），只能重启仪器恢复。
   换成示波器自带 noVNC 的列表（去掉 Tight/TightPNG 也一样）就稳定工作：
   `[CopyRect, Hextile, RRE, Raw, DesktopSize, Cursor, JPEG_quality_med, compress_hi, LastRect]`。
   因此本仓客户端**固定使用这份列表**，并且在同一次写里先发
   `SetPixelFormat` 再发 `SetEncodings`（noVNC 的形态）。
3. **5900 不是按需启动**：守护进程退出后没有任何拉起机制（多轮连接只得到
   refused/timeout）。恢复手段：`*IDN?` 同口的 SCPI 命令 `:SYSTem:REBoot`
   （手册 236 页，短形式 `SYST:REB`）；实测重启约 **37 秒**恢复，SCPI/网页/FTP
   全程不受影响。
4. **屏幕路径不经过 SCPI**：不发 `:TRIG`/`:RUN`/`:STOP`，不改变触发状态
   （实测 `TRIG:STAT?` 前后都是 `Trig'd`）。插件里 `screenshot_frame` 在
   `ensureConn()` **之前**返回，连 VISA 会话都不会建立。
5. 画面与设备一致：`1024x600`、`16 bpp`（RGB565 little-endian）、桌面名
   `Instrument`。服务端实际选用 **Hextile**（全屏帧 108 KB）。

## 二、WebSocket 与客户端形态（实测）

```
GET /websockify HTTP/1.1
Host: <ip>:5900
Upgrade: websocket
Connection: Upgrade
Sec-WebSocket-Key: <16 字节随机数的 base64>
Sec-WebSocket-Version: 13
Sec-WebSocket-Protocol: base64        ← 必须；缺 Origin 时服务端直接关连接、不回 HTTP 响应
Origin: http://<ip>:5900              ← 必须
```

- 服务端回 `101`，不回显子协议 → 客户端按 noVNC 的默认用 **base64 文本帧**
  （每帧载荷是 `base64(RFB 字节流的一段)`）。`internal/rfb/ws.go` 同时支持
  二进制帧（服务端若回 `Sec-WebSocket-Protocol: binary` 则自动切换）。
- **初始协商必须把 SetPixelFormat + SetEncodings 放在一批里**（noVNC 把
  PF+SetEncodings+首个 FBUpdateRequest 拼成一帧发）。本仓客户端把 PF+SE
  拼成一次写。
- 每次增量请求是独立的小帧（noVNC 也是每帧 16 字节的 `FBUpdateRequest`），
  这不是问题。

## 三、编码

| 编码 | id | 结果 |
|---|---|---|
| CopyRect | 1 | 声明了；服务端未单独用它出图 |
| Hextile | 5 | **服务端实际选用**；全屏 108 KB |
| RRE | 2 | 声明了；未观察到服务端选用 |
| Raw | 0 | 声明了；未观察到服务端选用（全屏 Raw 会是 1.2 MB） |
| DesktopSize | -223 | 声明了；画面 1024x600 固定 |
| Cursor | -239 | 服务端会先发一个 cursor rect；客户端按规范跳过像素+掩码 |
| JPEG_quality_med / compress_hi | -26 / -247 | 伪编码，用于 Tight；随 noVNC 列表一起声明（不发会让守护进程退出） |
| LastRect | -224 | 支持 |
| Tight / TightPNG | 7 / -260 | **不声明**（实现重；去掉后服务端改用 Hextile，稳定） |

**这是本页最重要的一条**：列表本身是"稳定性契约"的一部分。客户端少声明
伪编码会触发固件的退出路径；多声明 Tight 则要能解码 Tight。折中就是
"noVNC 列表去掉 Tight/TightPNG"，服务端选 Hextile。

## 四、实测数据（2026-12-02，WebSocket + Hextile）

端到端都经本机 hub（`127.0.0.1:18841`，开放模式）；scope 为 `Trig'd`
（连续 1 kHz 正弦）：

| 指标 | 数值 |
|---|---|
| WS + RFB 握手（插件内 `connect_ms`） | **15–18 ms** |
| 单帧（插件 `screenshot_frame`，q=75） | **168–177 ms**；JPEG **98.5 KB**；其中抓帧 141 ms、编码 7–8 ms |
| 单帧（hub `GET .../screen/frame`，q=80，直连 VNC） | **107–160 ms**（3 次最好 107.4 ms）；JPEG **108 KB** |
| 全屏帧（原始 RFB 统计） | 108,362 字节 / 126.6 ms（含 cursor rect） |
| 增量更新（原始 RFB，5.03 s） | 44 帧 = **8.75 fps**；479,820 字节 ≈ **10.9 KB/帧**；单次请求→更新 ≈ 113 ms |
| MJPEG 直播（hub，fps 上限 10/15/20） | **6.6–7.1 fps**（瓶颈是设备端更新+JPEG 整帧重编码）；首帧 **163–173 ms**；约 99 KB/帧 |
| 对比：既有 SCPI `waveform`（1600 点） | **555 ms**（且 STOP→RUN；`was_running=true` 已恢复） |
| 采集状态 | 屏幕读写前后 `TRIG:STAT?` 均为 `Trig'd`；hub 状态字段无变化 |
| 端口 5900（干净关闭后） | **open**（每轮 frame/stream/op 结束后都仍 open） |

说明：
- 直播不做脏矩形增量合成，而是每次把整帧重新 JPEG 编码——因为目标是
  `<img src=...>` 零 JS 可看。设备端增量只有约 11 KB/帧，若要省带宽，
  可以在服务端把脏矩形合成到缓冲再编码（未做）。
- `screenshot_frame` 每次都会重新建立 WS 会话（15–18 ms 握手），适合
  "拿一张截图"；连续观看走 MJPEG 端点（一个长连接）。

## 五、实现落点与设计取舍

- `internal/rfb/`：纯 Go RFB 客户端（3.8/3.7/3.3、None/VNC auth、
  Raw/Hextile/CopyRect/DesktopSize/Cursor/LastRect），外加 **RFC 6455
  WebSocket 传输**（`ws.go`：Origin、base64/binary 双模式、ping/pong）。
  没有 cgo、没有第三方依赖。
- `internal/instruments/sds_vnc.go`：操作 `screenshot_frame`
  （`read_only`、无 confirm；参数 `format=jpeg|png`、`quality=10..95`、
  `transport=websocket|raw`）。**操作名必须是 `screenshot*` 前缀**——hub 的
  `isStreamOperation`（`internal/hub/events.go`）按
  `local == "waveform" || strings.HasPrefix(local, "screenshot")` 分类；命中后
  走 `executeStream`：不写 events/audit/requests、不广播 SSE、不重读状态。
  与 `waveform` 用的是同一条机制，**不需要改 hub**。若要改名叫 `screen_frame`，
  在 `events.go` 的判据里加 `|| local == "screen_frame"` 即可（一行）。
- `internal/hub/screen_target.go`（新文件）：从配置 `transport.resource`
  解析 VNC 主机/端口；远程设备标记 `Remote=true`。
- `internal/server/vnc.go`：
  - `GET /v1/instruments/{id}/screen/stream` → `multipart/x-mixed-replace`
    MJPEG（每段 JPEG，显式 `Content-Length`），默认 10 fps、上限 30；
    `?fps=` / `?quality=`、`INSTRUMENT_HUB_SCREEN_FPS` /
    `INSTRUMENT_HUB_SCREEN_QUALITY` 可调。
  - 同一仪器**只保留一个观看者**：新观看者踢掉旧的（ctx cancel → 上游
    VNC 关闭）。
  - 观看者断开（`img.src=''`）→ 上游 VNC 关闭；不会留"没人看还在拉帧"。
  - `GET /v1/instruments/{id}/screen/frame` → 单帧 JPEG；本地直连 VNC，
    远程设备转发 `screenshot_frame` 操作（联邦拉取）。
  - 传输由 `screenRFBOptions()` 决定：默认 `ws://host:5900/websockify`；
    `INSTRUMENT_HUB_VNC_TRANSPORT=raw` 仅供诊断/别的固件。
- `internal/server/web/vnc.js`：宿主内置 `screen` 控件。`<img>` 指向 MJPEG；
  暂停 = `img.src=''`（真正断开上游）；失败显示 `屏幕服务不可达（VNC 5900）`
  + 重试/单帧（Chromium 对 502 的 MJPEG 不一定触发 `img.error`，所以另有
  8 s 首帧看门狗）；远端设备退化为按 fps 轮询 `screenshot_frame`，新标签页
  生成自轮询 blob 页。控件跨卡片重绘复用同一个 `<img>`，SSE 重绘不会断流。
- **大卡"主区/侧栏"**：屏幕控件默认在 `aside`（190px 高），工具栏"主区"
  按钮做 DOM 交换并记 `localStorage`；波形仍是默认 main 控件。中卡只放一个
  "屏幕"按钮（新标签页），小卡不变。
- **联邦**：`screenshot_frame` 是普通插件操作，对端 hub 自动拥有（拉模式）；
  `/screen/stream` 是本机端点，远端卡片由前端轮询操作端点，不做流代理。

## 六、未决 / 后续

1. **Tight/RRE 未实现**：当前靠"不声明 Tight"让服务端用 Hextile。若以后固件
   强制 Tight（或为了更低带宽），需要补 Tight 解码（zlib + palette/gradient
   过滤）；RRE 也同理（服务端本次未选）。
2. **裸 RFB 是否可用未验证**：本客户端固定走 WebSocket。若有人确实要裸 TCP，
   必须先用同一份"安全编码列表"验证，绝不能用短列表试探——那会重启仪器。
3. **守护进程的脆弱性**：建议向厂商反馈"非法 SetEncodings 会让 VNC 守护进程
   退出且不自恢复"。恢复命令：`:SYSTem:REBoot`（37 秒）。
4. 直播带宽优化：脏矩形合成后再 JPEG（设备增量 ~11 KB/帧 vs 当前整帧 ~99 KB）。
