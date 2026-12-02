package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/alwaysmy/instrumentHub/internal/config"
	"github.com/alwaysmy/instrumentHub/internal/hub"
)

// config-cli 维护本机 InstrumentHub 配置。
//
// V2 起没有"主控 vs 客户端"二选一：每台中控都既可以持有本地仪器，也可以挂
// 若干远程中控源（remotes）。所以这里的动作都是**增删改条目**，不再有
// "切换模式时清掉另一半"的逻辑。
func main() {
	var (
		home   = flag.String("home", "", "配置目录（默认 %LOCALAPPDATA%/InstrumentHub 或 INSTRUMENT_HUB_HOME）")
		listen = flag.String("listen", "", "本机监听地址，如 0.0.0.0:8766")
		node   = flag.String("node-label", "", "本机在中控联邦里的名字（默认 本地）")
		show   = flag.Bool("show", false, "打印当前配置")

		addRemote    = flag.String("add-remote", "", "新增/更新远程中控源：源 id，如 astation")
		url          = flag.String("url", "", "远程中控地址（与 -add-remote 一起用），如 192.168.31.35:8795")
		token        = flag.String("token", "", "远程中控的令牌（更新已有源时可省略 = 沿用旧令牌）")
		badge        = flag.String("badge", "", "该远程源导入设备的默认徽标（默认等于源名字）")
		label        = flag.String("label", "", "该远程源的显示名")
		insecure     = flag.Bool("insecure", false, "允许远程源使用自签证书（https）")
		noEnable     = flag.Bool("disabled", false, "添加时置为禁用（先登记、暂不接入）")
		removeRemote = flag.String("remove-remote", "", "移除远程中控源：源 id")
		probe        = flag.String("probe", "", "只探测某个远程中控（源 id），打印设备清单，不改配置")
	)
	flag.Parse()

	dir := *home
	if dir == "" {
		d, err := config.DefaultDir()
		if err != nil {
			fail(err)
		}
		dir = d
	}
	cfgPath := filepath.Join(dir, "config.json")

	cfg, err := config.Load(cfgPath)
	if err != nil {
		fail(err)
	}

	switch {
	case *probe != "":
		rc, ok := findRemote(cfg, *probe)
		if !ok {
			fail(fmt.Errorf("没有 id 为 %q 的远程源", *probe))
		}
		base, err := rc.BaseURL()
		if err != nil {
			fail(err)
		}
		discovery, err := hub.DiscoverRemote(context.Background(), base, rc.Token, rc.Insecure)
		if err != nil {
			fail(err)
		}
		raw, _ := json.MarshalIndent(discovery, "", "  ")
		fmt.Println(string(raw))
		if !discovery.OK {
			os.Exit(1)
		}
		return

	case *removeRemote != "":
		next := make([]config.RemoteHubConfig, 0, len(cfg.Remotes))
		found := false
		for _, rc := range cfg.Remotes {
			if rc.ID == *removeRemote {
				found = true
				continue
			}
			next = append(next, rc)
		}
		if !found {
			fail(fmt.Errorf("没有 id 为 %q 的远程源", *removeRemote))
		}
		cfg.Remotes = next
		if err := config.Save(cfgPath, cfg); err != nil {
			fail(err)
		}
		fmt.Printf("已移除远程源 %s（重启 hub 后生效）\n", *removeRemote)
		return

	case *addRemote != "":
		if *url == "" {
			fail(fmt.Errorf("-add-remote 需要 -url（远程中控地址）"))
		}
		rc := config.RemoteHubConfig{
			ID: *addRemote, Label: *label, Badge: *badge, URL: *url,
			Token: *token, Enabled: !*noEnable, Insecure: *insecure,
		}
		updated := false
		for i := range cfg.Remotes {
			if cfg.Remotes[i].ID != rc.ID {
				continue
			}
			// 更新已有源：令牌留空 = 沿用旧令牌（避免为改个徽标重新粘贴令牌）。
			if rc.Token == "" {
				rc.Token = cfg.Remotes[i].Token
			}
			rc.Instruments = cfg.Remotes[i].Instruments
			cfg.Remotes[i] = rc
			updated = true
		}
		if !updated {
			if rc.Token == "" {
				fail(fmt.Errorf("新增远程源 %q 需要 -token（在对方机器的 config.json 里）", rc.ID))
			}
			cfg.Remotes = append(cfg.Remotes, rc)
		}
		if err := config.Save(cfgPath, cfg); err != nil {
			fail(err)
		}
		fmt.Printf("已%s远程源 %s → %s（默认徽标 %s）\n", map[bool]string{true: "更新", false: "添加"}[updated], rc.ID, rc.URL, rc.EffectiveBadge())
		verifyRemote(rc)
		return
	}

	if *listen != "" {
		cfg.Listen = *listen
	}
	if *node != "" {
		cfg.NodeLabel = *node
	}
	if *listen != "" || *node != "" {
		if err := config.Save(cfgPath, cfg); err != nil {
			fail(err)
		}
		fmt.Printf("已更新：监听 %s，节点名 %s\n", cfg.Listen, cfg.EffectiveNodeBadge())
		return
	}

	if *show || flag.NFlag() == 0 {
		printConfig(cfgPath, cfg)
		return
	}
	printConfig(cfgPath, cfg)
}

func findRemote(cfg config.Config, id string) (config.RemoteHubConfig, bool) {
	for _, rc := range cfg.Remotes {
		if rc.ID == id {
			return rc, true
		}
	}
	return config.RemoteHubConfig{}, false
}

func verifyRemote(rc config.RemoteHubConfig) {
	base, err := rc.BaseURL()
	if err != nil {
		fail(err)
	}
	discovery, err := hub.DiscoverRemote(context.Background(), base, rc.Token, rc.Insecure)
	if err != nil {
		fail(err)
	}
	if !discovery.OK {
		// 不可达不视为失败：对方可能还没启动。给出可执行的下一步。
		fmt.Fprintf(os.Stderr, "远程中控暂不可达：%s\n  原因：%s\n  确认对方在跑、地址可达、令牌正确后重启本机 hub。\n", base, discovery.Error)
		return
	}
	fmt.Printf("远程中控可达：%s（节点 %s，%d 台设备）\n", base, discovery.NodeLabel, len(discovery.Instruments))
	for _, inst := range discovery.Instruments {
		online := "离线"
		if inst.Online {
			online = "在线"
		}
		fmt.Printf("  - %-14s %-24s %s  层级=%v\n", inst.UpstreamID, inst.Label, online, inst.Hierarchy)
	}
}

func printConfig(path string, cfg config.Config) {
	fmt.Printf("配置文件：%s\n节点名：%s\n监听：%s\n", path, cfg.EffectiveNodeBadge(), cfg.Listen)
	if cfg.Token == "" {
		fmt.Printf("认证：开放（默认，局域网内无需令牌）\n")
	} else {
		fmt.Printf("认证：令牌已启用（config.json 的 token；客户端需带 Authorization: Bearer）\n")
	}
	fmt.Printf("本地仪器：%d 台\n", len(cfg.Instruments))
	for _, inst := range cfg.Instruments {
		status := "enabled"
		if !inst.Enabled {
			status = "disabled"
		}
		fmt.Printf("  - %-14s %-24s plugin=%-14s badge=%-10s %s\n", inst.ID, inst.Label, inst.Plugin, inst.Badge, status)
	}
	fmt.Printf("远程中控源：%d 个\n", len(cfg.Remotes))
	for _, rc := range cfg.Remotes {
		status := "enabled"
		if !rc.Enabled {
			status = "disabled"
		}
		picked := "全部"
		if len(rc.Instruments) > 0 {
			picked = fmt.Sprintf("%d 台勾选", len(rc.Instruments))
		}
		fmt.Printf("  - %-14s %-24s url=%-28s badge=%-10s %s（%s）\n",
			rc.ID, rc.EffectiveLabel(), rc.URL, rc.EffectiveBadge(), status, picked)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "错误："+err.Error())
	os.Exit(1)
}
