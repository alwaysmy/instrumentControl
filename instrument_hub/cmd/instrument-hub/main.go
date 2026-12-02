package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/egoist/mygo"

	"github.com/alwaysmy/instrumentHub/internal/config"
	"github.com/alwaysmy/instrumentHub/internal/hub"
	"github.com/alwaysmy/instrumentHub/internal/logging"
	"github.com/alwaysmy/instrumentHub/internal/server"
	"github.com/alwaysmy/instrumentHub/internal/store"
)

// options 是命令行开关的解析结果。
type options struct {
	headless bool
	addr     string
	home     string
	console  bool
	logDir   string
}

func main() {
	var opts options
	flag.BoolVar(&opts.headless, "headless", false, "run without mygo window or tray (logs to stdout)")
	flag.StringVar(&opts.addr, "addr", "", "override listen address")
	flag.StringVar(&opts.home, "home", "", "override InstrumentHub config directory")
	// 下面两个只对**桌面（托盘）形态**有意义：--headless 本来就有控制台，
	// 日志直接输出，不需要文件也不需要分配控制台。
	flag.BoolVar(&opts.console, "console", false, "desktop build: attach a console window and echo logs to it (debugging)")
	flag.StringVar(&opts.logDir, "log-dir", "", "desktop build: log directory (default <home>/logs)")
	flag.Parse()

	if err := run(opts); err != nil {
		fmt.Fprintln(os.Stderr, "InstrumentHub:", err)
		os.Exit(1)
	}
}

func run(opts options) error {
	if opts.home != "" {
		if err := os.Setenv("INSTRUMENT_HUB_HOME", opts.home); err != nil {
			return err
		}
	}
	base, err := config.DefaultDir()
	if err != nil {
		return err
	}
	if !opts.headless {
		// 桌面形态（windowsgui 构建尤其）没有控制台：不接管标准流就一行日志都留不下。
		logger := setupDesktopLogging(base, opts)
		if logger != nil {
			defer func() { _ = logger.Close() }()
		}
	}
	cfgPath := filepath.Join(base, "config.json")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if opts.addr != "" {
		cfg.Listen = opts.addr
	}

	// V2 起只有一种形态：对等中控。它自己管本地仪器，同时可以把别的中控
	// 当作内置提供方挂上来（cfg.Remotes），不再有"整站代理"的客户端模式。
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	h, err := hub.New(context.Background(), cfg, st)
	if err != nil {
		return err
	}
	h.SetConfigPath(cfgPath)
	defer h.Close()
	srv := server.New(server.Config{
		Listen: cfg.Listen, Token: cfg.Token, AllowedHosts: cfg.AllowedHosts,
		NodeLabel: cfg.EffectiveNodeBadge(),
	}, h)
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	if opts.headless {
		fmt.Printf("InstrumentHub headless: http://%s/ui/ (node %s, %d 台设备, %d 个远程源)\n",
			displayAddr(cfg.Listen), cfg.EffectiveNodeBadge(), len(h.Instruments()), len(cfg.Remotes))
		return waitHeadless(errCh, srv)
	}
	return runGUI(cfg, srv, errCh)
}

// setupDesktopLogging 把桌面形态的 stdout/stderr 接到 <home>/logs/hub-YYYYMMDD.log。
//
// 失败不阻断启动：拿不到日志文件比"没有界面"轻——但要把原因写到还能写的地方
// （有控制台时是 stderr，没有时只能放弃）。返回值可能为 nil。
func setupDesktopLogging(homeDir string, opts options) *logging.Logger {
	if opts.console {
		ok, err := logging.EnsureConsole()
		switch {
		case err != nil:
			fmt.Fprintln(os.Stderr, "InstrumentHub: --console:", err)
		case ok:
			fmt.Fprintln(os.Stderr, "InstrumentHub: console attached, logs echo here")
		}
	}
	dir := opts.logDir
	if dir == "" {
		dir = filepath.Join(homeDir, "logs")
	} else if !filepath.IsAbs(dir) {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
	}
	echo := io.Writer(nil)
	if logging.HasConsole() {
		echo = os.Stderr // 有控制台就同时回显；windowsgui 没有时只落文件
	}
	lg, err := logging.Open(dir, logging.Options{Echo: echo})
	if err != nil {
		fmt.Fprintln(os.Stderr, "InstrumentHub: log file unavailable:", err)
		return nil
	}
	if err := lg.Attach(); err != nil {
		fmt.Fprintln(os.Stderr, "InstrumentHub: log attach:", err)
		_ = lg.Close()
		return nil
	}
	fmt.Printf("InstrumentHub: log -> %s\n", lg.Path())
	return lg
}

// displayAddr 把 0.0.0.0/:: 换成可直接点开的地址。
func displayAddr(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		return "127.0.0.1:" + port
	}
	return listen
}

func waitHeadless(errCh <-chan error, srv *server.Server) error {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errCh:
		return err
	case <-sig:
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(ctx)
	}
}

func runGUI(cfg config.Config, srv *server.Server, errCh <-chan error) error {
	mygo.App.SetName("InstrumentHub")
	mygo.App.SetVersion("0.2.0")
	if !mygo.App.RequestSingleInstanceLock() {
		return fmt.Errorf("another InstrumentHub instance is already running")
	}
	var quitting atomic.Bool
	var tray *mygo.Tray
	var win *mygo.Window

	shutdown := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}

	mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) {
		quitting.Store(true)
		if !e.SessionEnding {
			shutdown()
		}
	})

	localURL := localHTTPURL(cfg.Listen)
	// 面板地址：默认**不带令牌**（开放模式是常态，界面上也没有登录页）。
	// 只有本机显式配置了 token 时才把令牌放进 hash，供那个可选入口使用。
	// 视图锚点让"配置"菜单直接落到 #view=settings，免得用户再找一次。
	panelURL := localURL + "/ui/"
	hash := ""
	if cfg.Token != "" {
		hash = "token=" + url.QueryEscape(cfg.Token)
	}
	settingsURL := localURL + "/ui/#view=settings"
	if hash != "" {
		panelURL += "#" + hash
		settingsURL = localURL + "/ui/#" + hash + "&view=settings"
	}

	openInBrowser := func() {
		// rundll32 是 Windows 上"交给默认浏览器"的最短路径，不引入额外依赖。
		// 失败只记一行，不影响托盘本身——托盘比"打开浏览器"重要。
		if err := exec.Command("rundll32", "url.dll,FileProtocolHandler", panelURL).Start(); err != nil {
			fmt.Fprintln(os.Stderr, "open browser:", err)
		}
	}

	mygo.App.WhenReady(func() {
		menu := mygo.NewMenu([]*mygo.MenuItem{
			{ID: "open", Label: "打开仪器面板", Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				if win != nil {
					win.Show()
					win.Focus()
				}
			}},
			{ID: "config", Label: "配置", Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				if win == nil {
					return
				}
				// 导航到配置视图：只改 hash 不会重载页面，前端自己会切视图。
				_ = win.Page().LoadURL(settingsURL)
				win.Show()
				win.Focus()
			}},
			{ID: "open-browser", Label: "在浏览器中打开", Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				openInBrowser()
			}},
			mygo.Separator(),
			{ID: "quit", Label: "退出 InstrumentHub", Role: mygo.RoleQuit, Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				quitting.Store(true)
				shutdown()
				if tray != nil {
					tray.Destroy()
				}
				mygo.App.Quit()
			}},
		})
		var err error
		tray, err = mygo.NewTray(mygo.TrayOptions{
			ID: "instrument-hub", Icon: trayIcon(),
			// 托盘提示带监听地址：多开/换端口时一眼能看出这个图标是哪个实例。
			ToolTip: fmt.Sprintf("InstrumentHub (%s)", displayAddr(cfg.Listen)),
			Menu:    menu,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "tray:", err)
		}

		win = mygo.NewWindow(mygo.WindowOptions{
			Title: "InstrumentHub", URL: panelURL,
			Width: 1180, Height: 760, MinWidth: 860, MinHeight: 560,
			BackgroundColor: "#0d1117",
		})
		win.OnClose(func(e *mygo.CloseEvent) {
			if !quitting.Load() {
				e.PreventDefault()
				win.Hide()
			}
		})
	})

	err := mygo.App.Run()
	if err != nil {
		return err
	}
	select {
	case err := <-errCh:
		if err != nil && !strings.Contains(err.Error(), "Server closed") {
			return err
		}
	default:
	}
	return nil
}

func localHTTPURL(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "http://127.0.0.1:8766"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	if _, err := strconv.Atoi(port); err != nil {
		port = "8766"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func trayIcon() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: color.RGBA{31, 111, 235, 255}}, image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(6, 7, 26, 25), &image.Uniform{C: color.RGBA{13, 17, 23, 255}}, image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(9, 10, 11, 22), &image.Uniform{C: color.RGBA{88, 166, 255, 255}}, image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(14, 10, 16, 22), &image.Uniform{C: color.RGBA{88, 166, 255, 255}}, image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(19, 10, 23, 12), &image.Uniform{C: color.RGBA{88, 166, 255, 255}}, image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(19, 16, 23, 18), &image.Uniform{C: color.RGBA{88, 166, 255, 255}}, image.Point{}, draw.Src)
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}
