// Package api 站内 SFCC 接口，全部通过页面内 fetch 调用（复用浏览器 Cookie / Cloudflare 凭证）
package api

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"eshop/go-rush/internal/browser"
	"eshop/go-rush/internal/config"
)

// Target 本次要买的机型规格（所有加购都只认这里的值）
type Target struct {
	Key     string
	Product config.Product
	Color   string
	Storage string
}

func (t Target) ColorName() string {
	if o, ok := config.FindByValue(t.Product.Colors, t.Color); ok {
		return o.Name
	}
	return t.Color
}

func (t Target) StorageName() string {
	if o, ok := config.FindByValue(config.StorageOptions, t.Storage); ok {
		return o.Name
	}
	return t.Storage
}

func (t Target) String() string {
	return t.Product.Name + " " + t.ColorName() + " " + t.StorageName()
}

// VariationURL Product-Variation 相对路径（dwvar_ 键里下划线写两次）
func (t Target) VariationURL() string {
	dw := config.DWKey(t.Product.Master)
	q := url.Values{}
	q.Set("pid", t.Product.Master)
	q.Set("quantity", "1")
	q.Set("source", "ajax")
	q.Set("offerPriceId", "online-price")
	q.Set("dwvar_"+dw+"_color", t.Color)
	q.Set("dwvar_"+dw+"_internal_storage_rom", t.Storage)
	return config.VariationAPI + "?" + q.Encode()
}

type Stock struct {
	Status     int    `json:"status"`
	Blocked    bool   `json:"blocked"`
	Head       string `json:"head"`
	Error      string `json:"error"`
	ID         string `json:"id"`
	Name       string `json:"name"`
	Selectable *bool  `json:"selectable"`
	ColorSel   string `json:"colorSel"`
	RomSel     string `json:"romSel"`
}

// InStock 所选颜色下所选容量可选即有货
func (s Stock) InStock() bool { return s.Selectable != nil && *s.Selectable }

const stockJS = `async (varUrl, wantRom) => {
  try {
    const r = await fetch(varUrl, {headers: {'X-Requested-With': 'XMLHttpRequest'}, credentials: 'same-origin'});
    const txt = await r.text();
    let d = null;
    try { d = JSON.parse(txt); } catch (e) {}
    if (!d || !d.product) {
      return {status: r.status, blocked: r.status === 403 || r.status === 429 || txt.includes('Just a moment'), head: txt.slice(0, 120)};
    }
    const p = d.product;
    let selectable = null, colorSel = '', romSel = '';
    for (const a of (p.variationAttributes || [])) {
      const id = a.attributeId || a.id;
      const sel = (a.values || []).find(x => x.selected);
      if (id === 'internal_storage_rom') {
        const v = (a.values || []).find(x => String(x.id) === String(wantRom));
        selectable = v ? !!v.selectable : null;
        romSel = sel ? String(sel.id) : '';
      }
      if (id === 'color') colorSel = sel ? String(sel.id) : '';
    }
    return {status: r.status, id: p.id || '', name: p.productName || '', selectable: selectable, colorSel: colorSel, romSel: romSel};
  } catch (e) {
    return {status: 0, error: String(e)};
  }
}`

// CheckStock 查一次库存
func CheckStock(tab *browser.Tab, t Target) (Stock, error) {
	var s Stock
	err := tab.CallJS(stockJS, &s, 30*time.Second, t.VariationURL(), t.Storage)
	return s, err
}

type AddResult struct {
	Step      string            `json:"step"`
	Status    int               `json:"status"`
	PID       string            `json:"pid"`
	Name      string            `json:"name"`
	Want      string            `json:"want"`
	Got       string            `json:"got"`
	Selected  map[string]string `json:"selected"`
	Available *bool             `json:"available"`
	Confirmed bool              `json:"confirmed"`
	JSONError string            `json:"jsonError"`
	Head      string            `json:"head"`
	Error     string            `json:"error"`
}

// Blocked 被 Cloudflare 拦截
func (r AddResult) Blocked() bool {
	return r.Status == 429 || r.Status == 403 || strings.Contains(r.Head, "<!DOCTYPE") || strings.Contains(r.Head, "Just a moment")
}

// OK 已确认加入购物车
func (r AddResult) OK() bool { return r.Step == "add" && r.Status == 200 && r.Confirmed }

// addJS 先查 Product-Variation 核对机型/颜色/容量与所选一致，一致才 POST Cart-AddProduct（与 rush_buy.py 相同）
const addJS = `async (varUrl, addUrl, qty, wantColor, wantRom, wantModel) => {
  try {
    const r1 = await fetch(varUrl, {headers: {'X-Requested-With': 'XMLHttpRequest'}, credentials: 'same-origin'});
    if (r1.status !== 200) return {step: 'variation', status: r1.status, head: (await r1.text()).slice(0, 150)};
    const d1 = await r1.json();
    const pid = d1.product && d1.product.id;
    const available = d1.product && d1.product.available;
    const name = d1.product && d1.product.productName;
    if (!pid) return {step: 'variation', status: 200, error: 'no pid in response'};
    if (!name) return {step: 'variation', status: 200, error: 'no product name'};
    const m = String(name).toLowerCase().replace(/\s+/g, '').match(/iphone(\d+)(promax|pro|plus|air)?/);
    const gotModel = m ? ('iphone' + m[1] + (m[2] || '')) : '';
    if (wantModel && gotModel !== wantModel) {
      return {step: 'model_mismatch', status: 200, pid: pid, name: name, want: wantModel, got: gotModel};
    }
    const selected = {};
    for (const attr of (d1.product.variationAttributes || [])) {
      const v = (attr.values || []).find(x => x.selected);
      selected[attr.attributeId || attr.id] = v ? String(v.id) : '';
    }
    if (selected.color !== String(wantColor) || selected.internal_storage_rom !== String(wantRom)) {
      return {step: 'mismatch', status: 200, pid: pid, name: name, selected: selected};
    }
    if (available === false) return {step: 'variation', status: 200, pid: pid, name: name, available: false};
    const r2 = await fetch(addUrl, {
      method: 'POST',
      credentials: 'include',
      headers: {'Content-Type': 'application/x-www-form-urlencoded; charset=UTF-8', 'X-Requested-With': 'XMLHttpRequest'},
      body: new URLSearchParams({pid: String(pid), quantity: String(qty), options: '[]'}).toString()
    });
    const txt = await r2.text();
    let j = null;
    try { j = JSON.parse(txt); } catch (e) {}
    if (r2.status !== 200 || !j) return {step: 'add', status: r2.status, pid: pid, head: txt.slice(0, 150)};
    if (j.error) return {step: 'add', status: 200, pid: pid, name: name, jsonError: JSON.stringify(j).slice(0, 200)};
    if (j.success === true || 'quantityTotal' in j || 'cart' in j) {
      return {step: 'add', status: 200, pid: pid, name: name, confirmed: true};
    }
    const rc = await fetch('/zh_HK/cart', {credentials: 'same-origin'});
    const cartHtml = await rc.text();
    return {step: 'add', status: 200, pid: pid, name: name, confirmed: cartHtml.includes(pid)};
  } catch (e) {
    return {step: 'exception', error: String(e)};
  }
}`

// AddToCart 核对规格后加购 config.OrderQuantity 台
func AddToCart(tab *browser.Tab, t Target) (AddResult, error) {
	var r AddResult
	want := config.PhoneModel(t.Product.Name)
	err := tab.CallJS(addJS, &r, 90*time.Second,
		t.VariationURL(), config.AddCartAPI, config.OrderQuantity, t.Color, t.Storage, want)
	return r, err
}

const cartJS = `async () => {
  const r = await fetch('/zh_HK/cart', {credentials: 'same-origin'});
  const html = await r.text();
  const doc = new DOMParser().parseFromString(html, 'text/html');
  return {status: r.status, items: [...doc.querySelectorAll('.line-item-name')].map(e => e.textContent.trim()).filter(Boolean)};
}`

// CartItems 购物车里的商品名
func CartItems(tab *browser.Tab) ([]string, int, error) {
	var r struct {
		Status int      `json:"status"`
		Items  []string `json:"items"`
	}
	err := tab.CallJS(cartJS, &r, 30*time.Second)
	return r.Items, r.Status, err
}

type CartLine struct {
	ID   string `json:"id"`
	UUID string `json:"uuid"`
	Name string `json:"name"`
	Qty  int    `json:"qty"`
}

type SimpleAdd struct {
	Status    int        `json:"status"`
	Head      string     `json:"head"`
	Error     string     `json:"error"`
	JSONError string     `json:"jsonError"`
	Quota     string     `json:"quota"`
	Blocked   bool       `json:"blocked"`
	HasCart   bool       `json:"hasCart"`
	Total     int        `json:"total"`
	Items     []CartLine `json:"items"`
}

// Names 加车响应里购物车各商品名
func (s SimpleAdd) Names() []string {
	out := make([]string, 0, len(s.Items))
	for _, it := range s.Items {
		out = append(out, it.Name)
	}
	return out
}

// addPIDJS 与 csl0253/rush_buy.py _add_pid_to_cart_via_api 对齐：
// 绝对 URL + credentials:include + URLSearchParams（options 编码为 %5B%5D）。
const addPIDJS = `async (addUrl, pid, qty) => {
  try {
    const r = await fetch(addUrl, {
      method: 'POST',
      credentials: 'include',
      headers: {'Content-Type': 'application/x-www-form-urlencoded; charset=UTF-8', 'X-Requested-With': 'XMLHttpRequest'},
      body: new URLSearchParams({pid: String(pid), quantity: String(qty), options: '[]'}).toString()
    });
    const txt = await r.text();
    const head = txt.slice(0, 150);
    if (r.status === 429 || r.status === 403 || txt.includes('Just a moment') || head.trim().startsWith('<')) {
      return {status: r.status, blocked: true, head: head};
    }
    let j = null; try { j = JSON.parse(txt); } catch (e) {}
    if (!j) return {status: r.status, head: head};
    if (j.error) return {status: 200, jsonError: JSON.stringify(j).slice(0, 200)};
    const quota = j.quotaErrMsgForPDP || j.quotaPopUpMsg || j.quotaRedirectUrl;
    if (quota && (typeof quota === 'string' ? quota : Object.keys(quota||{}).length)) {
      return {status: 200, quota: JSON.stringify(quota).slice(0, 200)};
    }
    const lineQty = x => {
      const q = x && x.quantity;
      if (q && typeof q === 'object') return Number(q.value || q.selected || 1) || 1;
      const n = Number(q);
      return n > 0 ? n : 1;
    };
    const c = j.cart && Array.isArray(j.cart.items) ? j.cart.items : null;
    return {status: r.status, hasCart: !!c, total: Number(j.quantityTotal || 0), items: (c || []).map(x => ({id: String(x.id || ''), uuid: String(x.uuid || ''), name: String(x.productName || ''), qty: lineQty(x)}))};
  } catch (e) { return {status: 0, error: String(e)}; }
}`

// AddPID 已知编号时直接加购（耳机 / 预查过的手机）
func AddPID(tab *browser.Tab, pid string, qty int) (SimpleAdd, error) {
	var r SimpleAdd
	err := tab.CallJS(addPIDJS, &r, 90*time.Second, config.AddCartAPI, pid, qty)
	return r, err
}

// PageAddResult 页面点击「加入购物车」的结果（旧 Python 兜底路径）
type PageAddResult struct {
	OK      bool   `json:"ok"`
	Status  int    `json:"status"`
	Error   string `json:"error"`
	Blocked bool   `json:"blocked"`
	Detail  string `json:"detail"`
}

// pageAddJS 对齐 rush_buy._add_to_cart_via_page_click：选颜色/容量、勾协议、设数量、点按钮。
const pageAddJS = `async (wantColor, wantRom, qty, master) => {
  const sleep = ms => new Promise(r => setTimeout(r, ms));
  const pick = (sel, id) => {
    const opt = document.querySelector('option[data-id="' + id + '"]')
      || [...document.querySelectorAll('select option')].find(o => String(o.value) === String(id) || String(o.dataset.id) === String(id));
    if (!opt) return false;
    const selEl = opt.closest('select');
    if (selEl) {
      selEl.value = opt.value;
      selEl.dispatchEvent(new Event('change', {bubbles: true}));
    } else {
      opt.click();
    }
    return true;
  };
  if (!pick('color', wantColor)) return {ok: false, error: 'no color ' + wantColor};
  await sleep(150);
  if (!pick('rom', wantRom)) return {ok: false, error: 'no rom ' + wantRom};
  await sleep(150);
  for (const lab of document.querySelectorAll('label[for^="detail_terms_"], label[for^="tnc_edd_"], label.js-tnc-expand')) {
    const id = lab.getAttribute('for');
    const inp = id ? document.getElementById(id) : lab.querySelector('input');
    if (inp && !inp.checked) lab.click();
  }
  const qtyInput = document.querySelector('input[type=number][inputmode=numeric], input.quantity-select, input[name*=quantity]');
  if (qtyInput) {
    qtyInput.focus();
    qtyInput.value = String(qty);
    qtyInput.dispatchEvent(new Event('input', {bubbles: true}));
    qtyInput.dispatchEvent(new Event('change', {bubbles: true}));
  }
  const btn = document.querySelector('button.add-to-cart.btn.btn-primary')
    || document.querySelector('button.add-to-cart')
    || [...document.querySelectorAll('button')].find(b => /加入購物車|加入购物车|Add to Cart/i.test(b.textContent || ''));
  if (!btn) return {ok: false, error: 'no add-to-cart button'};
  const bpid = (btn.getAttribute('data-pid') || '').toLowerCase();
  if (master && bpid && bpid !== String(master).toLowerCase()) {
    return {ok: false, error: 'button pid ' + bpid + ' != ' + master};
  }
  const p = new Promise(resolve => {
    const t = setTimeout(() => resolve({ok: false, error: 'timeout waiting Cart-AddProduct'}), 15000);
    const orig = window.fetch;
    window.fetch = function(input, init) {
      const url = typeof input === 'string' ? input : (input && input.url) || '';
      const ret = orig.apply(this, arguments);
      if (/Cart-AddProduct/i.test(url)) {
        ret.then(resp => {
          clearTimeout(t);
          window.fetch = orig;
          const st = resp.status;
          if (st === 429 || st === 403) {
            resolve({ok: false, blocked: true, status: st});
            return;
          }
          if (st === 200) {
            // 加车成功后站点常会整页刷新/跳转，白白多耗数秒；立刻停掉后续导航，把控制权还给结账
            try { window.stop(); } catch (e) {}
            try {
              const freeze = (e) => { e.preventDefault(); e.stopImmediatePropagation(); };
              window.addEventListener('beforeunload', freeze, true);
              setTimeout(() => window.removeEventListener('beforeunload', freeze, true), 2500);
            } catch (e) {}
            resolve({ok: true, status: 200});
            return;
          }
          resolve({ok: false, status: st, error: 'add status ' + st});
        }).catch(e => { clearTimeout(t); window.fetch = orig; resolve({ok: false, error: String(e)}); });
      }
      return ret;
    };
  });
  btn.scrollIntoView({block: 'center'});
  btn.click();
  return await p;
}`

// AddViaPageClick 页面点击加车（API 失败时的 Python 同款兜底）
func AddViaPageClick(tab *browser.Tab, t Target, qty int) (PageAddResult, error) {
	var r PageAddResult
	err := tab.CallJS(pageAddJS, &r, 30*time.Second, t.Color, t.Storage, qty, t.Product.Master)
	return r, err
}

const miniJS = `async (url) => {
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), 18000);
  try {
    const r = await fetch(url, {credentials: 'same-origin', signal: ctrl.signal});
    const html = await r.text();
    const doc = new DOMParser().parseFromString(html, 'text/html');
    const items = [...doc.querySelectorAll('input.quantity')].map(input => {
      const row = input.closest('.product-row') || document;
      const nameEl = row.querySelector('[data-name]') || row.querySelector('.fw-normal');
      const name = nameEl ? (nameEl.getAttribute('data-name') || nameEl.textContent || '') : '';
      return {
        id: input.getAttribute('data-pid') || '',
        uuid: input.getAttribute('data-uuid') || '',
        name: name.trim(),
        qty: Number(input.value || input.getAttribute('data-pre-select-qty') || 1) || 1
      };
    });
    return {status: r.status, hasCart: true, items};
  } catch (e) {
    return {status: 0, error: String(e)};
  } finally {
    clearTimeout(timer);
  }
}`

// MiniCart 读迷你购物车（约几 KB），不下载整页购物车。18 秒没回来就放弃这次，避免把整次抢购卡死。
func MiniCart(tab *browser.Tab) (SimpleAdd, error) {
	var r SimpleAdd
	err := tab.CallJS(miniJS, &r, 22*time.Second, config.MiniCartPath)
	return r, err
}

const lineJS = `async (url) => {
  try {
    const r = await fetch(url, {credentials: 'same-origin', headers: {'X-Requested-With': 'XMLHttpRequest'}});
    const txt = await r.text();
    if (r.status === 429 || r.status === 403 || txt.includes('Just a moment')) {
      return {status: r.status, blocked: true, head: txt.slice(0, 150)};
    }
    let j = null; try { j = JSON.parse(txt); } catch (e) {}
    if (!j) return {status: r.status, head: txt.slice(0, 150)};
    const lineQty = x => {
      const q = x && x.quantity;
      if (q && typeof q === 'object') return Number(q.value || q.selected || 1) || 1;
      const n = Number(q);
      return n > 0 ? n : 1;
    };
    const c = j.cart && Array.isArray(j.cart.items) ? j.cart.items : (j.items && Array.isArray(j.items) ? j.items : null);
    return {status: r.status, hasCart: !!c, total: Number(j.quantityTotal || 0), items: (c || []).map(x => ({id: String(x.id || ''), uuid: String(x.uuid || ''), name: String(x.productName || ''), qty: lineQty(x)}))};
  } catch (e) { return {status: 0, error: String(e)}; }
}`

func getLine(tab *browser.Tab, rawURL string) (SimpleAdd, error) {
	var r SimpleAdd
	err := tab.CallJS(lineJS, &r, 30*time.Second, rawURL)
	return r, err
}

// SetLineQuantity 把购物车里某一行改成指定数量。站点这个接口是 GET。
func SetLineQuantity(tab *browser.Tab, pid, uuid string, qty int) (SimpleAdd, error) {
	q := config.UpdateQtyPath + "?pid=" + url.QueryEscape(pid) + "&uuid=" + url.QueryEscape(uuid) + "&quantity=" + fmt.Sprint(qty)
	return getLine(tab, q)
}

// RemoveLine 从购物车去掉一行
func RemoveLine(tab *browser.Tab, pid, uuid string) (SimpleAdd, error) {
	q := config.RemoveLinePath + "?pid=" + url.QueryEscape(pid) + "&uuid=" + url.QueryEscape(uuid)
	return getLine(tab, q)
}

type LoginResult struct {
	Status  int    `json:"status"`
	OK      bool   `json:"ok"`
	Blocked bool   `json:"blocked"`
	Message string `json:"message"`
	Error   string `json:"error"`
}

const loginJS = `async (switchURL, submitURL, email, password) => {
  const fetchText = async (url, opts) => {
    const ctrl = new AbortController();
    const timer = setTimeout(() => ctrl.abort(), 18000);
    try {
      const r = await fetch(url, Object.assign({credentials: 'same-origin', signal: ctrl.signal}, opts || {}));
      return {status: r.status, txt: await r.text()};
    } finally {
      clearTimeout(timer);
    }
  };
  try {
    const sw = await fetchText(switchURL, {headers: {'X-Requested-With': 'XMLHttpRequest'}});
    const html = sw.txt;
    if (sw.status === 403 || sw.status === 429 || html.includes('Just a moment')) {
      return {status: sw.status, blocked: true};
    }
    const doc = new DOMParser().parseFromString(html, 'text/html');
    const csrf = (doc.querySelector('input[name="csrf_token"]') || {}).value || '';
    const step = (doc.querySelector('input[name="dwfrm_cim_step"]') || {}).value || '';
    if (!csrf) return {status: sw.status, message: '邮箱登录表单没有 csrf'};
    const d = new Date();
    const p = n => String(n).padStart(2, '0');
    const ts = d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + 'T' + p(d.getHours()) + ':' + p(d.getMinutes()) + ':' + p(d.getSeconds()) + '.' + String(d.getMilliseconds()).padStart(3, '0');
    const body = new URLSearchParams({
      dwfrm_cim_emailLogin_email: email,
      dwfrm_cim_emailLogin_password: password,
      csrf_token: csrf,
      dwfrm_cim_step: step,
      timestamp: ts
    });
    const posted = await fetchText(submitURL, {
      method: 'POST',
      headers: {'Content-Type': 'application/x-www-form-urlencoded; charset=UTF-8', 'X-Requested-With': 'XMLHttpRequest'},
      body
    });
    const txt = posted.txt;
    if (posted.status === 403 || posted.status === 429 || txt.includes('Just a moment')) {
      return {status: posted.status, blocked: true};
    }
    let j = null; try { j = JSON.parse(txt); } catch (e) {}
    if (!j) return {status: posted.status, message: '响应不是 JSON'};
    const redirect = String(j.redirect || '');
    const ok = posted.status === 200 && redirect !== '' && !redirect.includes('CSRF-Fail') && !redirect.includes('Login-Show');
    const errs = [].concat(j.error || [], j.errorMessage || [], j.message || [], Object.values(j.fields || {})).map(String).filter(Boolean);
    let next = '';
    if (j.html) {
      const nd = new DOMParser().parseFromString(String(j.html), 'text/html');
      nd.querySelectorAll('script,style,input[type=password]').forEach(e => e.remove());
      next = '下一步=' + String(j.step || '') + ' 页面: ' + (nd.body.innerText || nd.body.textContent || '').replace(/\s+/g, ' ').trim().slice(0, 200);
    }
    const msg = ok ? '' : (redirect || errs.join(' | ') || next || ('无跳转 keys=' + Object.keys(j).join(',')));
    return {status: posted.status, ok: ok, message: redirect ? String(msg).split('?')[0].slice(0, 160) : String(msg).slice(0, 260)};
  } catch (e) { return {status: 0, error: String(e)}; }
}`

// SubmitLogin 人机验证通过后，先取邮箱登录表单再提交 Login-Submit，不点页面。
func SubmitLogin(tab *browser.Tab, email, password string) (LoginResult, error) {
	var r LoginResult
	err := tab.CallJS(loginJS, &r, 45*time.Second, config.LoginSwitchPath+"?destination=email", config.LoginSubmitPath, email, password)
	return r, err
}

type BeginResult struct {
	Status  int    `json:"status"`
	URL     string `json:"url"`
	Blocked bool   `json:"blocked"`
	Form    bool   `json:"form"`
	Error   string `json:"error"`
}

const beginJS = `async (url) => {
  try {
    const r = await fetch(url, {credentials: 'same-origin'});
    const txt = await r.text();
    return {
      status: r.status, url: r.url,
      blocked: r.status === 403 || r.status === 429 || txt.includes('Just a moment'),
      form: txt.includes('place-order') || txt.includes('paymentmethod')
    };
  } catch (e) { return {status: 0, error: String(e)}; }
}`

// BeginCheckout 用 fetch 请求结账页（服务端初始化结账），不渲染页面
func BeginCheckout(tab *browser.Tab) (BeginResult, error) {
	var r BeginResult
	err := tab.CallJS(beginJS, &r, 30*time.Second, config.CheckoutBegin+"?stage=payment")
	return r, err
}

const setPayJS = `async (url, method) => {
  try {
    const r = await fetch(url, {
      method: 'POST', credentials: 'same-origin',
      headers: {'Content-Type': 'application/x-www-form-urlencoded; charset=UTF-8', 'X-Requested-With': 'XMLHttpRequest'},
      body: 'paymentMethod=' + encodeURIComponent(method)
    });
    const txt = await r.text();
    return {status: r.status, head: txt.slice(0, 200), ok: r.status === 200 && !txt.includes('Just a moment')};
  } catch (e) { return {status: 0, head: String(e), ok: false}; }
}`

// SetPaymentMethod POST Checkout-SetPaymentInstrument（抓包确认：paymentMethod=CARD）
func SetPaymentMethod(tab *browser.Tab, method string) (int, error) {
	var r struct {
		Status int    `json:"status"`
		Head   string `json:"head"`
		OK     bool   `json:"ok"`
	}
	err := tab.CallJS(setPayJS, &r, 30*time.Second, config.SetPaymentPath, method)
	if err != nil {
		return 0, err
	}
	if !r.OK {
		return r.Status, fmt.Errorf("设置支付方式失败 status=%d head=%s", r.Status, r.Head)
	}
	return r.Status, nil
}

type PlaceResult struct {
	Status      int    `json:"status"`
	Error       bool   `json:"error"`
	ErrorType   string `json:"errorType"`
	Message     string `json:"message"`
	RedirectURL string `json:"redirectUrl"`
	ContinueURL string `json:"continueUrl"`
	OppURL      string `json:"oppUrl"`
	Head        string `json:"head"`
	Blocked     bool   `json:"blocked"`
	RawError    string `json:"rawError"`
}

// PayURL 支付跳转地址（优先 OPP 网关）
func (p PlaceResult) PayURL() string {
	for _, u := range []string{p.OppURL, p.RedirectURL, p.ContinueURL} {
		if strings.HasPrefix(u, "http") {
			return u
		}
	}
	return ""
}

// placeJS 下单成功后立刻在本页 location.href 跳转（与网站 checkout.js 一致），
// 省掉「Go 收到地址 → 再发一次 CDP 跳转」的往返，支付页更早开始加载。
const placeJS = `async (url, body) => {
  try {
    const r = await fetch(url, {
      method: 'POST', credentials: 'same-origin',
      headers: {'Content-Type': 'application/x-www-form-urlencoded; charset=UTF-8', 'X-Requested-With': 'XMLHttpRequest'},
      body: body
    });
    const txt = await r.text();
    if (r.status === 429 || r.status === 403 || txt.includes('Just a moment') || txt.trim().startsWith('<!DOCTYPE')) {
      return {status: r.status, blocked: true, head: txt.slice(0, 150)};
    }
    let j = null; try { j = JSON.parse(txt); } catch (e) {}
    if (!j) return {status: r.status, head: txt.slice(0, 150)};
    const opp = j.handleOppPaymentresult && j.handleOppPaymentresult.redirect_url;
    const redirectUrl = j.redirectUrl || '';
    const continueUrl = j.continueUrl || '';
    const pay = (opp || redirectUrl || continueUrl || '');
    if (!j.error && typeof pay === 'string' && pay.indexOf('http') === 0) {
      // 下一拍再跳，先把结果返回给 Go（立刻 location.href 会拆掉执行上下文，CallJS 拿不到地址）
      setTimeout(() => { window.location.href = pay; }, 0);
    }
    return {
      status: r.status,
      error: !!j.error,
      errorType: j.errorType || '',
      message: j.message || j.errorMessage || '',
      redirectUrl: redirectUrl,
      continueUrl: continueUrl,
      oppUrl: opp || ''
    };
  } catch (e) { return {status: 0, rawError: String(e)}; }
}`

// PlaceOrder POST CheckoutServices-PlaceOrder；成功时本页已开始跳转支付页，PayURL() 为支付地址
func PlaceOrder(tab *browser.Tab) (PlaceResult, error) {
	body := "paymentmethod=CARD&agreeterms=on&dwfrm_address_regionpicker_region=&isPickup=false"
	var r PlaceResult
	err := tab.CallJS(placeJS, &r, 60*time.Second, config.PlaceOrderPath, body)
	return r, err
}
