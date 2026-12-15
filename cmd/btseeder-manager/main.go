//go:build windows

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	webview2 "github.com/jchv/go-webview2"

	"btseeder/internal/manager"
)

func main() {
	defaultDir := defaultConfigDir()
	dataDir := flag.String("data", defaultDir, "管理端本地数据目录（保存服务器列表）")
	debug := flag.Bool("debug", false, "启用 WebView2 开发者工具调试")
	flag.Parse()

	ns, err := manager.OpenNodeStore(*dataDir)
	if err != nil {
		showErrorBox("BTSeeder 管理端启动失败", "初始化本地配置目录失败：\n"+err.Error())
		os.Exit(1)
	}

	token := randomToken()
	srv := manager.NewServer(ns, token)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		showErrorBox("BTSeeder 管理端启动失败", "启动本机回环服务失败：\n"+err.Error())
		os.Exit(1)
	}

	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = httpSrv.Serve(ln)
	}()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}()

	wvDataDir := filepath.Join(*dataDir, "webview2")
	_ = os.MkdirAll(wvDataDir, 0o700)

	w := webview2.NewWithOptions(webview2.WebViewOptions{
		Debug:     *debug,
		AutoFocus: true,
		DataPath:  wvDataDir,
		WindowOptions: webview2.WindowOptions{
			Title:  "BTSeeder 多服务器管理端",
			Width:  1240,
			Height: 800,
			Center: true,
		},
	})
	if w == nil {
		showErrorBox(
			"BTSeeder 管理端启动失败",
			"无法初始化 Windows WebView2 窗口。\n请确认系统已安装 Microsoft Edge WebView2 Runtime（Windows 10/11 默认自带）。",
		)
		os.Exit(1)
	}
	defer w.Destroy()

	w.SetSize(920, 600, webview2.HintMin)
	w.Navigate(fmt.Sprintf("http://%s/?token=%s", ln.Addr().String(), token))
	w.Run()
}

func defaultConfigDir() string {
	if base, err := os.UserConfigDir(); err == nil && base != "" {
		return filepath.Join(base, "BTSeederManager")
	}
	return "./manager-data"
}

func randomToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func showErrorBox(title, msg string) {
	user32 := syscall.NewLazyDLL("user32.dll")
	proc := user32.NewProc("MessageBoxW")
	tPtr, _ := syscall.UTF16PtrFromString(title)
	mPtr, _ := syscall.UTF16PtrFromString(msg)
	const mbIconError = 0x00000010
	_, _, _ = proc.Call(0, uintptr(unsafe.Pointer(mPtr)), uintptr(unsafe.Pointer(tPtr)), mbIconError)
}
