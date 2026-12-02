# Gemini 讨论：InstrumentHub V2 卡片 UI/UX 改版指导（2026-11-30）

<!-- gemini-discuss: session=instrument-v2-ui-redesign-20261130 conv=https://gemini.google.com/app/06d60ba1530261e7 account=mike1413117598@gmail.com mode=4 Neon 高 updated=2026-11-30 17:42:01 rounds=1 -->
- 会话: instrument-v2-ui-redesign-20261130 | 账号: mike1413117598@gmail.com | 模式: 4 Neon 高 | 链接: https://gemini.google.com/app/06d60ba1530261e7

## Q1 2026-11-30 17:42:01
**Q:** 请作为 InstrumentHub 的 UI/UX 设计指导者。这次我要**可以直接照着改 CSS/HTML 的具体数值与结构**。不要方法论，不要"要简洁"这种话。

## 一、现状截图（我看得到，你按下面文字描述理解版面）

1440px 宽视口，深色主题。左侧 224px 侧栏，右侧内容区宽 1145px，4 列网格、列间距 14px。

五张卡片同屏，自上而下：
1. **Siglent SDS824X HD（大卡，整行 1145×474px）**：标题行之后是一个 1114×110px 的空框，中间写着"波形（截图）：实时曲线（随事件累积）"；框下面依次是 `0.0002 s/div CONFIRMED`、`5.000E+8 Sa/s CONFIRMED`（这两个是 23px 的主读数样式），再往下是 11 行紧凑字段（触发延时/触发模式/触发源/触发电平/触发边沿/存储深度/采集方式/显示CH1/档位CH1/偏置CH1/耦合CH1…），最后一行被卡片底部裁掉。
2. **第二行三张卡**：Keysight 34465A（小卡 276×230）、Fake Power Supply（中卡 566×230）、第三格空。
3. **第三行两张卡**：HP/Keysight 3458A（中卡，离线态，右上角红色"离线"）、Siglent SDG2122X（中卡）。

## 二、用户明确指出、必须解决的问题

### 问题 1：尺寸切换器喧宾夺主
现在是标题右侧一排三个文字按钮「小 中 大」，每个 27.5×24px、字号 11.5px，选中的那个是**实心蓝底**（`#58a6ff` 背景 + 深色文字）。用户原话："小中大这个元素本身的文本不是重要文本，放在这里太显眼包了，喧宾夺主了，一个下拉箭头是更好的方法"。

### 问题 2：设备名被挤压（实测数据）
小卡标题 `Keysight 34465A`：`scrollWidth=127px`、`clientWidth=67px` → **被截断 47%**，显示成 `Keysig...`。
同一行右侧的 `card-tools` 容器宽度 **149.6px**，里面有：在线徽章（约 34px）+ 三个尺寸按钮（82.5px）+ ⚙ 按钮（约 28px）。
即：**辅助控件比设备名还宽**。用户原话："设备名称应该在下面单独占一行"。

### 问题 3：小卡就是"把中卡拉窄"，毫无设计
- 小卡（276px 宽）和中卡（566px 宽）**内容完全一样**：主读数 21px（小）/23px（中）、一个下拉框、几个字段。
- Fake PSU 小卡里，设定值输入框被挤到只剩几十像素，输出开关的圆形按钮（42px）几乎占满剩余宽度。
- 用户原话："你这个 Fake Power 中的排版设计完全就是把小的拉宽啊，毫无设计啊"。

### 问题 4：大卡就是"文字拉宽"
- SDS 大卡 1145×474，但只是把 11 个字段纵向排开，没有利用横向空间做任何分组或可视化。
- 波形区高 110px（占卡片高度 **23%**），宽 1114px → **宽高比 10:1**，视觉上是一条扁带。
- 主读数在大卡里反而缩到 16px（因为被 `text` 控件类型渲染）。
- 用户原话："大也是，你就是文字拉宽，这肯定是不对的"；"波形高度太矮了，这完全是不符合视觉原理的"。

## 三、已确认的技术事实（可直接依赖）

**波形可以用真实数据流，不需要截图。** 2026-11-30 在 SDS824X HD 实测：
- `WAV:PRE?` 返回 346 字节 `WAVEDESC`，解析出：`point_num=1000000`、`vdiv=0.5`、`offset=0`、`code=7680`、`adc_bit=16`、`interval=2ns`、`tdiv` 索引。
- `WAV:WIDT WORD` + `WAV:POIN <n>` + `WAV:STAR 0` + `WAV:DATA?`：
  - 1000 点 = 2000 字节，**13 ms**
  - 2000 点 = 4000 字节，**11.5 ms**
  - 5000 点 = 10000 字节，**11.5 ms**
- 换算：`V = raw/7680 * vdiv - offset`；`t = -(tdiv*10/2) + i*interval + delay`。
- **副作用（必须设计进去）**：采集运行中反复 `WAV:DATA?` 会把采集引擎卡死（实测状态恒 `Arm`、0 字节、只有重启仪器能救）。安全配方 `:TRIGger:STOP` → 读 → `:TRIGger:RUN`，实测正常。所以波形刷新是"停-读-跑"，**有副作用**。
- 4 个模拟通道可同屏叠加。

**卡片网格约束（保留）**：4 列基准（小 1 列 / 中 2 列 / 大整行），只持久化一维顺序 + 每台设备尺寸，窄窗口退 2 列。

**卡片内容由插件声明**：每档 `fields[]`（字段键）+ `widgets[]`（控件类型：readback / setpoint / switch / chart / text / gauge）。宿主按类型渲染，插件不注入 HTML。你的方案必须能表达成"字段 + 内置控件类型"的组合。

## 四、当前实测数值（供你判断该改到什么程度）

| 元素 | 当前值 |
|---|---|
| 卡片 padding | 13px 15px |
| 卡片内 gap | 9px |
| 卡片头部高度 | 39.8px |
| 设备名字号 | 15px / 650 |
| 设备名副标题（型号·ID） | 11.5px / `#8b98a9` |
| 主读数（小卡） | 21px / 650 |
| 主读数（中卡） | 23px / 650 |
| 字段标签 | 11.5px / `#8b98a9` |
| 尺寸按钮 | 11.5px，27.5×24px，选中为实心蓝底 |
| 网格列间距 | 14px |
| 中卡尺寸 | 566×230 |
| 小卡尺寸 | 276×230 |
| 大卡尺寸 | 1145×474 |
| 波形区 | 1114×110（宽高比 10:1） |

## 五、请给出

### A. 卡片头部重构
1. **设备名单独占一行**的具体结构：名称、副标题、状态徽章、⚙、尺寸切换器各在哪一层、什么尺寸。
2. **尺寸切换器改成下拉**的具体形态：触发器长什么样（多小、什么图标、放在哪）、展开后是什么、当前档位怎么表达、键盘可达性。给出 HTML 结构与 CSS 关键值。
3. 头部总高度（三档分别）控制在多少 px。
4. 副标题（`sds824xhd 0.3.0 · sds824xhd` 这种型号+版本+ID 重复三次的信息）该怎么精简。

### B. 三档信息架构（核心）
针对五类设备，给 small / medium / large 的**版面分区草图**（ASCII 或分区描述）+ 每区放什么 + 用什么控件 + 占多少高度：
1. 单通道电源（电压设定+限流+电压/电流回读+输出开关）
2. 六位半万用表（主读数+功能/量程/NPLC+统计）
3. 双通道信号源（每通道 波形/频率/幅度/输出）
4. 四通道示波器（波形+时基/触发+四通道档位）
5. 八位半万用表（读数+功能+错误，离线态也要好看）

必须说明：
- 小卡**删掉什么**、保留什么、怎么重排（不能是中卡变窄）。
- 大卡怎么用横向空间（分组？左右分栏？可视化优先？）。
- 三档之间是**信息层级递进**，不是宽度变化。

### C. 波形区（示波器大卡）
1. 具体高度：占卡片百分比 + 最小高度 + 宽高比，给出**视觉原理上的理由**（不要只说"看起来好"）。
2. 多通道叠加规范：C1–C4 颜色、网格、时间/电压刻度标注、触发电平线、通道标签位置。
3. 刷新策略：波形读取有副作用（停-读-跑），推荐刷新频率？如何避免闪烁？要不要"暂停/继续"？如何表达数据新鲜度？
4. 点数算法：1000 点够不够画屏上波形？是否按像素宽度动态决定（例如 2×像素宽）？给出建议公式。
5. 读失败时显示什么（绝不显示假波形）。

### D. 视觉规范（给具体数值）
1. 字号层级表：设备名 / 主读数（小中大卡分别）/ 字段标签 / 单位 / 质量标记，各多少 px、字重、颜色。
2. 间距表：卡片 padding、区块间距、行高、列间距。
3. 状态与质量标记的表达（在线/离线/未知/过期）。
4. 深色主题下的对比度要求（正文/次要/禁用各要多少）。

### E. 不变量清单
列出这次改版**不能破坏**的约束（我会据此写回归测试）。已知：一维顺序持久化、插件不注入 HTML、破坏性操作用应用内确认弹层、波形读取有副作用。

## 期望输出

结论先行。然后：
1. 卡片头部的 HTML 结构 + CSS 关键值
2. 五类设备 × 三档的版面表（每格写"放什么/多大/什么控件"）
3. 波形区参数（高度、点数公式、刷新频率、视觉规范）
4. 视觉规范数值表
5. 不变量清单
6. 你认为需要我实测验证的假设

不要写完整代码，不要创建 Canvas。我要能直接照着实现的数值与结构。


**A:**
<header class="card-header">
  <!-- 第一层：状态元信息（左） + 极简工具区（右，总宽 50px） -->
  <div class="card-meta-row">
    <div class="card-meta-left">
      <span class="status-badge is-online">
        <span class="status-dot" aria-hidden="true"></span>
        <span class="status-text">在线</span>
      </span>
      <!-- 仅在去重后仍有信息量时渲染 -->
      <span class="card-subtitle" title="TCPIP0::192.168.1.105::INSTR">· .105</span>
    </div>

    <div class="card-tools">
      <div class="size-menu-wrap">
        <button
          type="button"
          class="icon-btn size-trigger"
          aria-haspopup="menu"
          aria-expanded="false"
          aria-label="切换卡片尺寸，当前：中"
          title="卡片尺寸：中 (2列)"
        >
          <!-- 仅 12px 极简下拉箭头，无实心底色、无“小中大”文字 -->
          <svg class="icon-chevron" width="12" height="12" viewBox="0 0 12 12" aria-hidden="true">
            <path d="M2.5 4.5L6 8l3.5-3.5" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/>
          </svg>
        </button>

        <!-- 点击展开弹层 -->
        <ul class="size-popover" role="menu" hidden>
          <li role="menuitemradio" aria-checked="false" tabindex="-1" data-size="small">
            <span>小 <em class="col-hint">1列</em></span>
            <span class="check-mark" aria-hidden="true"></span>
          </li>
          <li role="menuitemradio" aria-checked="true" tabindex="0" data-size="medium">
            <span>中 <em class="col-hint">2列</em></span>
            <span class="check-mark" aria-hidden="true">✓</span>
          </li>
          <li role="menuitemradio" aria-checked="false" tabindex="-1" data-size="large">
            <span>大 <em class="col-hint">整行</em></span>
            <span class="check-mark" aria-hidden="true"></span>
          </li>
        </ul>
      </div>

      <button type="button" class="icon-btn settings-btn" aria-label="设备设置" title="设置">⚙</button>
    </div>
  </div>

  <!-- 第二层：设备名独占 100% 宽度 -->
  <h3 class="card-title" title="Keysight 34465A">Keysight 34465A</h3>
</header>
