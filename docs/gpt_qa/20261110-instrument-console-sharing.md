# GPT 讨论：仪器中控按需可见与仪器/通道共享租约评审（2026-11-10）

<!-- chatgpt-discuss: session=instrument-console-sharing conv=https://chatgpt.com/c/6af29147-2ec8-83ea-acf7-331d2c1ea95d updated=2026-11-10 11:38:26 rounds=1 -->
- 会话: instrument-console-sharing | 链接: https://chatgpt.com/c/6af29147-2ec8-83ea-acf7-331d2c1ea95d

## Q1 2026-11-10 11:38:26
**Q:** 请评审一个物理仪器中控的多 agent 共享设计。现状：仪器通过 VISA/SCPI 控制；常驻本机 HTTP/SSE 中控，所有 agent 共用；MCP 调用和脚本调用都会镜像状态；面板允许人类操作；设备 I/O 已有单设备互斥锁，但只覆盖单次调用，没有跨调用的工作区占用。用户要求：1）默认不展示缓存里所有仪器，而是某个 agent 实际用到哪些就显示哪些；若别的 agent 正在占用也应能加入/看到；2）多个工程 agent 可共用一台多通道仪器但分别用不同通道，例如电源/信号源；示波器有共享时基/触发源，所以只按通道判断可能不够，需要展示耦合风险，让 agent 依据工程连线信息判断或询问人；3）人类操作要同步上下文。请提出最小而正确的按需可见性 + 仪器/通道占用（lease/claim）模型：身份、作用域、TTL/心跳、冲突判定、同 instrument 不同 channel 的共享/互斥、示波器全局耦合、人类接管、服务重启、断线/崩溃清理，以及 API 面。重点找会导致误占、死锁、假释放、隐性串台的坑。不要泛泛列功能，给具体推荐与理由。保持向后兼容，真实仪器写操作仍必须可审计。

**A:**
---

## 八、向后兼容策略

不建议一次性要求所有 MCP 工具和脚本调用方重写。

建议分三阶段迁移。

### Phase 1：中控内部引入 Session 与自动 Claim

保留现有接口：

```text
instrument.write(...)
instrument.query(...)
```

由中控内部自动完成：

1. 识别调用者。
2. 找到或创建 Session。
3. 根据命令分类计算资源作用域。
4. 自动申请短期 Claim。
5. 执行 I/O。
6. 释放短期 Claim。
7. 记录审计。

这一步可以兼容现有单次调用脚本。

但自动 Claim 只解决单次操作的并发问题，不提供跨调用工作区保护。

### Phase 2：增加显式 Workspace Lease

为 MCP 和高级脚本提供：

```text
workspace.open
workspace.observe
workspace.claim
workspace.renew
workspace.release
workspace.close
```

已有调用方式继续工作。

新 Agent 可以使用显式 Lease，实现多步骤仪器操作的资源保护。

旧调用方没有显式 Claim 时，继续使用短期自动 Claim。

但有一个必须处理的兼容性陷阱：

**旧调用方的短期自动 Claim 不能绕过已有的长期 Claim。**

例如 Agent A 长期持有 CH1，旧脚本 Agent B 尝试写 CH1。B 的自动 Claim 必须失败，不能因为它没有使用新接口就绕过仲裁。

### Phase 3：统一执行入口

逐步禁止 MCP、脚本直接访问 VISA。

最终形成：

```text
MCP Agent ──────┐
                │
Python Script ──┼──> HTTP/SSE Control Plane
                │             |
Human Panel ────┘             v
                         Claim Manager
                              |
                         I/O Scheduler
                              |
                         VISA Backend
                              |
                          Instrument
```

只有 VISA Backend 可以持有真实设备连接。

---

## 九、我认为最危险的 10 个坑

下面按实际事故风险排序。

| # | 问题 | 典型后果 | 必须采取的措施 |
|---|---|---|---|
| 1 | 仅检查调用时 Lease，不检查执行时 Lease | 旧请求越权 | I/O mutex 内二次校验 Token |
| 2 | TCP 断开直接释放 | 旧 Agent 恢复后串台 | Session Lease 与连接生命周期分离 |
| 3 | 只按 Channel 判断冲突 | 时基、触发被其他 Agent 改写 | Coupling Domain + Impact |
| 4 | 面板绕过仲裁直接操作 | Agent 使用过期配置 | Human 也必须经过统一代理 |
| 5 | 服务重启后恢复旧 Lease | 不确定状态下重新授权 | 旧 Lease 全部失效，执行恢复核验 |
| 6 | 多资源 Claim 分步获取 | 死锁、部分占用 | 原子化多资源申请 |
| 7 | 释放时自动执行复位 | 破坏其他工程的测量环境 | 设备特定的 Release Policy |
| 8 | 仅记录成功写操作 | 审计链缺失 | 写操作开始前持久化记录 |
| 9 | 认为 Query 一定无副作用 | 仪器状态、响应队列串扰 | SCPI 命令分类 |
| 10 | Agent 可以自行声明无耦合 | 错误共享时基、触发等资源 | 硬性冲突由中控执行 |

再补充五个实现层面的边界问题。

**1. SCPI 多命令原子性**

不要把：

```text
VOLT 5
CURR 1
OUTP ON
```

当成一个天然原子事务。

仪器可能在第二条命令失败后仍保留第一条配置。

建议提供可选的 `operation_group`，记录组内每条命令及其独立结果。需要回滚时，必须由设备专用恢复策略执行，不能假设 SCPI 支持事务回滚。

**2. 查询响应串台**

假设两个 Agent 分别发送：

```text
Agent A: MEAS:VOLT?
Agent B: MEAS:CURR?
```

如果 VISA 写入和响应读取没有作为一个不可分割的设备事务，A 可能读取到 B 的响应。

因此，单设备 I/O mutex 必须覆盖完整的 Write + Read Response 生命周期，而不只是发送命令。

**3. Claim 优先级饥饿**

如果不断有小任务插队，等待整机独占的 Agent 可能永远拿不到资源。

建议使用 FIFO 等待队列，增加等待时间上限和明确的取消机制。人类 Emergency Takeover 可以例外。

**4. Lease 续租竞态**

Lease 到期与续租请求可能同时发生。

需要在数据库事务中判断：

```text
current_lease_id
current_fencing_token
current_expiration
```

续租只能延长仍然有效的同一 Lease，不能复活已经过期并被重新分配的 Lease。

**5. 请求超时与重复提交**

客户端超时不代表仪器没有执行命令。

必须使用 `request_id` 做幂等去重。

对于已经进入设备执行阶段的非幂等操作，重复请求应返回原操作状态，不能重新执行。

---

## 十、最小可落地版本：我会这样收敛

如果目标是尽量少改现有系统，我建议第一版只实现下面这些内容。

<box border radius="lg" gap={3} padding={3}>
  <title size="lg">MVP 实施清单</title>
  <badge color="success">建议纳入第一版</badge>
  **P0：资源正确性**
  - [ ] 所有 I/O 统一经过中控。
  - [ ] 引入 Principal、Session、Client 三层身份。
  - [ ] 引入 Instrument、Channel、Coupling Domain 三类资源。
  - [ ] Claim 与 Lease 分离。
  - [ ] 多资源 Claim 原子化。
  - [ ] TTL、Session 心跳、Fencing Token。
  - [ ] I/O mutex 内重新验证 Token。
  - [ ] SCPI Write + Response 整体串行化。
  - [ ] 人类面板纳入同一仲裁体系。

  <divider color="subtle"/>
  **P1：故障恢复与上下文**
  - [ ] 按需 Observed 集合。
  - [ ] SSE 状态推送与断线重同步。
  - [ ] Instrument State Revision。
  - [ ] Lease 过期后的 RecoveryRequired。
  - [ ] 服务重启后旧 Lease 全部失效。
  - [ ] 未完成事务 OutcomeUnknown。
  - [ ] SQLite 持久化审计和资源版本。

  <divider color="subtle"/>
  **P2：高级协调**
  - [ ] 工程连线信息与 Impact 评估。
  - [ ] Coupling Risk 提示。
  - [ ] Agent 间协商与人类确认。
  - [ ] 公平等待队列。
  - [ ] 仪器型号级 SCPI 副作用分类。
</box>

### 第一版的具体参数建议

| 参数 | 推荐 |
|---|---|
| 默认 Lease TTL | 30 秒 |
| Heartbeat | 10 秒 |
| Lease 超时 | 先撤销授权，再核验仪器 |
| 多资源申请 | 全有或全无 |
| 资源升级 | 第一版释放后重申请 |
| Read 并发 | 逻辑并发，物理 I/O 串行 |
| 未知 SCPI 命令 | 默认 Write |
| 未知设备耦合关系 | 默认 Possible |
| 人类普通操作 | 申请 Human Claim |
| 人类紧急操作 | 撤销 Agent 授权并进入恢复流程 |
| 服务重启 | 全部旧 Lease 失效 |
| SSE 恢复 | Snapshot + Event ID |
| 写操作审计 | 执行前后双阶段持久化 |

## 十一、最终架构判断

我认为整个设计最重要的是明确三个彼此独立的状态维度：

<box border radius="lg" padding={3} gap={3}>
  <box gap={1}>
    **Visibility：谁能看到什么？**
    <text color="secondary" size="sm">Session 的 Observed 集合。允许多个 Agent 看到同一台仪器及其占用信息。</text>
  </box>
  <divider color="subtle"/>
  <box gap={1}>
    **Ownership：谁有权操作什么？**
    <text color="secondary" size="sm">Claim、Lease、Fencing Token。决定某个主体是否有权修改指定资源。</text>
  </box>
  <divider color="subtle"/>
  <box gap={1}>
    **Physical State：仪器实际上处于什么状态？**
    <text color="secondary" size="sm">State Revision、操作审计、恢复核验。决定现有工程上下文是否仍然可信。</text>
  </box>
</box>

这三个维度必须独立演进。

举一个完整场景：

- Agent A 使用示波器 CH1。
- Agent B 使用示波器 CH2。
- 两者分别持有各自 Channel Claim。
- 两者都观察到对方正在使用示波器。
- Agent B 想改变时基，申请 Timebase Write。
- 中控发现 Agent A 的测量上下文依赖当前时基。
- B 收到 Coupling Conflict，不能直接执行。
- B 根据工程连线图判断是否兼容，必要时询问人类。
- 人类通过面板接管时基。
- 中控撤销冲突的 Agent 授权，更新 State Revision。
- Agent A、B 收到 SSE 事件，刷新上下文。
- 后续写操作必须使用当前有效 Token 和 Revision。

整个过程中，仪器只有一条真实 I/O 通道，所有入口都服从同一资源仲裁。

**我的最终推荐：**

把 `Workspace + Claim/Lease + Resource Graph + Instrument State Revision + Audit` 作为五个核心模块。

第一版不要实现复杂的 Agent 自动协商协议，也不要尝试让中控理解完整电路拓扑。先把资源冲突、旧请求隔离、人类接管和故障恢复做正确。

尤其不要为了实现「不同 Agent 可以共享一台多通道仪器」，就把 Instrument Lock 简单拆成 Channel Lock。必须保留整机级资源和共享耦合域，否则这种共享只是表面并发，实际会造成测量条件被静默修改。

这才是可以逐步扩展到多台示波器、电源、信号源、频谱仪及运动控制器的基础架构。
