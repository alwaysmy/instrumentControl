package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Config 是一台 InstrumentHub 的完整配置。
//
// 心智模型（V2，对等中控）：每台中控既可以挂 0..M 台**本地**插件仪器，
// 也可以同时挂载 0..N 个**远程中控源**（Remotes）。远程源里的设备会被
// 实例化成与本地插件同级的 Runtime（见 internal/hub/remote.go），因此
// "本机持有什么"与"我从谁那里借了设备"是两件可以并存的事，不再互斥。
type Config struct {
	Version int    `json:"version"`
	Listen  string `json:"listen"`
	// Token 是可选的本机访问令牌。**空表示开放模式**（默认）：不校验任何
	// 认证头，桌面窗口、局域网浏览器、对端中控都直接可用——开发仪器本来
	// 就要求局域网可操作。填了才启用 Bearer 校验（给想加一层门的人）。
	Token string `json:"token,omitempty"`
	// OpenMode 是**测试/运行期**语义开关，不落盘：为 true 表示"这是开放模式
	// 的实例，不要替我补一个令牌"。空令牌本身就是合法的生产默认（R3），
	// 但测试脚手架需要区分"没填所以给我个默认"与"就是要空的"。
	OpenMode  bool   `json:"-"`
	DataDir   string `json:"data_dir"`
	PluginDir string `json:"plugin_dir,omitempty"`
	// NodeLabel 是本机在中控联邦里的名字（默认"本地"）。远程中控看到的本机
	// 身份、以及转发租约时带的 X-InstrumentHub-Actor 都用它。
	NodeLabel   string             `json:"node_label,omitempty"`
	Instruments []InstrumentConfig `json:"instruments,omitempty"`
	// Remotes 是本机挂载的远程中控源。每项可勾选要导入的设备（Instruments），
	// 空列表表示"导入对方全部设备"。
	Remotes []RemoteHubConfig `json:"remotes,omitempty"`
	// AllowedHosts 允许用主机名访问（IP 字面量已默认放行）。
	AllowedHosts []string `json:"allowed_hosts,omitempty"`
	// EventRetentionRows 是事件/审计日志保留的**行数**上限（0 = 用默认值）。
	EventRetentionRows int `json:"event_retention_rows,omitempty"`
	// EventRetentionDays 是事件/审计日志保留的**天数**上限（0 = 用默认值）。
	EventRetentionDays int `json:"event_retention_days,omitempty"`
}

const (
	// DefaultEventRetentionRows / Days 是缺省的保留策略。
	//
	// 20000 行对"一个人调试一天"足够（实测一次波形流 1 分钟约几十条，
	// 修好 WP2.1 后高频帧根本不进表），14 天覆盖"上周那次实验"的追溯需求。
	DefaultEventRetentionRows = 20000
	DefaultEventRetentionDays = 14
	// MinEventRetentionRows / Days 是安全下限。
	//
	// 配置写错一个 0 不该把事件表清空——低于下限一律抬到下限，
	// 而不是照做（"保留 0 行"等于每次启动都删光）。
	MinEventRetentionRows = 1000
	MinEventRetentionDays = 1
)

// EffectiveEventRetention 返回生效的保留策略（填了就用，没填或越界用默认/下限）。
func (c Config) EffectiveEventRetention() (rows, days int) {
	rows = c.EventRetentionRows
	if rows <= 0 {
		rows = DefaultEventRetentionRows
	}
	if rows < MinEventRetentionRows {
		rows = MinEventRetentionRows
	}
	days = c.EventRetentionDays
	if days <= 0 {
		days = DefaultEventRetentionDays
	}
	if days < MinEventRetentionDays {
		days = MinEventRetentionDays
	}
	return rows, days
}

// RemoteHubConfig 指向另一个正在运行的 InstrumentHub。
type RemoteHubConfig struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
	Badge string `json:"badge,omitempty"`
	URL   string `json:"url"`
	// Token 是可选的：对端若处于开放模式（本机默认）则不需要填，
	// 只有对端显式启用了令牌校验时才要填它的令牌。
	Token    string `json:"token,omitempty"`
	Enabled  bool   `json:"enabled"`
	Insecure bool   `json:"insecure,omitempty"`
	// KeepToken 是**运行期**语义开关，不落盘：为 true 表示"请求里没提交
	// 令牌字段，沿用已保存的那个"。JSON 里 omitted 与 "" 都是空字符串，
	// 只有调用方能告诉我们到底是哪一种（R3）。
	KeepToken bool `json:"-"`
	// Instruments 是要从该远程中控导入的设备清单（勾选结果）。
	// 空表示导入全部——这是最常见的首次接入形态，不该逼用户先逐台勾一遍。
	Instruments []RemoteInstrumentPick `json:"instruments,omitempty"`
}

// RemoteInstrumentPick 是对远程中控某台设备的导入选择与本地展示覆盖。
type RemoteInstrumentPick struct {
	UpstreamID string `json:"upstream_id"`
	Enabled    bool   `json:"enabled"`
	Label      string `json:"label,omitempty"`
	Badge      string `json:"badge,omitempty"`
}

type InstrumentConfig struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Badge 是 UI 上显示的来源徽标（默认取 NodeLabel）。用户可编辑。
	Badge     string         `json:"badge,omitempty"`
	Plugin    string         `json:"plugin"`
	Enabled   bool           `json:"enabled"`
	Transport map[string]any `json:"transport,omitempty"`
	// Options 是插件私有的实例参数（通道数、型号、量程表等）。
	// 宿主不解释它，原样交给插件——这样同类型仪器能复用同一个插件。
	Options map[string]any `json:"options,omitempty"`
}

func DefaultDir() (string, error) {
	if v := os.Getenv("INSTRUMENT_HUB_HOME"); v != "" {
		return v, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "InstrumentHub"), nil
}

func Default() (Config, error) {
	dir, err := DefaultDir()
	if err != nil {
		return Config{}, err
	}
	// 默认开放模式：不生成令牌。加门是**显式选择**（自己往 config.json 的
	// "token" 里填一个值），不能由程序顺手替用户决定。
	return Config{
		Version:   1,
		Listen:    "127.0.0.1:8766",
		Token:     "",
		DataDir:   filepath.Join(dir, "data"),
		PluginDir: filepath.Join(dir, "plugins"),
		NodeLabel: "本地",
		Instruments: []InstrumentConfig{{
			ID:      "fake-psu",
			Label:   "Fake Power Supply",
			Plugin:  "fake-psu",
			Enabled: true,
		}},
	}, nil
}

func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		cfg, cfgErr := Default()
		if cfgErr != nil {
			return Config{}, cfgErr
		}
		if err := resolveDirs(path, &cfg); err != nil {
			return Config{}, err
		}
		if err := Save(path, cfg); err != nil {
			return Config{}, err
		}
		return cfg, nil
	}
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	if err := resolveDirs(path, &cfg); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	// 空令牌是**合法且默认**的状态（开放模式）。历史版本会在这里顺手生成
	// 一个令牌并回写配置——那等于替用户加了一道没人要的门，已移除。
	return cfg, nil
}

// resolvePluginDir 把 plugin_dir 落成绝对路径。
//
// 只做 Join 不够（B4）：README 的 `--home ./run/dev` 会让 path 本身是相对的，
// Join 出来的 "run\dev\plugins" 仍是相对路径；Save 再原样写回文件，下一次
// Load 又把它当成相对 config 目录的路径再拼一次 → run\dev\plugins\plugins，
// 启动时报 unknown plugin。落成绝对路径后，Save/Load 往返恒等。
// resolveDirs 把 plugin_dir 与 data_dir 落成**绝对**路径（相对值按配置文件所在目录解析）。
//
// data_dir 这条是 R1 的根因：以前只解析 plugin_dir，data_dir 留着相对值，
// 于是 `store.Open(filepath.Join(cfg.DataDir, "state.db"))` 用**进程 CWD** 解析。
// 从同一个工作目录启动的三个 hub（README 的 `--home ./run/x` 形态，CWD 都在
// 仓库根）会打开**同一个 SQLite 文件**——共享 requests 表之后，A 转发给 C 的
// 写请求会撞上 A 自己写入的 request_id 行（actor 是 "local" vs "本地/local"），
// 于是 100% 报 `remote accept-c: request_id conflict`，两边事件日志也一模一样。
// 落成绝对路径后，每个 config 文件拥有自己的库，且 Save/Load 往返恒等。
func resolveDirs(path string, cfg *Config) error {
	dir := filepath.Dir(path)
	if cfg.PluginDir != "" {
		if !filepath.IsAbs(cfg.PluginDir) {
			cfg.PluginDir = filepath.Join(dir, cfg.PluginDir)
		}
		abs, err := filepath.Abs(cfg.PluginDir)
		if err != nil {
			return fmt.Errorf("resolve plugin_dir: %w", err)
		}
		cfg.PluginDir = abs
	}
	if cfg.DataDir != "" {
		if !filepath.IsAbs(cfg.DataDir) {
			cfg.DataDir = filepath.Join(dir, cfg.DataDir)
		}
		abs, err := filepath.Abs(cfg.DataDir)
		if err != nil {
			return fmt.Errorf("resolve data_dir: %w", err)
		}
		cfg.DataDir = abs
	}
	return nil
}

func Save(path string, cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return nil
}

// Validate 校验配置。V2 起本地仪器与远程源**可以并存**，也允许两者都为空
// （刚装好还没配任何东西的中控是合法状态——用户要能从 Web UI 里配）。
func (c Config) Validate() error {
	if c.Version != 1 {
		return fmt.Errorf("unsupported config version %d", c.Version)
	}
	if c.Listen == "" {
		return fmt.Errorf("listen is required")
	}
	if c.DataDir == "" {
		return fmt.Errorf("data_dir is required")
	}
	seen := make(map[string]bool)
	for _, inst := range c.Instruments {
		if inst.ID == "" || inst.Plugin == "" {
			return fmt.Errorf("instrument id and plugin are required")
		}
		// 本地设备 id 进不了远程命名空间：`a:b` 形态一律留给 `<remote_id>:<upstream_id>`，
		// 否则 `Hub.Execute` 无法判定一条 `x.y` 到底该路由给谁。
		if strings.ContainsAny(inst.ID, ":/.") {
			return fmt.Errorf("instrument id %q must not contain ':', '/' or '.'", inst.ID)
		}
		if seen[inst.ID] {
			return fmt.Errorf("duplicate instrument id %q", inst.ID)
		}
		seen[inst.ID] = true
	}
	remoteIDs := make(map[string]bool)
	for _, r := range c.Remotes {
		if strings.TrimSpace(r.ID) == "" {
			return fmt.Errorf("remote id is required")
		}
		if strings.ContainsAny(r.ID, ":/.") || strings.ContainsAny(r.ID, " \t") {
			return fmt.Errorf("remote id %q must not contain ':', '/', '.' or whitespace", r.ID)
		}
		if remoteIDs[r.ID] {
			return fmt.Errorf("duplicate remote id %q", r.ID)
		}
		remoteIDs[r.ID] = true
		if _, err := r.BaseURL(); err != nil {
			return fmt.Errorf("remote %q: %w", r.ID, err)
		}
		// Token 是**可选**的（R3）：对端处于开放模式（本机默认）时不需要，
		// 只有对端显式启用了令牌校验才填。这里不做任何强制。
		for _, pick := range r.Instruments {
			if strings.TrimSpace(pick.UpstreamID) == "" {
				return fmt.Errorf("remote %q: instrument pick without upstream_id", r.ID)
			}
		}
	}
	return nil
}

// NormalizeBaseURL 把用户填的地址规范成可直接拼路径的基地址。
// 允许省略 scheme（按 http 处理）与末尾斜杠——"192.168.31.35:8766" 是最常见填法。
func NormalizeBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("url is empty")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("url scheme must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("url has no host")
	}
	return u.Scheme + "://" + u.Host, nil
}

// BaseURL 返回该远程源的规范化基地址。
func (r RemoteHubConfig) BaseURL() (string, error) {
	base, err := NormalizeBaseURL(r.URL)
	if err != nil {
		return "", fmt.Errorf("invalid remote url %q: %w", r.URL, err)
	}
	return base, nil
}

// EffectiveLabel 是给人看的远程源名字（没填就退回 ID）。
func (r RemoteHubConfig) EffectiveLabel() string {
	if strings.TrimSpace(r.Label) != "" {
		return r.Label
	}
	return r.ID
}

// EffectiveBadge 是这台远程源导入设备的默认徽标（没填就退回名字）。
func (r RemoteHubConfig) EffectiveBadge() string {
	if strings.TrimSpace(r.Badge) != "" {
		return r.Badge
	}
	return r.EffectiveLabel()
}

// PickFor 判定某台上游设备是否要导入，以及它的展示名与徽标。
//
// 规则：
//   - 没配勾选清单（len==0）时**导入全部**——首次接入不该逼用户逐台勾一遍；
//   - 配了清单但设备不在清单里 → 不导入（用户的显式选择优先）；
//   - 在清单里 → 用 pick 的 Label/Badge 覆盖默认值（非空才覆盖）。
func (r RemoteHubConfig) PickFor(upstreamID, defaultLabel, upstreamBadge string) (enabled bool, label, badge string) {
	label = defaultLabel
	badge = r.EffectiveBadge()
	_ = upstreamBadge // 上游徽标只在没有本地覆盖时作参考，此处统一用远程源徽标兜底
	if len(r.Instruments) == 0 {
		return true, label, badge
	}
	for _, p := range r.Instruments {
		if p.UpstreamID != upstreamID {
			continue
		}
		if strings.TrimSpace(p.Label) != "" {
			label = p.Label
		}
		if strings.TrimSpace(p.Badge) != "" {
			badge = p.Badge
		}
		return p.Enabled, label, badge
	}
	return false, label, badge
}

// EffectiveNodeBadge 是本机设备的默认徽标。
func (c Config) EffectiveNodeBadge() string {
	if strings.TrimSpace(c.NodeLabel) != "" {
		return c.NodeLabel
	}
	return "本地"
}

// NewToken 生成一个随机令牌，供**显式**启用令牌校验时使用
// （`instrument-hub-config -set-token`）。默认流程从不调用它：
// 开放模式不需要令牌，程序也不该替用户加门。
func NewToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
