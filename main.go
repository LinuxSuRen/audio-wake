package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"
)

//go:embed ui/dist
var uiFiles embed.FS

func main() {
	log.SetFlags(0)

	addr := flag.String("addr", "127.0.0.1:8765", "UI 监听地址")
	noOpen := flag.Bool("no-open", false, "启动后不自动打开浏览器")
	autoStart := flag.Bool("auto-start", true, "启动后自动开始监听")
	cfgPath := flag.String("config", "settings.json", "设置文件路径")
	flag.Parse()

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	app := newApp(cfg, *cfgPath)

	ui, err := fs.Sub(uiFiles, "ui/dist")
	if err != nil {
		log.Fatal(err)
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil && *addr == "127.0.0.1:8765" {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		log.Fatalf("启动 UI 失败: %v", err)
	}
	url := "http://" + ln.Addr().String()
	fmt.Printf("小派 UI: %s\n", url)
	fmt.Printf("设置文件: %s\n", *cfgPath)
	if !*noOpen {
		go openBrowser(url)
	}

	srv := &http.Server{Handler: app.routes(http.FileServer(http.FS(ui)))}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *autoStart {
		if err := app.Start(); err != nil {
			log.Printf("自动开始监听失败: %v", err)
		}
	}

	select {
	case <-ctx.Done():
	case <-app.Quit():
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("UI 服务异常退出: %v", err)
		}
		return
	}

	app.Stop()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		log.Printf("无法自动打开浏览器，请手动访问 %s: %v", url, err)
		return
	}
	go cmd.Wait()
}
