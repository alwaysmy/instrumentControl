package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/alwaysmy/instrumentHub/internal/model"
)

// Manifest 是插件自报的能力表。
//
// plugin.json 只声明身份与入口（id/name/version/api_version/entry/args），完整能力由
// 插件在 initialize 时返回——能力定义只有一份真源，不会出现"JSON 里写了、代码里没
// 实现"的漂移。宿主对返回的 manifest 做同一套 Validate。
type Manifest struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Version    string   `json:"version"`
	APIVersion string   `json:"api_version"`
	Entry      string   `json:"entry"`
	Args       []string `json:"args,omitempty"`
	// Transports 声明该插件支持的通信方式（raw_tcp / visa / serial / ...）。
	Transports []string `json:"transports,omitempty"`
	// Operations 是手册可程控面的落地：每个操作对应一次设备交互。
	Operations []Operation `json:"operations"`
	// Fields 是状态字段全集。ReadState 返回的 key 必须是这里的子集。
	Fields []FieldSpec `json:"fields,omitempty"`
	// Couplings 声明哪些资源是联动的（如电源 CH1/CH2 跟踪、示波器整机时基）。
	Couplings []Coupling `json:"couplings,omitempty"`
	// Cards 是三档卡片的信息取舍（小=关键状态、中=常用、大=波形/全量）。
	Cards map[string]Card `json:"cards,omitempty"`
	// Settings 是 ⚙ 整页设置视图的分组。
	Settings  []SettingsGroup `json:"settings,omitempty"`
	Poll      PollSpec        `json:"poll"`
	Knowledge []KnowledgeRef  `json:"knowledge,omitempty"`
	// Deprecated: 由 Fields 派生，保留仅为兼容旧 manifest。
	StateFields []string `json:"state_fields,omitempty"`
}

// FieldSpec 描述一个状态字段：既用于 UI 渲染，也用于参数校验。
type FieldSpec struct {
	Key        string   `json:"key"`
	Label      string   `json:"label"`
	Type       string   `json:"type"` // number | boolean | string | enum
	Unit       string   `json:"unit,omitempty"`
	Importance int      `json:"importance,omitempty"` // 0..100，卡片挑字段用
	ReadOnly   bool     `json:"read_only,omitempty"`
	Options    []string `json:"options,omitempty"`
	Min        *float64 `json:"min,omitempty"`
	Max        *float64 `json:"max,omitempty"`
	Step       *float64 `json:"step,omitempty"`
	Decimals   int      `json:"decimals,omitempty"`
	// Group 指向 SettingsGroup.id，决定它在整页设置里的位置。
	Group string `json:"group,omitempty"`
	// Hidden 的字段不进 UI（诊断用，如原始响应）。
	Hidden bool `json:"hidden,omitempty"`
}

// ParamSpec 是操作入参的强类型声明。
//
// 为什么不只用 "number"/"string" 这类弱标注：枚举值写错会直接对真实仪器下发命令，
// 错值代价高时必须由 schema 拦住（AGENTS.md 评审结论：schema Enum > description 列值 >
// 运行时 list_*）。UI 也据此渲染下拉框而不是自由文本框。
type ParamSpec struct {
	Type     string   `json:"type"` // number | boolean | string | enum
	Label    string   `json:"label,omitempty"`
	Unit     string   `json:"unit,omitempty"`
	Required bool     `json:"required"`
	Options  []string `json:"options,omitempty"`
	Min      *float64 `json:"min,omitempty"`
	Max      *float64 `json:"max,omitempty"`
	Step     *float64 `json:"step,omitempty"`
	Decimals int      `json:"decimals,omitempty"`
	Default  any      `json:"default,omitempty"`
	Help     string   `json:"help,omitempty"`
}

type Operation struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
	// Risk 决定安全门：read_only | measure | config | output | danger
	Risk string `json:"risk"`
	// Confirm 为 true 时调用方必须显式 confirm=true。
	Confirm bool `json:"confirm"`
	// HumanOnly 表示只能由人类在 UI 上发起（如复位），agent 调用被拒。
	HumanOnly bool `json:"human_only,omitempty"`
	// Resources 是受影响的资源：instrument / channel:ch1 / bus:gpib0 ...
	Resources  []string             `json:"resources"`
	Parameters map[string]ParamSpec `json:"parameters,omitempty"`
	// Readback 列出写后必须回读的字段（写→同步→回读，缺一不可）。
	Readback []string `json:"readback,omitempty"`
	// SideEffects 声明查询/操作对设备的副作用（如 3458A 的 GPIB 恢复）。
	SideEffects   []string `json:"side_effects,omitempty"`
	SettingsGroup string   `json:"settings_group,omitempty"`
	// Returns 说明返回值形状，供 UI 与 agent 理解。
	Returns string `json:"returns,omitempty"`
}

type Coupling struct {
	ID          string   `json:"id"`
	Type        string   `json:"type"` // exclusive | linked | whole-device
	Resources   []string `json:"resources"`
	Description string   `json:"description,omitempty"`
}

// Card 是一档卡片的信息取舍。Supported=false 表示该插件不提供这一档。
type Card struct {
	Supported bool `json:"supported"`
	Span      int  `json:"span,omitempty"` // 占几列（默认由尺寸决定）
	// Layout 是宿主内置的版面类型（插件不能注入 HTML）：
	// compact=紧凑状态卡；stack=常用操作；split=主区+侧栏；scope=波形主区+设置侧栏；
	// channels=双通道面板；meter=大读数+统计/趋势。
	Layout       string   `json:"layout,omitempty"`
	Fields       []string `json:"fields,omitempty"`
	Operations   []string `json:"operations,omitempty"`
	Widgets      []Widget `json:"widgets,omitempty"`
	EmptyMessage string   `json:"empty_message,omitempty"`
}

// Widget 是宿主内置的类型化组件——插件只声明"用哪个字段喂哪个组件"，
// 绝不向 WebView 注入自定义 HTML/JS。
type Widget struct {
	Type       string         `json:"type"` // setpoint | readback | switch | trace | chart | gauge | text
	ID         string         `json:"id,omitempty"`
	Field      string         `json:"field,omitempty"`
	Operation  string         `json:"operation,omitempty"`
	Parameters map[string]any `json:"parameters,omitempty"`
	Title      string         `json:"title,omitempty"`
	// SecondaryField 让一个控件同时显示设定与回读（如电源的"设定+实测"）。
	SecondaryField string `json:"secondary_field,omitempty"`
	// Zone 决定控件放在版面的哪个区域：main / aside / footer。
	Zone string `json:"zone,omitempty"`
	// Compact 为 true 时小卡用更矮的只读/单行形态。
	Compact bool `json:"compact,omitempty"`
	// Primary 标记这一档卡片的"头版值"：小卡把它放大，其余项降级成状态行。
	// 不标时 UI 取第一个读数控件兜底——但电源这类"设定值才是主角"的设备
	// 必须显式标，否则头版会错落到回读电流上（曾把电流 0A 当成主值）。
	Primary bool `json:"primary,omitempty"`
}

type SettingsGroup struct {
	ID         string   `json:"id"`
	Label      string   `json:"label"`
	Order      int      `json:"order,omitempty"`
	Fields     []string `json:"fields,omitempty"`
	Operations []string `json:"operations,omitempty"`
	Advanced   bool     `json:"advanced,omitempty"`
	Danger     bool     `json:"danger,omitempty"`
}

type PollSpec struct {
	Allowed       bool     `json:"allowed"`
	RecommendedMS int      `json:"recommended_ms,omitempty"`
	MinMS         int      `json:"min_ms,omitempty"`
	Fields        []string `json:"fields,omitempty"`
	// ReleasePerQuery 表示每次查询后释放设备通道（默认行为，显式写出来便于审计）。
	ReleasePerQuery bool `json:"release_per_query"`
	// SideEffects 说明轮询本身对设备的副作用；非空时需人类批准才允许自动轮询。
	SideEffects      []string `json:"side_effects,omitempty"`
	RequiresApproval bool     `json:"requires_approval,omitempty"`
}

type KnowledgeRef struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Path    string `json:"path,omitempty"`
	Section string `json:"section,omitempty"`
}

type Runtime interface {
	Manifest() Manifest
	ReadState(context.Context) (map[string]model.FieldState, error)
	Execute(context.Context, string, map[string]any) (map[string]any, error)
	Close() error
}

func LoadManifest(path string) (Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, err
	}
	return DecodeManifest(data)
}

func DecodeManifest(data []byte) (Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, err
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

func (m Manifest) Validate() error {
	if m.ID == "" || m.Version == "" || m.APIVersion == "" {
		return fmt.Errorf("manifest id, version and api_version are required")
	}
	seen := make(map[string]bool)
	for _, op := range m.Operations {
		if op.ID == "" || op.Risk == "" {
			return fmt.Errorf("operation id and risk are required")
		}
		if seen[op.ID] {
			return fmt.Errorf("duplicate operation %q", op.ID)
		}
		seen[op.ID] = true
		switch op.Risk {
		case "read_only", "measure", "config", "output", "danger":
		default:
			return fmt.Errorf("operation %s has unknown risk %q", op.ID, op.Risk)
		}
		for name, spec := range op.Parameters {
			switch spec.Type {
			case "number", "boolean", "string", "enum":
			default:
				return fmt.Errorf("operation %s parameter %s has unknown type %q", op.ID, name, spec.Type)
			}
			if spec.Type == "enum" && len(spec.Options) == 0 {
				return fmt.Errorf("operation %s parameter %s is enum without options", op.ID, name)
			}
		}
	}
	fieldSet := make(map[string]bool)
	for _, field := range m.Fields {
		if field.Key == "" || field.Type == "" {
			return fmt.Errorf("field key and type are required")
		}
		switch field.Type {
		case "number", "boolean", "string", "enum":
		default:
			return fmt.Errorf("field %s has unknown type %q", field.Key, field.Type)
		}
		fieldSet[field.Key] = true
	}
	for key, card := range m.Cards {
		if key != "small" && key != "medium" && key != "large" {
			return fmt.Errorf("unknown card size %q", key)
		}
		switch card.Layout {
		case "", "compact", "stack", "split", "scope", "channels", "meter", "strip":
		default:
			return fmt.Errorf("card %s has unknown layout %q", key, card.Layout)
		}
	}
	for _, op := range m.Operations {
		for _, key := range op.Readback {
			if !fieldSet[key] {
				return fmt.Errorf("operation %s readback references unknown field %s", op.ID, key)
			}
		}
	}
	for size, card := range m.Cards {
		for _, key := range card.Fields {
			if !fieldSet[key] {
				return fmt.Errorf("card %s references unknown field %s", size, key)
			}
		}
		for _, widget := range card.Widgets {
			if widget.Type == "" {
				return fmt.Errorf("card %s has widget without type", size)
			}
			switch widget.Zone {
			case "", "main", "aside", "footer":
			default:
				return fmt.Errorf("card %s widget has unknown zone %q", size, widget.Zone)
			}
			if widget.Field != "" && !fieldSet[widget.Field] {
				return fmt.Errorf("card %s widget references unknown field %s", size, widget.Field)
			}
			if widget.SecondaryField != "" && !fieldSet[widget.SecondaryField] {
				return fmt.Errorf("card %s widget references unknown field %s", size, widget.SecondaryField)
			}
			if widget.Operation != "" {
				if _, ok := m.Operation(widget.Operation); !ok {
					return fmt.Errorf("card %s widget references unknown operation %s", size, widget.Operation)
				}
			}
		}
		for _, op := range card.Operations {
			if _, ok := m.Operation(op); !ok {
				return fmt.Errorf("card %s references unknown operation %s", size, op)
			}
		}
		// 每个带 switch 控件的卡片都必须能真正渲染出这个开关。
		//
		// 实测事故（2026-12-01）：电源大卡用 split 版面，而 split 的渲染路径
		// 传了 actions:false，开关被**静默丢弃**——卡片上一个开/关入口都没有，
		// 而所有校验都通过。UI 层现在已修，但这类"声明了却没渲染"的错不该只靠
		// 人眼发现，所以在能力校验里加一条结构性约束：开关只能放在会被渲染的
		// 版面里，且 compact 版面必须把 switch 放在 main 区。
		if card.Layout == "compact" || card.Layout == "stack" {
			for _, widget := range card.Widgets {
				if widget.Type == "switch" && widget.Zone == "aside" {
					return fmt.Errorf("card %s: compact/stack layout does not render the aside zone; move switch %q to main", size, widget.ID)
				}
			}
		}
	}
	for _, group := range m.Settings {
		if group.ID == "" {
			return fmt.Errorf("settings group id is required")
		}
		for _, key := range group.Fields {
			if !fieldSet[key] {
				return fmt.Errorf("settings group %s references unknown field %s", group.ID, key)
			}
		}
		for _, op := range group.Operations {
			if _, ok := m.Operation(op); !ok {
				return fmt.Errorf("settings group %s references unknown operation %s", group.ID, op)
			}
		}
	}
	for _, key := range m.Poll.Fields {
		if !fieldSet[key] {
			return fmt.Errorf("poll references unknown field %s", key)
		}
	}
	return nil
}

func (m Manifest) Operation(id string) (Operation, bool) {
	for _, op := range m.Operations {
		if op.ID == id {
			return op, true
		}
	}
	return Operation{}, false
}

func (m Manifest) Field(id string) (FieldSpec, bool) {
	for _, field := range m.Fields {
		if field.Key == id {
			return field, true
		}
	}
	return FieldSpec{}, false
}

// FieldKeys 返回字段键列表，供 UI 与状态校验使用。
func (m Manifest) FieldKeys() []string {
	out := make([]string, 0, len(m.Fields))
	for _, field := range m.Fields {
		out = append(out, field.Key)
	}
	return out
}
