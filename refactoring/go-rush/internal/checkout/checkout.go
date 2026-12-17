// Package checkout 登录与第二个 tab 的预结账（HONOR 小件 → 结账 → 信用卡 → 同意条款 → 只差提交订单），
// 选择器与等待时间沿用 csl0253/rush_buy.py 旧逻辑。
package checkout

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"eshop/go-rush/internal/api"
	"eshop/go-rush/internal/browser"
	"eshop/go-rush/internal/config"
)

const (
	cookieModal     = "#consent-tracking.show"
	cookieButton    = "#consent-tracking button.cookie-btn"
	cookieButtonAlt = "#consent-tracking button[data-dismiss='modal']"
	emailSwitchBtn  = "xpath://*[@id='maincontent']/div/div/div[1]/div/div[1]/div/form/button"
	emailSwitchAlt  = "button.login-email-btn"
	emailInput      = "input[type=email]"
	passwordInput   = `input[name="dwfrm_cim_emailLogin_password"]`
	loginSubmit     = "button.btn.btn-block.btn-primary.js-action"

	agreeTerms     = "xpath://*[@id='agreeterms']"
	cardRadio      = `input[name="paymentmethod"][value="CARD"]`
	placeOrder     = "xpath://*[@id='place-order']"
	paymentAmount  = "label.text-white[for='amount']"
	defaultElemTTL = 10 * time.Second
)

// WaitChallengeGone 等 Cloudflare 自动放行（tries 次，每次 interval）
func WaitChallengeGone(tab *browser.Tab, tries int, interval time.Duration) bool {
	for i := 0; i < tries; i++ {
		if !tab.IsChallenge() {
			return true
		}
		time.Sleep(interval)
	}
	return !tab.IsChallenge()
}

// WaitHuman 被 Cloudflare 拦住时：先再等一阵自动放行（对齐旧版），仍不行再提示人手点（不破解控件）。
func WaitHuman(tab *browser.Tab, reason, email string, lg *log.Logger) bool {
	lg.Printf("⏳ Cloudflare（%s）标题=%q，先等自动放行…", reason, tab.Title())
	if WaitChallengeGone(tab, int(config.CFAutoWait/time.Second/3), 3*time.Second) {
		lg.Printf("✅ 验证已自动通过，继续（%s）", tab.PageInfo())
		return true
	}
	lg.Printf("⚠️ 自动放行未过（%s），请到账号 %s 的 Chrome 窗口点击验证", reason, email)
	fmt.Println("\n" + strings.Repeat("=", 56))
	fmt.Printf("⚠️ 账号 %s 人机未自动通过（%s）\n", email, reason)
	fmt.Println("请到该账号自己的 Chrome 窗口里点击验证（多账号时窗口并排，勿点错）")
	fmt.Printf("通过后程序会自动继续（最长等 %v）\n", config.CFWaitTimeout)
	fmt.Println(strings.Repeat("=", 56) + "\n")
	// 多账号时不要 BringToFront：会把别的窗口盖住，第二个账号勾选框点不到。
	deadline := time.Now().Add(config.CFWaitTimeout)
	for time.Now().Before(deadline) {
		if !tab.IsChallenge() {
			lg.Printf("✅ 验证已通过，继续（%s）", tab.PageInfo())
			return true
		}
		time.Sleep(2 * time.Second)
	}
	lg.Printf("❌ 等待人工验证超时（%s）", tab.PageInfo())
	return false
}

func loginFormReady(tab *browser.Tab) bool {
	u := tab.URL()
	if strings.Contains(u, "Account-Show") {
		return true
	}
	return tab.Exists(emailInput) || tab.Exists(emailSwitchBtn) || tab.Exists(emailSwitchAlt) || tab.Exists(passwordInput)
}

func dismissCookie(tab *browser.Tab, lg *log.Logger) {
	if !tab.WaitFor(cookieModal, 8*time.Second) {
		return
	}
	for _, sel := range []string{cookieButton, cookieButtonAlt} {
		if err := tab.Click(sel, 2*time.Second); err == nil {
			lg.Printf("已点击 cookies 弹窗关闭按钮")
			time.Sleep(time.Second)
			break
		}
	}
	if tab.Exists(cookieModal) {
		_ = tab.Eval(`(() => { const b = document.querySelector('#consent-tracking button.cookie-btn'); if (b) b.click(); return !!b; })()`, nil, 3*time.Second)
		lg.Printf("cookies 弹窗仍在，已用 JS 再点一次")
	}
}

func dismissDialogs(tab *browser.Tab) {
	_ = tab.Eval(`(() => {
  // 关掉挡在登录表单前面的通用弹窗（保留 cookies 弹窗给专门逻辑处理）
  for (const b of document.querySelectorAll('.modal.show button, .modal.show [data-dismiss="modal"], .modal.show .close')) {
    const t = (b.innerText || b.getAttribute('aria-label') || '').trim();
    if (t === '×' || t === 'x' || t === 'X' || t === '取消' || /close/i.test(t)) { b.click(); }
  }
  return true;
})()`, nil, 3*time.Second)
}

// clickEmailSwitch 切到邮箱登录。不要优先点登录表单里的 button——那个经常是「获取验证码」。
func clickEmailSwitch(tab *browser.Tab, lg *log.Logger) {
	lg.Printf("查找邮箱登录切换按钮...")
	dismissDialogs(tab)
	var clicked bool
	_ = tab.Eval(`(() => {
  const vis = el => !!(el && (el.offsetParent || el.getClientRects().length));
  const list = [...document.querySelectorAll('button.login-email-btn')];
  const el = list.find(vis) || list[0];
  if (!el) return false;
  el.click();
  return true;
})()`, &clicked, 3*time.Second)
	if clicked {
		lg.Printf("已点击邮箱登录切换按钮（%s）", emailSwitchAlt)
		return
	}
	if err := tab.Click(emailSwitchAlt, 3*time.Second); err == nil {
		lg.Printf("已点击邮箱登录切换按钮（%s）", emailSwitchAlt)
		return
	}
	var how string
	_ = tab.Eval(`(() => {
  const nodes = [...document.querySelectorAll('button, a, [role=button], span, div')];
  const score = el => {
    const t = ((el.innerText || el.textContent || '') + ' ' + (el.className || '') + ' ' + (el.id || '')).toLowerCase();
    if (/login-email|email-login|電郵登入|电邮登录|使用電郵|使用电邮|use email/.test(t)) return 2;
    if (/電郵|电邮|email/.test(t) && !/電話|电话|phone|sms|驗證碼|验证码/.test(t)) return 1;
    return 0;
  };
  let best = null, bestScore = 0;
  for (const el of nodes) {
    const s = score(el);
    if (s > bestScore) { best = el; bestScore = s; }
  }
  if (!best) return '';
  best.scrollIntoView({block: 'center'});
  best.click();
  return (best.innerText || best.className || '').replace(/\s+/g, ' ').slice(0, 40);
})()`, &how, 5*time.Second)
	if how != "" {
		lg.Printf("已点击邮箱登录切换（%q）", how)
		return
	}
	// 最后才试旧 xpath（有可能点到手机登录表单按钮）
	if err := tab.Click(emailSwitchBtn, 3*time.Second); err == nil {
		lg.Printf("已点击邮箱登录切换按钮（旧 xpath，可能不准确）")
		return
	}
	lg.Printf("未找到邮箱登录切换按钮，直接找输入框")
}

func waitEmailInput(tab *browser.Tab, lg *log.Logger, maxWait time.Duration) bool {
	lg.Printf("等待邮箱输入框出现...")
	deadline := time.Now().Add(maxWait)
	nextClick := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if tab.Exists(emailInput) {
			return true
		}
		if time.Now().After(nextClick) {
			lg.Printf("邮箱输入框还没出来，再点一次切换...（%s）", tab.PageInfo())
			dismissDialogs(tab)
			clickEmailSwitch(tab, lg)
			nextClick = time.Now().Add(8 * time.Second)
		}
		time.Sleep(300 * time.Millisecond)
	}
	return false
}

// Login 打开登录页，邮箱登录。已登录直接返回 nil。流程对齐 csl0253/rush_buy.py login()。
func Login(tab *browser.Tab, email, password string, lg *log.Logger) error {
	u := tab.URL()
	if strings.Contains(u, "Account-Show") {
		lg.Printf("✅ 已是登录状态")
		return nil
	}
	if !strings.Contains(u, "Login-Show") {
		lg.Printf("打开登录页...")
		if err := tab.Navigate(config.LoginPage); err != nil {
			return err
		}
	} else {
		lg.Printf("已在登录页，不再重新打开（避免再次触发 Cloudflare）")
	}

	// 只有真的是 Cloudflare 验证页才等人点；表单还没出来不算被拦
	if tab.IsChallenge() {
		lg.Printf("登录页是 Cloudflare 验证（%s），先等自动放行", tab.PageInfo())
		// WaitHuman 内部会先自动等再提示人手点
		if !WaitHuman(tab, "登录页", email, lg) || tab.IsChallenge() {
			return fmt.Errorf("登录页一直停在 Cloudflare 验证（%s）", tab.PageInfo())
		}
	}
	time.Sleep(time.Second)
	if strings.Contains(tab.URL(), "Account-Show") {
		lg.Printf("✅ 已是登录状态")
		return nil
	}

	var apiErr error
	for i := 1; i <= 2; i++ {
		apiErr = loginByAPI(tab, email, password, lg)
		if apiErr == nil {
			return nil
		}
		lg.Printf("⚠️ 接口登录未成功 (%d/2): %v", i, apiErr)
		time.Sleep(2 * time.Second)
	}
	lg.Printf("改点页面登录")

	dismissCookie(tab, lg)
	clickEmailSwitch(tab, lg)
	if !waitEmailInput(tab, lg, 60*time.Second) {
		return fmt.Errorf("等待邮箱输入框超时（%s）", tab.PageInfo())
	}
	if err := setNamedInput(tab, "dwfrm_cim_emailLogin_email", email); err != nil {
		return err
	}
	lg.Printf("已输入邮箱: %s", email)
	time.Sleep(time.Second)
	if err := setNamedInput(tab, "dwfrm_cim_emailLogin_password", password); err != nil {
		return err
	}
	var same bool
	_ = tab.CallJS(`(email) => {
  const p = document.querySelector('input[name="dwfrm_cim_emailLogin_password"]');
  return !!(p && p.value === email);
}`, &same, 5*time.Second, email)
	if same || len(password) == len(email) && password == email {
		return fmt.Errorf("密码框里是邮箱地址（长度 %d），已停止，没有提交", len(email))
	}
	lg.Printf("已输入密码（长度 %d）", len(password))
	time.Sleep(500 * time.Millisecond)
	_ = tab.Eval(`(() => {
  const cb = document.querySelector('input.custom-control-input[type=checkbox]');
  if (!cb) return false;
  cb.scrollIntoView({block: 'center'});
  cb.checked = true;
  cb.dispatchEvent(new Event('change', {bubbles: true}));
  cb.dispatchEvent(new Event('click', {bubbles: true}));
  return cb.checked;
})()`, nil, 5*time.Second)
	time.Sleep(time.Second)
	if err := tab.Click(loginSubmit, defaultElemTTL); err != nil {
		return err
	}
	lg.Printf("已点击登录提交按钮")
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if tab.IsChallenge() {
			WaitChallengeGone(tab, 5, 2*time.Second)
		}
		u = tab.URL()
		if !strings.Contains(u, "Login-Show") && !strings.Contains(u, "CSRF-Fail") {
			lg.Printf("✅ 登录成功")
			return nil
		}
		time.Sleep(time.Second)
	}
	u = tab.URL()
	var errText string
	_ = tab.Eval(`(() => {
  const els = [...document.querySelectorAll('.alert, .error, .invalid-feedback, [role=alert], .form-error')];
  return els.map(e => (e.innerText||'').trim()).filter(Boolean).join(' | ').slice(0, 200);
})()`, &errText, 5*time.Second)
	if errText != "" {
		return fmt.Errorf("登录后仍在登录页: %s；页面提示: %s", u, errText)
	}
	return fmt.Errorf("登录后仍在登录页: %s（%s）", u, tab.PageInfo())
}

// setNamedInput 按 name 写入登录框。不用逐字按键，避免邮箱里的 + 被当成按键组合，也避免写进当前焦点所在的另一个框。
func setNamedInput(tab *browser.Tab, name, value string) error {
	var n int
	err := tab.CallJS(`(name, value) => {
  const el = document.querySelector('input[name="' + name + '"]');
  if (!el) return -1;
  el.autocomplete = 'off';
  const desc = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value');
  desc.set.call(el, value);
  el.dispatchEvent(new Event('input', {bubbles: true}));
  el.dispatchEvent(new Event('change', {bubbles: true}));
  return (el.value || '').length;
}`, &n, 8*time.Second, name, value)
	if err != nil {
		return err
	}
	if n != len(value) {
		return fmt.Errorf("输入框 %s 写入后长度是 %d，应为 %d", name, n, len(value))
	}
	return nil
}

// loginByAPI 人机验证通过后直接提交登录接口。密码只作为请求参数，不写入日志。
func loginByAPI(tab *browser.Tab, email, password string, lg *log.Logger) error {
	t := time.Now()
	r, err := api.SubmitLogin(tab, email, password)
	if err != nil {
		return err
	}
	if r.Error != "" {
		return errors.New(r.Error)
	}
	if r.Blocked {
		return fmt.Errorf("被拦截 status=%d", r.Status)
	}
	if !r.OK {
		if r.Message != "" {
			return fmt.Errorf("status=%d %s", r.Status, r.Message)
		}
		return fmt.Errorf("status=%d", r.Status)
	}
	lg.Printf("✅ 接口登录成功（⏱ %.0f ms）", time.Since(t).Seconds()*1000)
	return nil
}

func hasHonor(items []string) bool {
	for _, it := range items {
		if strings.Contains(strings.ToUpper(it), "HONOR") || strings.Contains(it, "耳机") || strings.Contains(it, "耳筒") {
			return true
		}
	}
	return false
}

// OtherModelError 购物车里有别的手机，不能和这次要买的一起下单。
type OtherModelError struct{ Name string }

func (e OtherModelError) Error() string {
	return fmt.Sprintf("购物车里已有其他机型「%s」，与所选不一致，请先清空购物车再运行", e.Name)
}

// PrepareHonor 全程接口：加耳机（从加车返回读购物车，不下载购物车页）→ 初始化结账 → 设信用卡。
// want 是所选手机的机型键（如 iphone18pro），用来发现购物车里的其他手机。
func PrepareHonor(tab *browser.Tab, want string, lg *log.Logger) error {
	t0 := time.Now()
	lg.Printf("【步骤】1/3 确认耳机 pid=%s", config.HonorPID)
	t := time.Now()
	var lines []api.CartLine
	mini, err := api.MiniCart(tab)
	if err != nil || mini.Status != 200 {
		lg.Printf("⚠️ 迷你购物车没读到（status=%d %s err=%v），改为直接加耳机（⏱ %.0f ms）", mini.Status, mini.Error, err, ms(t))
	} else {
		lines = mini.Items
		lg.Printf("迷你购物车: %s（⏱ %.0f ms）", formatLines(lines), ms(t))
	}
	if name := foreignPhone(namesOf(lines), want); name != "" {
		return OtherModelError{Name: name}
	}
	if honorUnits(honorLines(lines)) > 1 {
		lines = trimExtraHonor(tab, lines, lg)
		if n := honorUnits(honorLines(lines)); n > 1 {
			return fmt.Errorf("耳机仍有 %d 件，已停止，避免多下一只耳机", n)
		}
	}
	if !hasHonor(namesOf(lines)) {
		t = time.Now()
		// 对齐 Python：先开耳机页点按钮，失败再走 Cart-AddProduct 接口（少在监控前烧接口配额）
		lg.Printf("【步骤】打开耳机页并尝试页面加购 %s", config.HonorURL)
		if err := tab.Navigate(config.HonorURL); err != nil {
			lg.Printf("⚠️ 打开耳机页失败: %v，改接口加购", err)
		} else {
			WaitChallengeGone(tab, 8, 2*time.Second)
			dismissCookie(tab, lg)
			var clicked bool
			_ = tab.Eval(`(() => {
			  const btn = document.querySelector('button.add-to-cart[data-pid="2474761scol"]')
			    || document.querySelector('button.add-to-cart.btn.btn-primary');
			  if (!btn) return false;
			  btn.click();
			  return true;
			})()`, &clicked, 8*time.Second)
			if clicked {
				lg.Printf("✅ 已点击耳机加入购物车按钮")
				time.Sleep(2 * time.Second)
			} else {
				lg.Printf("⚠️ 耳机页没找到加购按钮，改接口加购")
			}
		}
		mini2, merr := api.MiniCart(tab)
		if merr == nil && mini2.Status == 200 && hasHonor(namesOf(mini2.Items)) {
			lines = mini2.Items
			lg.Printf("加耳机后购物车: %s（⏱ %.0f ms）", formatLines(lines), ms(t))
		} else {
			r, err := api.AddPID(tab, config.HonorPID, 1)
			if err != nil || r.Blocked || r.Status != 200 || r.JSONError != "" || r.Quota != "" {
				return fmt.Errorf("接口加耳机失败 status=%d blocked=%v err=%v json=%s quota=%s", r.Status, r.Blocked, err, r.JSONError, r.Quota)
			}
			lines = r.Items
			if len(lines) == 1 && r.Total > lines[0].Qty {
				lines[0].Qty = r.Total
			}
			if !r.HasCart {
				return errors.New("加耳机后返回里没有购物车")
			}
			lg.Printf("加耳机后购物车: %s（⏱ %.0f ms）", formatLines(lines), ms(t))
		}
		if honorUnits(honorLines(lines)) > 1 {
			lines = trimExtraHonor(tab, lines, lg)
			if n := honorUnits(honorLines(lines)); n > 1 {
				return fmt.Errorf("耳机仍有 %d 件，已停止，避免多下一只耳机", n)
			}
		}
		if !hasHonor(namesOf(lines)) {
			return errors.New("耳机没有加进购物车")
		}
		if name := foreignPhone(namesOf(lines), want); name != "" {
			return OtherModelError{Name: name}
		}
	} else {
		lg.Printf("购物车已有 1 件耳机，跳过加购")
	}

	lg.Printf("【步骤】2/3 接口初始化结账")
	t = time.Now()
	b, err := api.BeginCheckout(tab)
	if err != nil || b.Status == 0 {
		return fmt.Errorf("初始化结账失败: %v %s", err, b.Error)
	}
	if strings.Contains(b.URL, "Login-Show") {
		return fmt.Errorf("结账被踢回登录: %s", b.URL)
	}
	if b.Blocked {
		return fmt.Errorf("初始化结账被拦截 status=%d", b.Status)
	}
	if b.Status != 200 || !strings.Contains(b.URL, "Checkout-Begin") {
		return fmt.Errorf("初始化结账异常 status=%d url=%s", b.Status, b.URL)
	}
	lg.Printf("✅ 结账已初始化（⏱ %.0f ms）", ms(t))

	lg.Printf("【步骤】3/3 接口设置信用卡支付")
	t = time.Now()
	if _, err := api.SetPaymentMethod(tab, "CARD"); err != nil {
		lg.Printf("⚠️ %v，重试一次", err)
		if _, err := api.SetPaymentMethod(tab, "CARD"); err != nil {
			return fmt.Errorf("设置信用卡失败: %w", err)
		}
	}
	lg.Printf("✅ 已设置信用卡（⏱ %.0f ms）；同意条款随提交订单一起发送", ms(t))
	if err := OpenCheckoutPage(tab, lg); err != nil {
		lg.Printf("⚠️ 打开结账页失败（%v），下单后改为直接打开支付地址", err)
	}
	// 结算页已打开后立刻删掉耳机：查库存/加手机前购物车应为空，最终只下手机。
	if err := RemoveHonor(tab, lg); err != nil {
		return err
	}
	lg.Printf("✅ 预结账完成（耳机已删，只差加手机+提交，⏱ %.1f 秒）", time.Since(t0).Seconds())
	return nil
}

// RemoveHonor 从购物车去掉全部耳机行（结算会话已在加耳机时初始化过）。
func RemoveHonor(tab *browser.Tab, lg *log.Logger) error {
	t := time.Now()
	mini, err := api.MiniCart(tab)
	if err != nil || mini.Status != 200 {
		return fmt.Errorf("删耳机前读购物车失败 status=%d err=%v", mini.Status, err)
	}
	honor := honorLines(mini.Items)
	if len(honor) == 0 {
		lg.Printf("购物车已无耳机，跳过删除（⏱ %.0f ms）", ms(t))
		return nil
	}
	lg.Printf("【步骤】结算后删除耳机：%s", formatLines(honor))
	for _, it := range honor {
		if it.UUID == "" {
			return fmt.Errorf("耳机行缺少 uuid，无法删除: %s", it.Name)
		}
		var r api.SimpleAdd
		var remErr error
		for attempt := 1; attempt <= 2; attempt++ {
			r, remErr = api.RemoveLine(tab, it.ID, it.UUID)
			if remErr == nil && !r.Blocked && r.Status == 200 {
				break
			}
			lg.Printf("⚠️ 删除耳机失败（第 %d 次）status=%d err=%v %s", attempt, r.Status, remErr, oneLine(r.Head))
			if attempt == 1 {
				time.Sleep(time.Second)
			}
		}
		if remErr != nil || r.Blocked || r.Status != 200 {
			return fmt.Errorf("删除耳机失败 status=%d blocked=%v err=%v", r.Status, r.Blocked, remErr)
		}
	}
	again, e := api.MiniCart(tab)
	if e != nil || again.Status != 200 {
		lg.Printf("⚠️ 删耳机后复核购物车失败 status=%d err=%v（⏱ %.0f ms）", again.Status, e, ms(t))
		return nil
	}
	if left := honorLines(again.Items); len(left) > 0 {
		return fmt.Errorf("删耳机后仍剩: %s", formatLines(left))
	}
	lg.Printf("✅ 耳机已从购物车删除，当前: %s（⏱ %.0f ms）", formatLines(again.Items), ms(t))
	return nil
}

func ms(t time.Time) float64 { return time.Since(t).Seconds() * 1000 }

func isHonorLine(it api.CartLine) bool {
	return it.ID == config.HonorPID || hasHonor([]string{it.Name})
}

func namesOf(lines []api.CartLine) []string {
	out := make([]string, 0, len(lines))
	for _, it := range lines {
		out = append(out, it.Name)
	}
	return out
}

func formatLines(lines []api.CartLine) string {
	if len(lines) == 0 {
		return "空"
	}
	parts := make([]string, 0, len(lines))
	for _, it := range lines {
		q := it.Qty
		if q < 1 {
			q = 1
		}
		parts = append(parts, fmt.Sprintf("%s x%d", it.Name, q))
	}
	return strings.Join(parts, " | ")
}

func foreignPhone(items []string, want string) string {
	for _, it := range items {
		if m := config.PhoneModel(it); m != "" && want != "" && m != want {
			return it
		}
	}
	return ""
}

// trimExtraHonor 重复运行时加耳机可能变成 2 件，改回 1 件，避免多下一只耳机。
func trimExtraHonor(tab *browser.Tab, lines []api.CartLine, lg *log.Logger) []api.CartLine {
	honor := honorLines(lines)
	if honorUnits(honor) <= 1 {
		return lines
	}
	lg.Printf("购物车里耳机有 %d 件，改回 1 件", honorUnits(honor))
	if honor[0].Qty != 1 && honor[0].UUID != "" {
		var r api.SimpleAdd
		var err error
		for attempt := 1; attempt <= 2; attempt++ {
			r, err = api.SetLineQuantity(tab, honor[0].ID, honor[0].UUID, 1)
			if err == nil && !r.Blocked && r.Status == 200 {
				break
			}
			lg.Printf("⚠️ 改耳机数量失败（第 %d 次）status=%d err=%v %s", attempt, r.Status, err, oneLine(r.Head))
			if attempt == 1 {
				time.Sleep(time.Second)
			}
		}
		if again, e := api.MiniCart(tab); e == nil && again.Status == 200 {
			lines = again.Items
			honor = honorLines(lines)
		} else if r.HasCart {
			lines = r.Items
			honor = honorLines(lines)
		}
	}
	for len(honor) > 1 {
		extra := honor[len(honor)-1]
		r, err := api.RemoveLine(tab, extra.ID, extra.UUID)
		if err != nil || r.Blocked || r.Status != 200 {
			lg.Printf("⚠️ 去掉多余耳机失败 status=%d err=%v", r.Status, err)
			break
		}
		if r.HasCart {
			lines = r.Items
		}
		honor = honorLines(lines)
	}
	if n := honorUnits(honor); n > 1 {
		lg.Printf("⚠️ 耳机仍有 %d 件", n)
	}
	return lines
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 80 {
		s = s[:80]
	}
	if s == "" {
		return ""
	}
	return "head=" + s
}

func honorLines(lines []api.CartLine) []api.CartLine {
	var out []api.CartLine
	for _, it := range lines {
		if isHonorLine(it) {
			if it.Qty < 1 {
				it.Qty = 1
			}
			out = append(out, it)
		}
	}
	return out
}

func honorUnits(lines []api.CartLine) int {
	n := 0
	for _, it := range lines {
		n += it.Qty
	}
	return n
}

// openCheckoutPage 接口提交失败时才用：真正打开结账页，选信用卡并勾条款
func openCheckoutPage(tab *browser.Tab) error {
	if err := tab.Navigate(config.Site + config.CheckoutBegin + "?stage=payment"); err != nil {
		return err
	}
	if !tab.WaitFor(placeOrder, 20*time.Second) {
		return fmt.Errorf("结账页未出现提交按钮: %s", tab.URL())
	}
	if tab.WaitFor(cookieModal, time.Second) {
		_ = tab.Click(cookieButton, 2*time.Second)
	}
	_ = tab.Click(cardRadio, 5*time.Second)
	_ = tab.Eval(`(() => {
  const c = document.querySelector('input[name="paymentmethod"][value="CARD"]');
  if (c && !c.checked) { c.checked = true; c.dispatchEvent(new Event('change', {bubbles: true})); }
  const a = document.querySelector('#agreeterms');
  if (a && !a.checked) a.click();
  return true;
})()`, nil, 5*time.Second)
	return nil
}

// PayTabReady 付款标签是否仍停在可点提交的结账页（未被踢回登录）。
func PayTabReady(tab *browser.Tab) bool {
	if tab == nil {
		return false
	}
	u := tab.URL()
	if u == "" || strings.Contains(u, "Login-Show") {
		return false
	}
	return tab.Exists(placeOrder)
}

// OpenCheckoutPage 预结账后把付款标签停在真正的结账页上（发现有货前做，不占抢购时间）。
// 下单后要在这个页面里跳转支付页，和网站自己点「提交订单」一样。
func OpenCheckoutPage(tab *browser.Tab, lg *log.Logger) error {
	t := time.Now()
	if err := openCheckoutPage(tab); err != nil {
		return err
	}
	if strings.Contains(tab.URL(), "Login-Show") {
		return fmt.Errorf("结账页被踢回登录: %s", tab.URL())
	}
	lg.Printf("✅ 付款标签已停在结账页（⏱ %.0f ms，不占抢购时间）", ms(t))
	return nil
}

// EnsurePayTab 结账页丢了就重新打开（监控期保活；抢购瞬间由调用方串行调用）。
func EnsurePayTab(tab *browser.Tab, lg *log.Logger) {
	if PayTabReady(tab) {
		return
	}
	lg.Printf("⚠️ 结账页失效（%s），重新打开…", tab.URL())
	if err := OpenCheckoutPage(tab, lg); err != nil {
		lg.Printf("⚠️ 重新打开结账页失败: %v", err)
	}
}

// waitPaymentPage 先等到支付地址（就算到结算），再最多多等几秒读金额；不因金额卡住抢购成功。
// maxWait 为整段等待上限；wantAmountMax 为到支付地址后还愿为金额多等的时间（0=一到地址就返回）。
func waitPaymentPage(tab *browser.Tab, lg *log.Logger, t0 time.Time, maxWait, wantAmountMax time.Duration) (string, string, bool) {
	if maxWait <= 0 {
		maxWait = 20 * time.Second
	}
	deadline := time.Now().Add(maxWait)
	reloaded := false
	nextLog := time.Now().Add(2 * time.Second)
	var onPaySince time.Time
	var info struct {
		URL    string `json:"u"`
		State  string `json:"rs"`
		Title  string `json:"t"`
		Len    int    `json:"n"`
		Amount string `json:"a"`
	}
	for time.Now().Before(deadline) {
		_ = tab.Eval(`(() => {
  const a = document.querySelector("label.text-white[for='amount']");
  return {u: location.href, rs: document.readyState, t: document.title,
          n: ((document.body && document.body.innerText) || '').length,
          a: a ? (a.innerText || a.textContent || '').trim() : ''};
})()`, &info, 2*time.Second)
		onPay := strings.HasPrefix(info.URL, config.PaymentURLPrefix)
		if onPay {
			if onPaySince.IsZero() {
				onPaySince = time.Now()
				lg.Printf("✅ 已跳到支付页（⏱ 下单后 %.1f 秒）", time.Since(t0).Seconds())
			}
			if info.Amount != "" {
				lg.Printf("✅ 支付页已显示金额 %s（⏱ 下单后 %.1f 秒）", info.Amount, time.Since(t0).Seconds())
				return info.URL, info.Amount, true
			}
			if wantAmountMax == 0 || time.Since(onPaySince) >= wantAmountMax {
				if info.Amount == "" {
					lg.Printf("⚠️ 已到支付页，金额仍在加载，先提示用户去付（请看浏览器）")
				}
				return info.URL, info.Amount, true
			}
		}
		if time.Now().After(nextLog) {
			lg.Printf("等支付页 %.0fs：%s 状态=%s 标题=%q 正文=%d 字", time.Since(t0).Seconds(), strings.SplitN(info.URL, "?", 2)[0], info.State, info.Title, info.Len)
			nextLog = time.Now().Add(2 * time.Second)
		}
		if onPay && !reloaded && time.Since(t0) > 12*time.Second && info.Len == 0 {
			lg.Printf("⚠️ 支付页 12 秒仍空白，刷新一次")
			_ = tab.CallJS(`() => { location.reload(); return true; }`, nil, 3*time.Second)
			reloaded = true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return info.URL, "", strings.HasPrefix(info.URL, config.PaymentURLPrefix)
}

// placeByAPI 接口下单；JS 内拿到地址后立刻跳转。
func placeByAPI(tab *browser.Tab, lg *log.Logger, early func(string)) (payURL, amount string, ok bool, err error) {
	t0 := time.Now()
	r, err := api.PlaceOrder(tab)
	if err != nil {
		return "", "", false, err
	}
	if r.Blocked {
		return "", "", false, fmt.Errorf("PlaceOrder 被拦 status=%d", r.Status)
	}
	if r.Error {
		return "", "", false, fmt.Errorf("PlaceOrder 错误 type=%s msg=%s", r.ErrorType, r.Message)
	}
	u := r.PayURL()
	if u == "" {
		return "", "", false, errors.New("PlaceOrder 未返回支付地址")
	}
	lg.Printf("✅ PlaceOrder 成功并已跳转（⏱ %.0f ms）", ms(t0))
	if early != nil {
		early(u)
	}
	cur, amt, onPay := waitPaymentPage(tab, lg, t0, 12*time.Second, 3*time.Second)
	if !onPay {
		lg.Printf("⚠️ 浏览器地址尚未切到支付页，支付地址=%s", u)
		return u, "", true, nil
	}
	return cur, amt, true, nil
}

// refreshCheckoutSession 用接口重新初始化结账并设信用卡（不 Navigate、不点条款），
// 加车后购物车变了时比整页重进结账页快得多。
func refreshCheckoutSession(tab *browser.Tab, lg *log.Logger) error {
	t := time.Now()
	b, err := api.BeginCheckout(tab)
	if err != nil || b.Status == 0 {
		return fmt.Errorf("初始化结账失败: %v %s", err, b.Error)
	}
	if strings.Contains(b.URL, "Login-Show") {
		return fmt.Errorf("结账被踢回登录: %s", b.URL)
	}
	if b.Blocked {
		return fmt.Errorf("初始化结账被拦截 status=%d", b.Status)
	}
	if b.Status != 200 || !strings.Contains(b.URL, "Checkout-Begin") {
		return fmt.Errorf("初始化结账异常 status=%d url=%s", b.Status, b.URL)
	}
	if _, err := api.SetPaymentMethod(tab, "CARD"); err != nil {
		return fmt.Errorf("设置信用卡失败: %w", err)
	}
	lg.Printf("✅ 接口已刷新结账会话并设信用卡（⏱ %.0f ms，未重开页面）", ms(t))
	return nil
}

// SubmitOrder 有货加车后尽快 PlaceOrder。
// 优先：直接接口提交（预结账 tab 已在）→ 接口刷新结账会话再提交 → 整页打开结账（重选信用卡/条款）兜底。
// early 仅在已拿到支付地址时回调（置顶/响铃）。
func SubmitOrder(tab *browser.Tab, lg *log.Logger, early func(payURL string)) (payURL, amount string, err error) {
	t0 := time.Now()

	// 1) 预结账页还在：直接 PlaceOrder（对齐 Python：加车后立刻点提交，不重进结账页）
	if PayTabReady(tab) {
		lg.Printf("【步骤】加车后直接接口提交订单（不重开结账页）")
		u, amt, ok, apiErr := placeByAPI(tab, lg, early)
		if ok {
			lg.Printf("⏱ 直接提交成功（本步 %.0f ms）", ms(t0))
			return u, amt, nil
		}
		if apiErr != nil {
			lg.Printf("⚠️ 直接提交失败: %v，改接口刷新结账会话", apiErr)
		}
	} else {
		lg.Printf("⚠️ 结账页未就绪（%s），先接口刷新结账会话", tab.URL())
	}

	// 2) 轻量刷新会话（BeginCheckout + 设信用卡），仍不 Navigate、不点条款
	if err := refreshCheckoutSession(tab, lg); err != nil {
		lg.Printf("⚠️ 接口刷新结账失败: %v，改打开结账页", err)
	} else {
		u, amt, ok, apiErr := placeByAPI(tab, lg, early)
		if ok {
			lg.Printf("⏱ 刷新会话后提交成功（本步 %.0f ms）", ms(t0))
			return u, amt, nil
		}
		if apiErr != nil {
			lg.Printf("⚠️ 刷新会话后提交仍失败: %v，改打开结账页", apiErr)
		}
	}

	// 3) 兜底：整页进结账（才会重新点信用卡/条款）
	lg.Printf("⚠️ 兜底：重新打开结账页并提交")
	if err := openCheckoutPage(tab); err != nil {
		lg.Printf("⚠️ 打开结账页失败: %v，仍尝试接口/点击提交", err)
	} else {
		lg.Printf("✅ 已打开结账页（⏱ %.0f ms）", ms(t0))
	}

	u, amt, ok, apiErr := placeByAPI(tab, lg, early)
	if ok {
		return u, amt, nil
	}
	if apiErr != nil {
		lg.Printf("⚠️ 接口下单失败: %v，再点一次提交", apiErr)
	}

	if !tab.Exists(placeOrder) {
		if err := openCheckoutPage(tab); err != nil {
			return "", "", fmt.Errorf("提交订单失败且无法打开结账页: %w", err)
		}
	}
	if err := tab.Click(placeOrder, 5*time.Second); err != nil {
		return "", "", fmt.Errorf("未找到提交订单按钮: %w", err)
	}
	lg.Printf("✅ 已点击提交订单，等待支付页...")
	clickAt := time.Now()
	cur, amt2, onPay := waitPaymentPage(tab, lg, clickAt, 15*time.Second, 3*time.Second)
	if !onPay {
		return cur, "", errors.New("点提交后没有跳转到支付页")
	}
	if early != nil {
		early(cur)
	}
	return cur, amt2, nil
}
