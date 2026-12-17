// Package flow 单个账号的完整抢购流程：
// 登录 → 购物车检查 → 第二个 tab 预结账（旧逻辑）→ 第一个 tab 打开所选商品页 → 监控库存 →
// 有货（自己查到或中心广播）→ 核对机型/颜色/容量后 API 加购 → 第二个 tab 提交订单 → 提示音 + 邮件。
package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"eshop/go-rush/internal/accounts"
	"eshop/go-rush/internal/api"
	"eshop/go-rush/internal/auth"
	"eshop/go-rush/internal/browser"
	"eshop/go-rush/internal/checkout"
	"eshop/go-rush/internal/config"
	"eshop/go-rush/internal/hub"
	"eshop/go-rush/internal/notify"
)

const (
	RoleMonitor = "monitor" // 自己查库存，有货上报中心并立即加购
	RoleBuyer   = "buyer"   // 连着中心时不查库存，只等中心广播；中心断开时自己查
)

type Options struct {
	Index    int
	Account  accounts.Account
	Proxy    *accounts.Proxy
	Target   api.Target
	Role     string
	Check10  float64 // 每多少秒检查10次库存
	DryRun   bool    // 测试/演练：登录、预结账、监控都走，有货时不加购不下单
	Scavenge bool    // 捡漏：跳过库存，轮询结账页提交
	Hub      *hub.Client
	Auth     *auth.Client
	Mailer   *notify.Mailer
	Logger   *log.Logger
}

type buyer struct {
	Options
	br          *browser.Browser
	main        *browser.Tab
	pay         *browser.Tab
	want        string
	variantPID  string
	variantName string
	addRetryAt  time.Time
	addBlockN   int
	payMu       sync.Mutex
	alerted     atomic.Bool // 已提前置顶/响铃，success 里不再重复播音效
}

// errStop 不可继续抢购（规格对不上、提交失败等），保持浏览器打开等人处理
type errStop struct{ msg string }

func (e errStop) Error() string { return e.msg }

// Run 跑完整流程；无论成功失败都保持浏览器打开，直到 ctx 结束（Ctrl+C）
func Run(ctx context.Context, o Options) error {
	b := &buyer{Options: o, want: config.PhoneModel(o.Target.Product.Name)}
	if b.Check10 < 0 {
		b.Check10 = config.Check10Seconds
	}
	err := b.run(ctx)
	if b.br == nil {
		return err
	}
	if err != nil && ctx.Err() == nil {
		b.Logger.Printf("❌ %v", err)
		b.state("已停止: " + err.Error())
		b.Logger.Printf("浏览器保持打开，按 Ctrl+C 退出")
	}
	<-ctx.Done()
	b.br.Close()
	return err
}

func (b *buyer) state(s string) {
	if b.Hub != nil {
		b.Hub.SetState(s)
	}
}

func (b *buyer) run(ctx context.Context) error {
	b.state("启动浏览器（每人独立窗口）")
	// 按邮箱固定配置目录，复用上次的 Cloudflare 放行 Cookie（旧版每次新目录+无痕，VPS 上更容易反复弹人机）。
	profile := filepath.Join(config.AppDir(), "chrome_profiles", profileName(b.Account.Email, b.Index))
	// 一人一窗、一人一份 Cookie；人机未自动过时须在各自窗口点，不能共用。
	// 虚拟屏 1920x1080：两列 900 宽错开，全部落在可见区内，避免第二个窗口大半出屏点不到勾选框。
	const screenW, screenH = 1920, 1080
	winW, winH := 900, 800
	gapX, gapY := 20, 40
	cols := screenW / (winW + gapX)
	if cols < 1 {
		cols = 1
	}
	x := (b.Index % cols) * (winW + gapX)
	y := (b.Index / cols) * (winH + gapY)
	if x+winW > screenW {
		x = screenW - winW
	}
	if y+winH > screenH {
		y = screenH - winH
		if y < 0 {
			y = 0
		}
	}
	b.Logger.Printf("Chrome 窗口位置 index=%d → %dx%d @ (%d,%d)（屏 %dx%d）profile=%s", b.Index, winW, winH, x, y, screenW, screenH, filepath.Base(profile))
	b.state("等人机验证（优先自动过）")
	br, tab, err := browser.Launch(ctx, browser.Options{
		ProfileDir: profile, Proxy: b.Proxy,
		WindowX: x, WindowY: y,
		WindowW: winW, WindowH: winH,
		// 对齐旧版代理路径：先开首页等 CF，登录流程里再进 Login-Show。
		StartURL: config.HomePage, Email: b.Account.Email, Logger: b.Logger,
	})
	if err != nil {
		return err
	}
	b.br, b.main = br, tab
	if br.ProxyLocal != "" {
		b.Logger.Printf("已启用代理 %s（本地转发 %s）", b.Proxy.Addr(), br.ProxyLocal)
	}

	b.state("登录中")
	if err := b.login(ctx); err != nil {
		return err
	}

	pay, err := b.br.NewTab()
	if err != nil {
		return err
	}
	b.pay = pay

	// 先加耳机→进结算→删耳机，再查库存/加手机，避免结算会话带着耳机一起下单。
	b.state("预结账中")
	t0 := time.Now()
	if err := b.prepareCheckout(ctx); err != nil {
		return err
	}
	if !b.Scavenge {
		b.state("预查型号中")
		if err := b.lookupVariant(); err != nil {
			return err
		}
	} else {
		_, _ = api.CheckStock(b.main, b.Target)
	}
	b.Logger.Printf("⏱ 登录后准备工作共 %.1f 秒（先预结账删耳机，再预查型号）", time.Since(t0).Seconds())
	if b.Scavenge {
		return b.scavenge(ctx)
	}
	return b.watch(ctx)
}

// lookupVariant 对齐旧 Python：监控前必须停在商品页，再预查型号编号（加车 Referer/会话与人手一致）。
func (b *buyer) lookupVariant() error {
	b.state("打开商品页")
	if err := b.openProduct(); err != nil {
		return err
	}
	b.state("预查型号")
	t := time.Now()
	s, err := api.CheckStock(b.main, b.Target)
	if err == nil && s.Status == 200 && !s.Blocked && s.ID != "" {
		if m := config.PhoneModel(s.Name); b.want != "" && m != "" && m != b.want {
			return errStop{fmt.Sprintf("站点返回机型 %s 与所选 %s 不一致", s.Name, b.Target.Product.Name)}
		}
		if s.ID != b.Target.Product.Master {
			b.variantPID, b.variantName = s.ID, s.Name
			b.Logger.Printf("【步骤】预查型号完成（商品页，⏱ %.0f ms）: %s 编号=%s", time.Since(t).Seconds()*1000, s.Name, s.ID)
			return nil
		}
	}
	b.Logger.Printf("⚠️ 接口预查型号未拿到编号（status=%d blocked=%v err=%v），再试预查", s.Status, s.Blocked, err)
	b.prefetchVariant(2)
	return nil
}

func (b *buyer) login(ctx context.Context) error {
	var last error
	for i := 1; i <= 5; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if last = checkout.Login(b.main, b.Account.Email, b.Account.Password, b.Logger); last == nil {
			return nil
		}
		b.Logger.Printf("⚠️ 登录失败 (%d/5): %v", i, last)
		time.Sleep(3 * time.Second)
	}
	return fmt.Errorf("登录失败: %w", last)
}

func (b *buyer) prepareCheckout(ctx context.Context) error {
	var last error
	for i := 1; i <= 3; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if last = checkout.PrepareHonor(b.pay, b.want, b.Logger); last == nil {
			return nil
		}
		var other checkout.OtherModelError
		if errors.As(last, &other) {
			return errStop{other.Error()}
		}
		b.Logger.Printf("⚠️ 预结账失败 (%d/3): %v", i, last)
		time.Sleep(3 * time.Second)
	}
	return fmt.Errorf("预结账失败: %w", last)
}

func (b *buyer) onTarget() bool {
	return strings.Contains(b.main.URL(), "/"+b.Target.Product.Master+".html")
}

func (b *buyer) openProduct() error {
	// 多账号时不抢焦点；单账号也避免每次监控纠偏都把窗口顶到最前
	if err := b.main.Navigate(b.Target.Product.URL); err != nil {
		return err
	}
	checkout.WaitChallengeGone(b.main, 10, 3*time.Second)
	if b.main.IsChallenge() && !b.waitHuman("打开商品页") {
		return errors.New("商品页一直停在 Cloudflare 验证")
	}
	if !b.onTarget() {
		u := b.main.URL()
		if strings.Contains(u, "/zh_HK/home") {
			return errStop{fmt.Sprintf("所选商品页 %s 被跳转到了首页，该商品页可能已下架/暂未开放，请换一个商品", b.Target.Product.Master)}
		}
		return errStop{fmt.Sprintf("当前页面 %s 不是所选商品 %s", u, b.Target.Product.Master)}
	}
	b.Logger.Printf("✅ 已打开商品页 %s，目标: %s", b.Target.Product.Master, b.Target)
	return nil
}

// waitHuman 被 Cloudflare 拦住时提醒人去浏览器里点验证（不自动破解），通过后返回 true
func (b *buyer) waitHuman(reason string) bool {
	b.state("等待人工点 Cloudflare 验证")
	return checkout.WaitHuman(b.main, reason, b.Account.Email, b.Logger)
}

func (b *buyer) watch(ctx context.Context) error {
	var buyCh <-chan hub.Msg
	if b.Hub != nil {
		buyCh = b.Hub.Buy
	}
	period := config.CheckPeriod(b.Check10)
	next := time.NewTimer(0)
	defer next.Stop()
	var checkStart, batchStart time.Time
	checks, blocked := 0, 0
	lastRefresh := time.Now()
	b.state("监控中")
	b.Logger.Printf("开始监控 %s（设定每 %g 秒检查10次，每次间隔 %v，角色 %s；商品页每 %v 定时刷新）", b.Target, b.Check10, period, b.Role, config.PageRefreshEvery)

	for {
		select {
		case <-ctx.Done():
			return nil
		case m := <-buyCh:
			if m.Target != nil && !sameTarget(*m.Target, b.Target) {
				b.Logger.Printf("收到有货广播但机型不同（%s），本账号继续监控 %s", m.Name, b.Target)
				continue
			}
			if m.From != "" && strings.EqualFold(m.From, b.Account.Email) {
				continue // 自己上报的有货，本地已加购，忽略回声
			}
			if left := b.addCooldownLeft(); left > 0 {
				b.Logger.Printf("🔥 中心通知有货（%s），但加车冷却中还剩 %v，跳过", m.From, left.Round(time.Second))
				continue
			}
			b.Logger.Printf("🔥 中心服务器通知有货（%s 报告 %s），立即加购", m.From, m.Name)
			if done, err := b.buy(); done || err != nil {
				return err
			}
		case <-next.C:
			if b.Role == RoleBuyer && b.Hub != nil && b.Hub.Connected() {
				next.Reset(time.Second)
				continue
			}
			// 对齐 Python：监控期间必须停在商品页，否则加车易 429
			if !b.onTarget() {
				b.Logger.Printf("⚠️ 当前不是商品页（%s），重新打开…", b.main.URL())
				if err := b.openProduct(); err != nil {
					b.Logger.Printf("⚠️ 重新打开商品页失败: %v", err)
					next.Reset(2 * time.Second)
					continue
				}
				lastRefresh = time.Now()
			} else if time.Since(lastRefresh) >= config.PageRefreshEvery && b.addCooldownLeft() <= 0 {
				b.Logger.Printf("⏱ 定时刷新商品主页（每 %v）", config.PageRefreshEvery)
				if err := b.openProduct(); err != nil {
					b.Logger.Printf("⚠️ 定时刷新商品页失败: %v", err)
				} else {
					lastRefresh = time.Now()
					b.Logger.Printf("✅ 商品主页已刷新")
				}
			}
			checkStart = time.Now()
			if checks > 0 && checks%10 == 0 {
				b.Logger.Printf("已查 %d 次（最近10次用时 %.1f 秒，设定 %g 秒）", checks, checkStart.Sub(batchStart).Seconds(), b.Check10)
			}
			if checks%10 == 0 {
				batchStart = checkStart
			}
			s, err := api.CheckStock(b.main, b.Target)
			checks++
			// 加车刚被 CF/限流拦过：放慢查库存，少打接口，避免冷却一结束又立刻 429
			tick := period
			if b.addCooldownLeft() > 0 {
				if tick < 5*time.Second {
					tick = 5 * time.Second
				}
				tick *= 2
			}
			next.Reset(max(0, time.Until(checkStart.Add(tick))))
			// 加车限流冷却期间不要保活结账页（会额外打接口，限流更久）
			if checks%config.PayKeepAliveEvery == 0 && b.addCooldownLeft() <= 0 {
				go b.keepPayAlive()
			}
			if err != nil || s.Status == 0 {
				b.Logger.Printf("⚠️ 库存查询异常: %v %s", err, s.Error)
				continue
			}
			if s.Blocked {
				blocked++
				b.Logger.Printf("⚠️ 库存查询被拦截 (HTTP %d)，第 %d 次", s.Status, blocked)
				// 与 Python 一致：只有页面真是验证页才等人点；接口 429 不整页刷新
				if b.main.IsChallenge() && !b.waitHuman("库存查询") {
					return errors.New("Cloudflare 验证未通过")
				}
				wait := config.BlockedBackoff
				if blocked >= 3 {
					wait = 15 * time.Second
				}
				time.Sleep(wait)
				continue
			}
			blocked = 0
			if s.InStock() {
				if left := b.addCooldownLeft(); left > 0 {
					if checks%20 == 1 {
						b.Logger.Printf("有货，加车冷却中还剩 %v（放慢查库存，不连发加车）", left.Round(time.Second))
					}
					// 状态栏最多约每 5 秒刷新一次，避免狂刷「冷却 Xs」
					if checks%4 == 1 {
						b.state(fmt.Sprintf("有货，加车冷却 %v（等 CF/限流解除）", left.Round(time.Second)))
					}
					continue
				}
				if s.ID != "" && b.variantPID == "" {
					b.variantPID, b.variantName = s.ID, s.Name
				}
				b.Logger.Printf("🔥 有货！%s (%s)", s.Name, s.ID)
				if b.Hub != nil {
					spec := Spec(b.Target)
					b.Hub.Send(hub.Msg{Type: hub.TypeStock, InStock: true, Variant: s.ID, Name: s.Name, Target: &spec})
				}
				if done, err := b.buy(); done || err != nil {
					return err
				}
				continue
			}
			if checks == 1 && (s.ColorSel != b.Target.Color || s.RomSel != b.Target.Storage) {
				b.Logger.Printf("⚠️ 库存接口当前选中 颜色=%s 容量=%s，与所选 颜色=%s 容量=%s 不同（无货时可能如此；加购前会再严格核对）", s.ColorSel, s.RomSel, b.Target.Color, b.Target.Storage)
			}
			if checks%20 == 1 {
				b.Logger.Printf("暂无货（%s，颜色=%s 容量=%s，已查 %d 次）", s.Name, s.ColorSel, s.RomSel, checks)
				b.state(fmt.Sprintf("监控中，已查 %d 次", checks))
			}
		}
	}
}

func (b *buyer) keepPayAlive() {
	if !b.payMu.TryLock() {
		return
	}
	defer b.payMu.Unlock()
	checkout.EnsurePayTab(b.pay, b.Logger)
}

// buy 返回 done=true 表示已下单成功；err 非 nil 表示需停止
func (b *buyer) buy() (bool, error) {
	if b.DryRun {
		return false, errStop{"测试模式：已确认有货，未加购未下单"}
	}
	if left := b.addCooldownLeft(); left > 0 {
		b.Logger.Printf("⚠️ 加车冷却中还剩 %v，本次不加购", left.Round(time.Second))
		return false, nil
	}
	b.state("加购中")
	foundAt := time.Now()
	name, pid, err := b.addPhone()
	if err != nil {
		var stop errStop
		if errors.As(err, &stop) {
			return false, err
		}
		b.Logger.Printf("⚠️ 加购失败: %v", err)
		b.state("监控中")
		return false, nil
	}
	b.Logger.Printf("⏱【口径】发现有货到加车 %.2f 秒（%s variant=%s×%d）", time.Since(foundAt).Seconds(), name, pid, config.OrderQuantity)
	b.addBlockN, b.addRetryAt = 0, time.Time{}

	b.state("提交订单中")
	b.payMu.Lock()
	payURL, amount, err := checkout.SubmitOrder(b.pay, b.Logger, func(u string) {
		b.Logger.Printf("⏱【口径】发现有货到结算(支付地址) %.2f 秒", time.Since(foundAt).Seconds())
		b.earlyAlert()
		_ = u
	})
	b.payMu.Unlock()
	if err != nil {
		b.report(false, name, "", "", "已加购但提交订单失败: "+err.Error())
		return false, errStop{"已加入购物车但提交订单失败，请在浏览器里手动结账: " + err.Error()}
	}
	if amount != "" {
		b.Logger.Printf("⏱【口径】发现有货到金额 %.2f 秒（%s）", time.Since(foundAt).Seconds(), amount)
	}
	b.Logger.Printf("⏱【口径】发现有货到支付页 %.2f 秒", time.Since(foundAt).Seconds())
	b.success(name, payURL, amount)
	return true, nil
}

// scavenge 捡漏：不查库存，反复打开结账页并提交（购物车里应已有要买的货）
func (b *buyer) scavenge(ctx context.Context) error {
	b.state("捡漏中")
	b.Logger.Printf("捡漏模式：跳过库存，每 %v 轮询结账页并提交", config.ScavengeInterval)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		b.payMu.Lock()
		errOpen := checkout.OpenCheckoutPage(b.pay, b.Logger)
		var payURL, amount string
		var err error
		if errOpen == nil {
			round := time.Now()
			payURL, amount, err = checkout.SubmitOrder(b.pay, b.Logger, func(string) {
				b.Logger.Printf("⏱【口径】本轮提交到结算 %.2f 秒", time.Since(round).Seconds())
				b.earlyAlert()
			})
		}
		b.payMu.Unlock()
		if errOpen != nil {
			b.Logger.Printf("⚠️ 捡漏打开结账页失败: %v", errOpen)
		} else if err == nil && (payURL != "" || strings.HasPrefix(b.pay.URL(), config.PaymentURLPrefix)) {
			if payURL == "" {
				payURL = b.pay.URL()
			}
			b.success("捡漏订单", payURL, amount)
			return nil
		} else if err != nil {
			b.Logger.Printf("⚠️ 捡漏本轮提交失败: %v", err)
		} else {
			b.Logger.Printf("⚠️ 捡漏本轮未到支付页")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(config.ScavengeInterval):
		}
	}
}

func (b *buyer) earlyAlert() {
	if b.alerted.Swap(true) {
		return
	}
	b.pay.BringToFront()
	go notify.PlaySound(filepath.Join(config.AppDir(), "y1871.wav"), 3)
}

func (b *buyer) prefetchVariant(attempts int) {
	for i := 1; i <= attempts; i++ {
		s, err := api.CheckStock(b.main, b.Target)
		if err != nil || s.Status != 200 || s.Blocked || s.ID == "" {
			b.Logger.Printf("⚠️ 预查型号失败 (%d/%d): err=%v status=%d", i, attempts, err, s.Status)
			continue
		}
		b.variantPID, b.variantName = s.ID, s.Name
		b.Logger.Printf("【步骤】预查型号完成: %s 编号=%s，有货后直接加车", s.Name, s.ID)
		return
	}
}

func (b *buyer) addCooldownLeft() time.Duration {
	if b.addRetryAt.IsZero() {
		return 0
	}
	return time.Until(b.addRetryAt)
}

func looksLikeCF(head string) bool {
	h := strings.ToLower(head)
	return strings.Contains(h, "just a moment") || strings.Contains(h, "cf-browser-verification") ||
		strings.Contains(h, "challenge-platform") || strings.Contains(h, "checking your browser")
}

func (b *buyer) noteAddBlocked() {
	b.addBlockN++
	// 常备货 + 接口已 429：短冷却（2/4/8s）只会连打加重封锁。直接按分钟级退避。
	wait := []time.Duration{60 * time.Second, 120 * time.Second, 180 * time.Second, 300 * time.Second}
	i := b.addBlockN - 1
	if i >= len(wait) {
		i = len(wait) - 1
	}
	b.addRetryAt = time.Now().Add(wait[i])
	b.Logger.Printf("⚠️ 加车接口限流（连续第 %d 次），%v 后再试；页面无验证时不重开商品页（与 Python 一致）", b.addBlockN, wait[i])
	b.state(fmt.Sprintf("加车接口限流，%v 后重试", wait[i]))
}

// handleAddBlocked 返回值：
//
//	nil            → 人机已过，调用方应再试 API
//	errRateLimited → 页面无验证，接口限流（尚未记冷却；调用方可先试页面点击）
//	其他 error     → 人机失败等，已记冷却
var errRateLimited = errors.New("add rate limited")

func (b *buyer) handleAddBlocked(status int, head, where string) error {
	if b.main.IsChallenge() {
		b.Logger.Printf("⚠️ %s 被拦且页面是验证页，等待人机…", where)
		if !b.waitHuman(where) {
			b.noteAddBlocked()
			return errors.New("Cloudflare 验证未通过")
		}
		return nil
	}
	if looksLikeCF(head) {
		b.Logger.Printf("⚠️ %s 返回 Just a moment，但页面没有验证框：是加车接口限流（与 Python 一致），不重开商品页", where)
	} else {
		b.Logger.Printf("⚠️ %s 被拦 status=%d（页面无验证框）", where, status)
	}
	return errRateLimited
}

// ensureProductPage 加车前尽量停在商品页，Referer/会话更接近人手点击，降低无页加车被 429。
func (b *buyer) ensureProductPage() {
	if b.onTarget() {
		return
	}
	b.Logger.Printf("加车前打开商品页（当前 %s）…", b.main.URL())
	if err := b.openProduct(); err != nil {
		b.Logger.Printf("⚠️ 打开商品页失败，仍尝试接口加车: %v", err)
	}
}

func (b *buyer) finishPageAdd() (name, pid string, err error) {
	b.Logger.Printf("⚠️ 回退到页面点击加车（对齐 Python）")
	pr, pe := api.AddViaPageClick(b.main, b.Target, config.OrderQuantity)
	if pe != nil {
		return "", "", pe
	}
	if pr.Blocked {
		b.noteAddBlocked()
		return "", "", fmt.Errorf("页面加车被拦 status=%d", pr.Status)
	}
	if !pr.OK {
		if pr.Error != "" {
			return "", "", fmt.Errorf("页面加车失败: %s", pr.Error)
		}
		return "", "", fmt.Errorf("页面加车失败 status=%d", pr.Status)
	}
	b.Logger.Printf("✅ 页面点击加车成功")
	name = b.variantName
	pid = b.variantPID
	if name == "" {
		name = b.Target.String()
	}
	if pid == "" {
		pid = b.Target.Product.Master
	}
	return name, pid, nil
}

// addPhone 对齐旧 Python：API 直加 → 两步核对 → 页面点击兜底。
func (b *buyer) addPhone() (name, pid string, err error) {
	b.ensureProductPage()
	if b.variantPID != "" {
		t0 := time.Now()
		b.Logger.Printf("【步骤】有货，直接加车 %s 编号=%s 数量=%d", b.variantName, b.variantPID, config.OrderQuantity)
		r, e := api.AddPID(b.main, b.variantPID, config.OrderQuantity)
		b.Logger.Printf("⏱ 加车用时 %.0f 毫秒，status=%d blocked=%v head=%q", time.Since(t0).Seconds()*1000, r.Status, r.Blocked, r.Head)
		if e == nil && r.Blocked {
			if err := b.handleAddBlocked(r.Status, r.Head, "API加购"); err != nil {
				if errors.Is(err, errRateLimited) {
					name, pid, e2 := b.finishPageAdd()
					if e2 == nil {
						return name, pid, nil
					}
					if b.addCooldownLeft() <= 0 {
						b.noteAddBlocked()
					}
					return "", "", e2
				}
				return "", "", err
			}
			r, e = api.AddPID(b.main, b.variantPID, config.OrderQuantity)
			b.Logger.Printf("⏱ 人机通过后重试加车 status=%d blocked=%v", r.Status, r.Blocked)
			if e == nil && r.Blocked {
				return b.finishPageAdd()
			}
		}
		if e == nil && !r.Blocked && r.Status == 200 && r.JSONError == "" && r.Quota == "" {
			items := r.Names()
			if !r.HasCart {
				if mini, me := api.MiniCart(b.main); me == nil && mini.Status == 200 {
					items = mini.Names()
				}
			}
			if phoneInCart(items, b.want) || r.HasCart || r.Total > 0 {
				return b.variantName, b.variantPID, nil
			}
			b.Logger.Printf("⚠️ 直接加车返回成功但购物车未见手机，改两步加购")
		} else if r.Blocked {
			return b.finishPageAdd()
		} else if r.Quota != "" || strings.Contains(r.JSONError, "僅限購買") || strings.Contains(r.JSONError, "仅限购买") {
			return "", "", errStop{"限购: " + r.Quota + r.JSONError}
		} else {
			b.Logger.Printf("⚠️ 直接加车失败，改两步加购: %+v", r)
		}
	}
	r, e := api.AddToCart(b.main, b.Target)
	if e == nil {
		js, _ := json.Marshal(r)
		b.Logger.Printf("API加购响应: %.300s", js)
	}
	if e == nil && r.Blocked() {
		if err := b.handleAddBlocked(r.Status, r.Head, "两步API加购"); err != nil {
			if errors.Is(err, errRateLimited) {
				name, pid, e2 := b.finishPageAdd()
				if e2 == nil {
					return name, pid, nil
				}
				if b.addCooldownLeft() <= 0 {
					b.noteAddBlocked()
				}
				return "", "", e2
			}
			return "", "", err
		}
		r, e = api.AddToCart(b.main, b.Target)
		if e == nil && r.Blocked() {
			return b.finishPageAdd()
		}
	}
	if e == nil && r.OK() {
		return r.Name, r.PID, nil
	}
	if e == nil {
		switch r.Step {
		case "model_mismatch":
			return "", "", errStop{fmt.Sprintf("站点返回机型 %s 与所选 %s 不一致，未加购", r.Name, b.Target.Product.Name)}
		case "mismatch":
			if b.variantPID != "" {
				r2, e2 := api.AddPID(b.main, b.variantPID, config.OrderQuantity)
				if e2 == nil && r2.Status == 200 && !r2.Blocked && r2.JSONError == "" {
					return b.variantName, b.variantPID, nil
				}
			}
			return "", "", errStop{fmt.Sprintf("站点返回规格 %v (%s) 与所选 颜色=%s 容量=%s 不一致，未加购", r.Selected, r.Name, b.Target.Color, b.Target.Storage)}
		}
	}
	return b.finishPageAdd()
}

func phoneInCart(items []string, want string) bool {
	for _, it := range items {
		if m := config.PhoneModel(it); m != "" && m == want {
			return true
		}
	}
	return false
}

func (b *buyer) success(name, payURL, amount string) {
	amt := amount
	if amt == "" {
		amt = "（浏览器内查看）"
	}
	b.Logger.Printf("🎉🎉🎉 抢购成功！%s 金额 %s，请尽快在浏览器里完成支付", name, amt)
	b.pay.BringToFront()
	if !b.alerted.Swap(true) {
		notify.PlaySound(filepath.Join(config.AppDir(), "y1871.wav"), 3)
	}
	b.state("抢购成功，等待支付")
	if b.Auth != nil {
		go func() {
			if err := b.Auth.ReportOrderSuccess(b.mailBody(name, amount, payURL)); err != nil {
				b.Logger.Printf("⚠️ 统计上报失败: %v", err)
			}
		}()
	}
	b.report(true, name, payURL, amount, "")
}

func (b *buyer) mailBody(name, amount, payURL string) string {
	return fmt.Sprintf("账户名: %s\n商品类型: %s\n站点商品名: %s\n颜色: %s\nrom型号: %s\n数量: %d\n总金额: %s\n支付链接: %s\n时间: %s\n",
		b.Account.Email, b.Target.Product.Name, name, b.Target.ColorName(), b.Target.StorageName(),
		config.OrderQuantity, amount, payURL, time.Now().Format("2006-01-02 15:04:05"))
}

// report 结果交给中心服务器（中心统一发邮件）；中心不在线时本地发
func (b *buyer) report(ok bool, name, payURL, amount, detail string) {
	subject := "抢购成功通知"
	body := b.mailBody(name, amount, payURL)
	if b.Hub != nil && b.Hub.Send(hub.Msg{
		Type: hub.TypeResult, OK: ok, Name: name, PaymentURL: payURL, Amount: amount, Detail: detail,
		Subject: subject, Body: body,
	}) {
		if ok {
			b.Logger.Printf("已上报中心服务器，由中心发送成功邮件")
		}
		return
	}
	if !ok {
		return
	}
	if b.Mailer == nil {
		b.Logger.Printf("⚠️ 未配置 smtp.json，无法发送邮件")
		return
	}
	go func() {
		if failed := b.Mailer.SendAll(config.NotifyEmails, subject, body); len(failed) > 0 {
			b.Logger.Printf("⚠️ 以下邮箱多轮重试仍失败: %s", strings.Join(failed, ", "))
		} else {
			b.Logger.Printf("📧 成功邮件已全部发出")
		}
	}()
}

// profileName 同一邮箱复用同一 Chrome 配置目录，便于保留 Cloudflare 放行 Cookie。
func profileName(email string, index int) string {
	e := strings.ToLower(strings.TrimSpace(email))
	var b strings.Builder
	for _, r := range e {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '@', r == '.', r == '+', r == '-', r == '_':
			b.WriteByte('_')
		}
	}
	s := b.String()
	if s == "" {
		return fmt.Sprintf("acct_%d", index)
	}
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

// LogFile 打开 AppDir 下的日志文件
func LogFile(name string) *os.File {
	f, err := os.OpenFile(filepath.Join(config.AppDir(), name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil
	}
	return f
}
