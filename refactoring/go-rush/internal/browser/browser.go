// Package browser 用 chromedp 驱动有界面的 Chrome：一个账号一个浏览器、多 tab 共享登录态。
// 所有站内请求都在页面里 fetch，带真实浏览器的 Cookie / Cloudflare 凭证。
package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"

	"eshop/go-rush/internal/accounts"
)

type Options struct {
	ProfileDir string
	Proxy      *accounts.Proxy
	WindowX    int
	WindowY    int
	WindowW    int
	WindowH    int
	StartURL   string
	Email      string
	Logger     *log.Logger
	ProxyLocal string
}

type Browser struct {
	allocCtx    context.Context
	cancelAlloc context.CancelFunc
	root        *Tab
	ProxyLocal  string
	cmd         *exec.Cmd
	debugPort   int
	viaDrission bool
}

type Tab struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// Launch 优先用 DrissionPage 拉起 Chrome 并等人机（对齐旧 Python），再交 chromedp 接管站内操作。
// GO_RUSH_DRISSION=0 时回退：裸起 Chrome → JSON 等 CF → 再接管（Mac 上可辅以系统级点击）。
func Launch(parent context.Context, o Options) (*Browser, *Tab, error) {
	if err := os.MkdirAll(o.ProfileDir, 0o755); err != nil {
		return nil, nil, err
	}
	b := &Browser{}
	if o.Proxy != nil {
		local, err := StartLocalProxy(o.Proxy)
		if err != nil {
			return nil, nil, fmt.Errorf("本地转发代理启动失败: %w", err)
		}
		b.ProxyLocal = local
		o.ProxyLocal = local
	}

	var (
		cmd *exec.Cmd
		port int
		err  error
	)
	if useDrission() {
		cmd, port, err = startChromeViaDrission(parent, o)
		if err != nil {
			if o.Logger != nil {
				o.Logger.Printf("⚠️ DrissionPage 不可用，回退裸 Chrome: %v", err)
			}
		} else {
			b.viaDrission = true
		}
	}
	if cmd == nil {
		cmd, port, err = startChrome(o)
		if err != nil {
			return nil, nil, fmt.Errorf("启动 Chrome 失败: %w", err)
		}
	}
	b.cmd = cmd

	wsURL, err := waitDevTools(port, 20*time.Second)
	if err != nil {
		shutdownBrowserCmd(cmd)
		return nil, nil, err
	}
	// DrissionPage 路径已在 Python 侧等人机；裸 Chrome 路径在此等。
	if !b.viaDrission && o.StartURL != "" && !waitCFViaJSON(parent, port, o.Logger, o.Email) {
		shutdownBrowserCmd(cmd)
		if parent.Err() != nil {
			return nil, nil, parent.Err()
		}
		return nil, nil, errors.New("Cloudflare 验证未通过（等自动放行超时后，请在未接管的 Chrome 窗口里点勾选框）")
	}
	pages, _ := listPages(port)
	pageID := pickPageID(pages, o.StartURL)

	allocCtx, allocCancel, tabCancel, tab, err := attach(parent, wsURL, pageID)
	if err != nil {
		shutdownBrowserCmd(cmd)
		return nil, nil, fmt.Errorf("接管 Chrome 失败: %w", err)
	}
	b.allocCtx = allocCtx
	b.debugPort = port
	b.cancelAlloc = func() {
		tabCancel()
		allocCancel()
		shutdownBrowserCmd(cmd)
	}
	b.root = tab
	return b, tab, nil
}

func shutdownBrowserCmd(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	quitDrission(cmd.Process.Pid)
	// 给 Python browser.quit() 一点时间，再强杀进程组
	time.Sleep(400 * time.Millisecond)
	killChromeTree(cmd)
}

func (b *Browser) NewTab() (*Tab, error) {
	// 必须和登录页处在同一个 browser context，
	// 否则新标签没有登录 Cookie，结账会跳回 Login-Show。
	// 用页面里的 window.open，再挂到新出现的 target。
	before := map[string]bool{}
	for _, p := range mustListPages(b.debugPort) {
		before[p.ID] = true
	}
	var opened bool
	if err := b.root.Eval(`(() => { const w = window.open('about:blank', '_blank'); return !!w; })()`, &opened, 5*time.Second); err != nil || !opened {
		return nil, fmt.Errorf("window.open 新建标签失败（可能被弹窗拦截）: opened=%v err=%v", opened, err)
	}
	var id string
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && id == "" {
		for _, p := range mustListPages(b.debugPort) {
			if p.Type == "page" && !before[p.ID] {
				id = p.ID
				break
			}
		}
		if id == "" {
			time.Sleep(200 * time.Millisecond)
		}
	}
	if id == "" {
		return nil, errors.New("window.open 后未找到新标签页")
	}
	ctx, cancel := chromedp.NewContext(b.allocCtx, chromedp.WithTargetID(target.ID(id)))
	if err := chromedp.Run(ctx); err != nil {
		cancel()
		return nil, err
	}
	return &Tab{ctx: ctx, cancel: cancel}, nil
}

func mustListPages(port int) []chromeJSONPage {
	pages, _ := listPages(port)
	return pages
}

func (b *Browser) Close() {
	if b.cancelAlloc != nil {
		b.cancelAlloc()
	}
}

func (t *Tab) run(timeout time.Duration, actions ...chromedp.Action) error {
	ctx, cancel := context.WithTimeout(t.ctx, timeout)
	defer cancel()
	return chromedp.Run(ctx, actions...)
}

// Navigate 跳转，最多等 30 秒 load；超时不算错（页面继续加载，后续用元素/标题判断）
func (t *Tab) Navigate(url string) error {
	err := t.run(30*time.Second, chromedp.Navigate(url))
	if errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

func (t *Tab) URL() string {
	var u string
	_ = t.run(5*time.Second, chromedp.Location(&u))
	return u
}

func (t *Tab) Title() string {
	var s string
	_ = t.run(5*time.Second, chromedp.Title(&s))
	return s
}

func (t *Tab) BringToFront() { _ = t.run(5*time.Second, page.BringToFront()) }

// IsChallenge 当前页是否 Cloudflare 验证（标题、iframe、正文都算，避免标题一变就误判已通过）
func (t *Tab) IsChallenge() bool {
	title := strings.ToLower(t.Title())
	if strings.Contains(title, "just a moment") || strings.Contains(title, "請稍候") || strings.Contains(title, "请稍候") {
		return true
	}
	var hit bool
	_ = t.Eval(`(() => {
	  if (document.querySelector('iframe[src*="challenges.cloudflare"], #challenge-running, #cf-challenge-running, .cf-browser-verification, #challenge-stage')) return true;
	  const b = ((document.body && document.body.innerText) || '').toLowerCase();
	  return b.includes('just a moment') || b.includes('checking your browser') || b.includes('请稍候') || b.includes('請稍候');
	})()`, &hit, 5*time.Second)
	return hit
}

// PageInfo 登录失败时打日志用
func (t *Tab) PageInfo() string {
	var extra string
	_ = t.Eval(`(() => {
	  const iframe = !!document.querySelector('iframe[src*="challenges.cloudflare"]');
	  const email = !!document.querySelector('input[type=email]');
	  const switchBtn = !!document.querySelector('button.login-email-btn');
	  const cookie = !!document.querySelector('#consent-tracking.show');
	  const btns = [...document.querySelectorAll('button')].slice(0, 8).map(b => (b.innerText||'').replace(/\s+/g,' ').slice(0,20));
	  const body = ((document.body && document.body.innerText) || '').replace(/\s+/g,' ').slice(0,80);
	  return JSON.stringify({iframe: iframe, email: email, switchBtn: switchBtn, cookie: cookie, btns: btns, body: body});
	})()`, &extra, 5*time.Second)
	return fmt.Sprintf("标题=%q 地址=%s %s", t.Title(), t.URL(), extra)
}

// Eval 执行 JS 表达式（可返回 Promise），结果 JSON 反序列化到 out（out 可为 nil）
func (t *Tab) Eval(expr string, out any, timeout time.Duration) error {
	wrapped := "(async () => { const __r = await (" + expr + "); return JSON.stringify(__r === undefined ? null : __r); })()"
	var s string
	err := t.run(timeout, chromedp.Evaluate(wrapped, &s, func(p *runtime.EvaluateParams) *runtime.EvaluateParams {
		return p.WithAwaitPromise(true)
	}))
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal([]byte(s), out)
}

// CallJS 调用 JS 函数源码 fn，并把 args JSON 编码后作为参数传入
func (t *Tab) CallJS(fn string, out any, timeout time.Duration, args ...any) error {
	enc := make([]string, len(args))
	for i, a := range args {
		b, err := json.Marshal(a)
		if err != nil {
			return err
		}
		enc[i] = string(b)
	}
	return t.Eval("("+fn+")("+strings.Join(enc, ",")+")", out, timeout)
}

// findJS 选择器：以 "xpath:" 开头按 XPath，否则按 CSS
func findJS(sel string) string {
	b, _ := json.Marshal(strings.TrimPrefix(sel, "xpath:"))
	if strings.HasPrefix(sel, "xpath:") {
		return "document.evaluate(" + string(b) + ", document, null, XPathResult.FIRST_ORDERED_NODE_TYPE, null).singleNodeValue"
	}
	return "document.querySelector(" + string(b) + ")"
}

func (t *Tab) Exists(sel string) bool {
	var ok bool
	_ = t.Eval("!!("+findJS(sel)+")", &ok, 5*time.Second)
	return ok
}

// WaitFor 轮询等元素出现
func (t *Tab) WaitFor(sel string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if t.Exists(sel) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// Click 等元素出现后点击：可见且未被遮挡时用真实鼠标事件，否则 JS click（与 DrissionPage 默认行为一致）
func (t *Tab) Click(sel string, timeout time.Duration) error {
	if !t.WaitFor(sel, timeout) {
		return fmt.Errorf("未找到元素 %s", sel)
	}
	var pos struct {
		Found bool    `json:"found"`
		JS    bool    `json:"js"`
		X     float64 `json:"x"`
		Y     float64 `json:"y"`
	}
	js := `(() => {
  const el = ` + findJS(sel) + `;
  if (!el) return {found: false};
  el.scrollIntoView({block: 'center', inline: 'center', behavior: 'instant'});
  const r = el.getBoundingClientRect();
  const st = getComputedStyle(el);
  if (r.width < 1 || r.height < 1 || st.visibility === 'hidden' || st.display === 'none') { el.click(); return {found: true, js: true}; }
  const x = r.left + r.width / 2, y = r.top + r.height / 2;
  const top = document.elementFromPoint(x, y);
  if (!top || (top !== el && !el.contains(top))) { el.click(); return {found: true, js: true}; }
  return {found: true, x: x, y: y};
})()`
	if err := t.Eval(js, &pos, 10*time.Second); err != nil {
		return err
	}
	if !pos.Found {
		return fmt.Errorf("未找到元素 %s", sel)
	}
	if pos.JS {
		return nil
	}
	return t.run(10*time.Second, chromedp.MouseClickXY(pos.X, pos.Y))
}

// Text 元素文本（找不到返回 ""）
func (t *Tab) Text(sel string) string {
	var s string
	_ = t.Eval("(() => { const el = "+findJS(sel)+"; return el ? (el.innerText || el.textContent || '').trim() : ''; })()", &s, 5*time.Second)
	return s
}

// Type 清空输入框后逐字输入（CSS 选择器）
func (t *Tab) Type(css, text string, timeout time.Duration) error {
	if !t.WaitFor(css, timeout) {
		return fmt.Errorf("未找到输入框 %s", css)
	}
	sel, _ := json.Marshal(css)
	_ = t.Eval("(() => { const el = document.querySelector("+string(sel)+"); el.focus(); el.value = ''; el.dispatchEvent(new Event('input', {bubbles: true})); return true; })()", nil, 5*time.Second)
	return t.run(30*time.Second, chromedp.SendKeys(css, text, chromedp.ByQuery))
}
