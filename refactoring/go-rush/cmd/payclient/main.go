// payclient 纯本机抢购客户端：填写配置、本机开 Chrome 登录/监控/下单，抢到后打开付款页。
// 不再依赖远端 177.x 服务器。
//
//	./bin/payclient
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"eshop/go-rush/internal/config"
	"eshop/go-rush/internal/flow"
	"eshop/go-rush/internal/hub"
	"eshop/go-rush/internal/notify"
	"eshop/go-rush/internal/supervisor"
)

// Version 本机客户端版本。
const Version = "V2.0.14"

func main() {
	dir := config.AppDir()
	addr := flag.String("addr", "127.0.0.1:8787", "本机操作页监听地址")
	proxyMode := flag.String("proxy", "off", "代理：on / off")
	proxyFile := flag.String("proxy-file", filepath.Join(dir, "proxy.txt"), "代理文件")
	accountFile := flag.String("accounts", filepath.Join(dir, "account.txt"), "账号文件（密码误填邮箱时回退）")
	check10 := flag.Float64("check10", config.Check10Seconds, "默认每多少秒检查10次库存")
	noOpen := flag.Bool("no-open", false, "收到支付链接时不自动打开付款页")
	noSound := flag.Bool("no-sound", false, "不播放提示音")
	noEmail := flag.Bool("no-email", false, "成功后不发邮件")
	showVer := flag.Bool("version", false, "打印版本后退出")
	flag.Parse()
	if *showVer {
		fmt.Println(Version)
		return
	}

	logFile := flow.LogFile("payclient.log")
	var out io.Writer = os.Stdout
	if logFile != nil {
		out = io.MultiWriter(os.Stdout, logFile)
	}
	logger := log.New(out, "[pay] ", log.LstdFlags)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 邮件配置打进二进制，用户不必自备/修改 smtp.json
	mailer, err := notify.LoadEmbedded(logger)
	if err != nil {
		logger.Printf("⚠️ 内置邮件配置不可用: %v", err)
	} else {
		logger.Printf("📧 已启用内置邮件通知（收件人 %d 个）", len(config.NotifyEmails))
	}

	// 本机中心：只监听回环，工人与 UI 都连这里。
	hubLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fail("本机中心监听失败: %v", err)
	}
	wsURL := supervisor.LocalWSURL(hubLn.Addr().String())
	hubSrv := &hub.Server{
		Cooldown: 15 * time.Second,
		Emails:   config.NotifyEmails,
		Logger:   log.New(out, "[hub] ", log.LstdFlags),
	}
	if !*noEmail {
		hubSrv.Mailer = mailer
	}
	sup := supervisor.New(supervisor.Config{
		Logger: logger, Out: out, Dir: dir,
		AccountFile: *accountFile, ProxyFile: *proxyFile, ProxyMode: *proxyMode,
		Check10: *check10, WSURL: wsURL, SoftAuth: false, // ginAuth 硬校验
		Mailer: mailer,
	})
	hubSrv.OnStart = func(req hub.StartRequest) (string, error) {
		return sup.Start(ctx, hubSrv, req)
	}
	hubHTTP := &http.Server{Handler: hubSrv.Handler()}
	go func() {
		logger.Printf("本机抢购中心 %s（状态 %s）", wsURL, "http://"+hubLn.Addr().String()+"/")
		_ = hubHTTP.Serve(hubLn)
	}()

	app := newApp(dir, wsURL, logger, !*noOpen, !*noSound)
	app.hubHTTPBase = "http://" + hubLn.Addr().String()
	uiLn, err := net.Listen("tcp", *addr)
	if err != nil {
		fail("本机页面监听失败: %v", err)
	}
	page := "http://" + uiLn.Addr().String() + "/"
	httpSrv := &http.Server{Handler: app.handler()}
	go func() {
		logger.Printf("本机操作页 %s（%s）", page, Version)
		_ = httpSrv.Serve(uiLn)
	}()
	go func() {
		<-ctx.Done()
		_ = httpSrv.Close()
		_ = hubHTTP.Close()
	}()

	fmt.Printf("go-rush 本机客户端 %s（纯本机，不连远端服务器）\n", Version)
	fmt.Printf("请在浏览器打开 %s\n填写账号后点开启：本机会弹出 Chrome，人机在本机窗口完成。\n", page)
	if err := openBrowser(page); err != nil {
		logger.Printf("⚠️ 未能自动打开操作页: %v", err)
	}

	<-ctx.Done()
	app.stop()
	sup.Stop()
	logger.Printf("已退出")
}

func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "❌ "+format+"\n", a...)
	os.Exit(1)
}
