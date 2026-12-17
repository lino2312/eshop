package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"

	"eshop/go-rush/internal/config"
)

func chromePath() (string, error) {
	if p := os.Getenv("CHROME_PATH"); p != "" {
		return p, nil
	}
	switch runtime.GOOS {
	case "darwin":
		p := "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	case "windows":
		for _, p := range []string{
			filepath.Join(os.Getenv("ProgramFiles"), "Google/Chrome/Application/chrome.exe"),
			filepath.Join(os.Getenv("ProgramFiles(x86)"), "Google/Chrome/Application/chrome.exe"),
		} {
			if _, err := os.Stat(p); err == nil {
				return p, nil
			}
		}
	default:
		for _, p := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"} {
			if abs, err := exec.LookPath(p); err == nil {
				return abs, nil
			}
		}
	}
	return "", fmt.Errorf("找不到 Google Chrome，请安装或设置 CHROME_PATH")
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

type chromeJSONPage struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

type chromeVersion struct {
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

func getJSON[T any](url string, out *T) error {
	cl := &http.Client{Timeout: 2 * time.Second}
	resp, err := cl.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func waitDevTools(port int, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		var v chromeVersion
		if err := getJSON("http://127.0.0.1:"+strconv.Itoa(port)+"/json/version", &v); err == nil && v.WebSocketDebuggerURL != "" {
			return v.WebSocketDebuggerURL, nil
		} else {
			last = err
		}
		time.Sleep(200 * time.Millisecond)
	}
	if last == nil {
		last = fmt.Errorf("timeout")
	}
	return "", fmt.Errorf("Chrome 调试端口未就绪: %w", last)
}

func listPages(port int) ([]chromeJSONPage, error) {
	var pages []chromeJSONPage
	err := getJSON("http://127.0.0.1:"+strconv.Itoa(port)+"/json/list", &pages)
	if err != nil {
		err = getJSON("http://127.0.0.1:"+strconv.Itoa(port)+"/json", &pages)
	}
	return pages, err
}

// openPageHTTP 调 Chrome 调试接口新建标签页（GET /json/new?<url>）
func openPageHTTP(port int, pageURL string) (*chromeJSONPage, error) {
	u := "http://127.0.0.1:" + strconv.Itoa(port) + "/json/new?" + url.QueryEscape(pageURL)
	cl := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequest(http.MethodPut, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := cl.Do(req)
	if err != nil {
		// 部分 Chrome 版本只接受 GET
		resp, err = cl.Get(u)
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var p chromeJSONPage
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("创建标签页失败: %w (%s)", err, string(b[:min(120, len(b))]))
	}
	if p.ID == "" {
		return nil, fmt.Errorf("创建标签页未返回 id: %s", string(b[:min(120, len(b))]))
	}
	return &p, nil
}

func isCFTitle(title string) bool {
	t := strings.ToLower(title)
	return strings.Contains(t, "just a moment") || strings.Contains(t, "請稍候") || strings.Contains(t, "请稍候")
}

func windowSize(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// pagePastCF 标题不是验证页，且已落到站内真实页面（首页或登录页均可）。
func pagePastCF(title, pageURL string) bool {
	if title == "" || strings.EqualFold(title, "about:blank") || isCFTitle(title) {
		return false
	}
	return strings.Contains(pageURL, "eshop.hkcsl.com")
}

// waitCFViaJSON 只问 Chrome 调试 HTTP 的标题，不往页面里插 CDP。
// 对齐旧版：先等自动放行；Mac 上再用系统鼠标点勾选（不用 CDP，避免控件失效）。
func waitCFViaJSON(ctx context.Context, port int, lg *log.Logger, email string) bool {
	prompted := false
	autoLogged := false
	clickN := 0
	started := time.Now()
	deadline := started.Add(config.CFWaitTimeout)
	autoUntil := started.Add(config.CFAutoWait)
	nextClick := started.Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false
		}
		pages, err := listPages(port)
		title, pageURL := "", ""
		if err == nil {
			for _, p := range pages {
				if p.Type != "page" {
					continue
				}
				title, pageURL = p.Title, p.URL
				break
			}
		}
		if pagePastCF(title, pageURL) {
			if lg != nil {
				lg.Printf("✅ Cloudflare 已通过（标题=%q，⏱ %.0f s），开始接管浏览器", title, time.Since(started).Seconds())
			}
			return true
		}
		if isCFTitle(title) {
			if !autoLogged {
				autoLogged = true
				if lg != nil {
					lg.Printf("⏳ Cloudflare 验证中（标题=%q），自动放行/自动点击中…", title)
				}
			}
			// 未接管前：系统级点击（非 CDP），尽量自动过
			if time.Now().After(nextClick) && clickN < 8 {
				clickN++
				tryPassCFOutsideCDP(lg, clickN)
				nextClick = time.Now().Add(5 * time.Second)
			}
			if !prompted && time.Now().After(autoUntil) && clickN >= 3 {
				prompted = true
				if lg != nil {
					lg.Printf("⚠️ 自动点击仍未过，请在账号 %s 的 Chrome 窗口补点一下（若系统拦截了辅助功能权限，请先授权）", email)
				}
				fmt.Println("\n" + strings.Repeat("=", 56))
				fmt.Printf("⚠️ 账号 %s 自动过人机未成功，请手动点一下勾选框\n", email)
				fmt.Println("系统设置 → 隐私与安全性 → 辅助功能：允许「终端」后重试，成功率更高")
				fmt.Printf("还可再等 %v\n", time.Until(deadline).Round(time.Second))
				fmt.Println(strings.Repeat("=", 56) + "\n")
			}
			time.Sleep(2 * time.Second)
			continue
		}
		time.Sleep(500 * time.Millisecond)
	}
	if lg != nil {
		lg.Printf("❌ 等待站点/验证超时")
	}
	return false
}

func pickPageID(pages []chromeJSONPage, startURL string) string {
	var fallback string
	for _, p := range pages {
		if p.Type != "page" {
			continue
		}
		if fallback == "" {
			fallback = p.ID
		}
		if startURL != "" && strings.Contains(p.URL, "Login-Show") {
			return p.ID
		}
		if startURL != "" && strings.HasPrefix(p.URL, startURL) {
			return p.ID
		}
	}
	return fallback
}

func startChrome(o Options) (cmd *exec.Cmd, port int, err error) {
	bin, err := chromePath()
	if err != nil {
		return nil, 0, err
	}
	port, err = freePort()
	if err != nil {
		return nil, 0, err
	}
	args := []string{
		"--remote-debugging-port=" + strconv.Itoa(port),
		"--remote-debugging-address=127.0.0.1",
		"--user-data-dir=" + o.ProfileDir,
		// 少带“自动化味”的参数，提高 Turnstile 自动放行概率；不用无痕以便复用 clearance。
		"--disable-dev-shm-usage",
		"--disable-blink-features=AutomationControlled",
		"--disable-features=TranslateUI",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-default-apps",
		"--disable-popup-blocking",
		"--disable-sync",
		"--password-store=basic",
		"--use-mock-keychain",
		fmt.Sprintf("--window-size=%d,%d", windowSize(o.WindowW, 900), windowSize(o.WindowH, 720)),
		fmt.Sprintf("--window-position=%d,%d", o.WindowX, o.WindowY),
	}
	if runtime.GOOS != "darwin" {
		args = append(args,
			"--disable-gpu",
			"--disable-extensions",
			"--disable-plugins",
			"--disable-background-timer-throttling",
			"--disable-renderer-backgrounding",
			"--disable-backgrounding-occluded-windows",
			"--disable-ipc-flooding-protection",
			"--disable-prompt-on-repost",
			"--disable-client-side-phishing-detection",
			"--disable-component-update",
			"--disable-hang-monitor",
			"--metrics-recording-only",
			"--safebrowsing-disable-auto-update",
			"--disable-accelerated-2d-canvas",
			"--disable-accelerated-video-decode",
		)
	}
	if o.ProxyLocal != "" {
		args = append(args, "--proxy-server=http://"+o.ProxyLocal)
	}
	// 服务器上以 root 跑 Chromium 时，不关沙箱会直接起不来
	if runningAsRoot() {
		args = append(args, "--no-sandbox", "--disable-setuid-sandbox")
	}
	start := o.StartURL
	if start == "" {
		start = "about:blank"
	}
	args = append(args, start)

	cmd = exec.Command(bin, args...)
	setProcessGroup(cmd)
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return nil, 0, err
	}
	return cmd, port, nil
}

func attach(parent context.Context, wsURL, pageID string) (allocCtx context.Context, allocCancel, tabCancel context.CancelFunc, tab *Tab, err error) {
	allocCtx, allocCancel = chromedp.NewRemoteAllocator(parent, wsURL)
	var ctx context.Context
	if pageID != "" {
		ctx, tabCancel = chromedp.NewContext(allocCtx, chromedp.WithTargetID(target.ID(pageID)))
	} else {
		ctx, tabCancel = chromedp.NewContext(allocCtx)
	}
	if err = chromedp.Run(ctx); err != nil {
		tabCancel()
		allocCancel()
		return nil, nil, nil, nil, err
	}
	return allocCtx, allocCancel, tabCancel, &Tab{ctx: ctx, cancel: tabCancel}, nil
}
