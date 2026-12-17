package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"eshop/go-rush/internal/auth"
	"eshop/go-rush/internal/config"
	"eshop/go-rush/internal/flow"
	"eshop/go-rush/internal/hub"
	"eshop/go-rush/internal/notify"
)

type app struct {
	dir         string
	logger      *log.Logger
	openPay     bool
	sound       bool
	localWS     string // 本机中心 ws://127.0.0.1:port/ws
	hubHTTPBase string // http://127.0.0.1:port 供状态页

	mu        sync.Mutex
	phase     string
	detail    string
	serverURL string
	pays      []payNote
	client    *hub.Client
	cancel    context.CancelFunc
	ackWait   chan hub.Msg
	subs      map[chan []byte]struct{}
}

type payNote struct {
	Account string `json:"account"`
	Name    string `json:"name"`
	Amount  string `json:"amount"`
	URL     string `json:"url"`
	Time    string `json:"time"`
	OK      bool   `json:"ok"`
}

type startBody struct {
	Server   string            `json:"server"`
	Accounts []hub.AccountCred `json:"accounts"`
	Check10  float64           `json:"check10"` // 兼容旧页：仅当账号未带 check10 时作默认
}

func newApp(dir, localWS string, logger *log.Logger, openPay, sound bool) *app {
	return &app{
		dir: dir, logger: logger, openPay: openPay, sound: sound, localWS: localWS,
		phase: "idle", subs: map[chan []byte]struct{}{},
	}
}

func (a *app) stop() {
	a.mu.Lock()
	cancel := a.cancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *app) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.servePage)
	mux.HandleFunc("/api/start", a.serveStart)
	mux.HandleFunc("/api/auth", a.serveAuth)
	mux.HandleFunc("/api/events", a.serveEvents)
	mux.HandleFunc("/api/status", a.serveRemoteStatus)
	mux.HandleFunc("/api/successes", a.serveSuccesses)
	return mux
}

// serveAuth 页面加载时展示授权状态（内置 ginAuth，静默校验结果可视化）。
func (a *app) serveAuth(w http.ResponseWriter, r *http.Request) {
	c, err := auth.LoadPreferEmbedded(a.logger)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "detail": "加载授权配置失败: " + err.Error()})
		return
	}
	if err := c.Verify(); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "detail": "授权校验失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"detail": "授权已通过（ginAuth 内置校验）",
	})
}

func (a *app) servePage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	cat, _ := json.Marshal(catalog())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	page := strings.ReplaceAll(pageHTML, "@@CATALOG@@", string(cat))
	page = strings.ReplaceAll(page, "@@VERSION@@", html.EscapeString(Version))
	_, _ = io.WriteString(w, page)
}

func (a *app) serveStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	var body startBody
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "detail": "提交内容无法读取"})
		return
	}
	detail, err := a.begin(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "detail": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "detail": detail})
}

func (a *app) begin(body startBody) (string, error) {
	server := a.localWS
	if server == "" {
		return "", fmt.Errorf("本机抢购中心未就绪")
	}
	var creds []hub.AccountCred
	seen := map[string]bool{}
	summaries := make([]string, 0)
	for _, ac := range body.Accounts {
		email := strings.TrimSpace(ac.Email)
		pass := strings.TrimSpace(ac.Password)
		if email == "" && pass == "" {
			continue
		}
		if !strings.Contains(email, "@") || pass == "" {
			return "", fmt.Errorf("每个账号都要填写邮箱和密码")
		}
		if strings.TrimSpace(ac.Product) == "" || strings.TrimSpace(ac.Color) == "" || strings.TrimSpace(ac.Storage) == "" {
			return "", fmt.Errorf("%s：请选择要抢的商品、颜色和容量", email)
		}
		tg, err := flow.ResolveTarget(hub.TargetSpec{Product: ac.Product, Color: ac.Color, Storage: ac.Storage})
		if err != nil {
			return "", fmt.Errorf("%s：%w", email, err)
		}
		check10 := ac.Check10
		if check10 == 0 {
			check10 = body.Check10
		}
		if _, ok := config.ParseCheck10(trimFloat(check10)); !ok {
			return "", fmt.Errorf("%s：库存检查间隔无效", email)
		}
		if seen[email] {
			continue
		}
		seen[email] = true
		creds = append(creds, hub.AccountCred{
			Email: email, Password: pass,
			Product: ac.Product, Color: ac.Color, Storage: ac.Storage, Check10: check10,
		})
		summaries = append(summaries, email+"→"+tg.String())
	}
	if len(creds) == 0 {
		return "", fmt.Errorf("请至少填写一个账号")
	}

	ctx, cancel := context.WithCancel(context.Background())
	c := a.swapClient(ctx, cancel, server)
	if err := c.WaitConnected(ctx, 15*time.Second); err != nil {
		cancel()
		return "", fmt.Errorf("连不上本机抢购中心: %v", err)
	}
	ackCh := make(chan hub.Msg, 1)
	a.mu.Lock()
	a.ackWait = ackCh
	a.phase = "starting"
	a.mu.Unlock()

	a.logger.Printf("本机开启：%s", strings.Join(summaries, "；"))
	spec := hub.TargetSpec{Product: creds[0].Product, Color: creds[0].Color, Storage: creds[0].Storage}
	if !c.Send(hub.Msg{Type: hub.TypeStart, Target: &spec, Accounts: creds, Check10: creds[0].Check10}) {
		return "", fmt.Errorf("发送开启请求失败，请重试")
	}
	select {
	case m := <-ackCh:
		a.mu.Lock()
		a.ackWait = nil
		if m.OK {
			a.phase = "listening"
			a.detail = m.Detail
		} else {
			a.phase = "idle"
			a.detail = m.Detail
		}
		a.mu.Unlock()
		if !m.OK {
			if m.Detail == "" {
				return "", fmt.Errorf("开启失败")
			}
			return "", fmt.Errorf("%s", m.Detail)
		}
		a.publish(map[string]any{"kind": "started", "detail": m.Detail})
		return m.Detail, nil
	case <-time.After(60 * time.Second):
		a.mu.Lock()
		a.ackWait = nil
		a.phase = "idle"
		a.mu.Unlock()
		return "", fmt.Errorf("本机中心没有回应，请看终端日志")
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func trimFloat(v float64) string {
	if v == 0 {
		return ""
	}
	return fmt.Sprintf("%g", v)
}

func (a *app) swapClient(ctx context.Context, cancel context.CancelFunc, server string) *hub.Client {
	a.mu.Lock()
	if a.cancel != nil {
		a.cancel()
	}
	c := hub.Dial(ctx, server, "本机客户端", hub.RolePayer, a.logger)
	a.client = c
	a.cancel = cancel
	a.serverURL = server
	a.mu.Unlock()
	go a.readLoop(ctx, c)
	return c
}

func (a *app) readLoop(ctx context.Context, c *hub.Client) {
	seen := map[string]bool{}
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-c.Ack:
			a.mu.Lock()
			ch := a.ackWait
			a.mu.Unlock()
			if ch != nil {
				select {
				case ch <- m:
				default:
				}
			}
		case m := <-c.Pay:
			if m.PaymentURL == "" {
				continue
			}
			key := m.Account + "|" + m.PaymentURL
			if seen[key] {
				continue
			}
			seen[key] = true
			note := payNote{
				Account: m.Account, Name: m.Name, Amount: m.Amount, URL: m.PaymentURL,
				Time: time.Now().Format("15:04:05"), OK: true,
			}
			a.mu.Lock()
			a.pays = append(a.pays, note)
			a.mu.Unlock()
			a.logger.Printf("🎉 收到待付款：账号=%s 商品=%s 金额=%s", m.Account, m.Name, m.Amount)
			a.publish(map[string]any{"kind": "pay", "pay": note})
			if a.sound {
				go notify.PlaySound(filepath.Join(a.dir, "y1871.wav"), 3)
			}
			if a.openPay {
				if err := openBrowser(m.PaymentURL); err != nil {
					a.logger.Printf("⚠️ 打开付款页失败: %v", err)
				} else {
					a.logger.Printf("✅ 已在本机浏览器打开付款页")
				}
			}
		}
	}
}

func (a *app) serveEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no flush", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	ch := make(chan []byte, 8)
	a.mu.Lock()
	a.subs[ch] = struct{}{}
	phase, detail := a.phase, a.detail
	pays := append([]payNote(nil), a.pays...)
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.subs, ch)
		a.mu.Unlock()
	}()
	writeEvent(w, map[string]any{"kind": "hello", "phase": phase, "detail": detail, "pays": pays})
	fl.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case b := <-ch:
			_, _ = w.Write([]byte("data: "))
			_, _ = w.Write(b)
			_, _ = w.Write([]byte("\n\n"))
			fl.Flush()
		}
	}
}

func (a *app) serveRemoteStatus(w http.ResponseWriter, r *http.Request) {
	base := a.hubHTTPBase
	if base == "" {
		writeJSON(w, http.StatusOK, map[string]any{"clients": []any{}, "results": []any{}})
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, strings.TrimSuffix(base, "/")+"/status", nil)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "状态地址无效"})
		return
	}
	cl := &http.Client{Timeout: 5 * time.Second}
	resp, err := cl.Do(req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "读不到本机抢购状态"})
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

// serveSuccesses 合并本机收到的付款推送与服务器结果，给统计页用。
func (a *app) serveSuccesses(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	local := append([]payNote(nil), a.pays...)
	a.mu.Unlock()

	type row struct {
		Account string `json:"account"`
		Name    string `json:"name"`
		Amount  string `json:"amount"`
		URL     string `json:"url,omitempty"`
		Time    string `json:"time"`
		Source  string `json:"source"`
	}
	byKey := map[string]row{}
	order := make([]string, 0)
	add := func(k string, r row) {
		if _, ok := byKey[k]; !ok {
			order = append(order, k)
		}
		byKey[k] = r
	}
	for _, p := range local {
		k := p.Account + "|" + p.URL
		if p.URL == "" {
			k = p.Account + "|" + p.Name + "|" + p.Amount + "|" + p.Time
		}
		add(k, row{Account: p.Account, Name: p.Name, Amount: p.Amount, URL: p.URL, Time: p.Time, Source: "client"})
	}
	if base := a.hubHTTPBase; base != "" {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, strings.TrimSuffix(base, "/")+"/status", nil)
		if err == nil {
			cl := &http.Client{Timeout: 5 * time.Second}
			if resp, err := cl.Do(req); err == nil {
				var st struct {
					Results []struct {
						Account    string `json:"account"`
						OK         bool   `json:"ok"`
						Name       string `json:"name"`
						Amount     string `json:"amount"`
						PaymentURL string `json:"payment_url"`
						Time       string `json:"time"`
					} `json:"results"`
				}
				_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&st)
				_ = resp.Body.Close()
				for _, res := range st.Results {
					if !res.OK {
						continue
					}
					k := res.Account + "|" + res.PaymentURL
					if res.PaymentURL == "" {
						k = res.Account + "|" + res.Name + "|" + res.Amount + "|" + res.Time
					}
					add(k, row{
						Account: res.Account, Name: res.Name, Amount: res.Amount,
						URL: res.PaymentURL, Time: res.Time, Source: "local",
					})
				}
			}
		}
	}
	out := make([]row, 0, len(order))
	for i := len(order) - 1; i >= 0; i-- {
		out = append(out, byKey[order[i]])
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(out), "items": out})
}

func (a *app) publish(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for ch := range a.subs {
		select {
		case ch <- b:
		default:
		}
	}
}

func writeEvent(w http.ResponseWriter, v any) {
	b, _ := json.Marshal(v)
	_, _ = w.Write([]byte("data: "))
	_, _ = w.Write(b)
	_, _ = w.Write([]byte("\n\n"))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}

func statusURL(ws string) (string, error) {
	switch {
	case strings.HasPrefix(ws, "ws://"):
		ws = "http://" + strings.TrimPrefix(ws, "ws://")
	case strings.HasPrefix(ws, "wss://"):
		ws = "https://" + strings.TrimPrefix(ws, "wss://")
	default:
		return "", fmt.Errorf("服务器地址无效")
	}
	ws = strings.TrimSuffix(ws, "/ws")
	ws = strings.TrimSuffix(ws, "/")
	return ws + "/status", nil
}

type catProduct struct {
	Key    string   `json:"key"`
	Name   string   `json:"name"`
	Colors []catOpt `json:"colors"`
}

type catOpt struct {
	Key  string `json:"key"`
	Name string `json:"name"`
}

func catalog() map[string]any {
	var products []catProduct
	for _, k := range config.ProductKeys {
		p := config.Products[k]
		item := catProduct{Key: k, Name: p.Name}
		for _, ck := range config.SortedKeys(p.Colors) {
			item.Colors = append(item.Colors, catOpt{Key: ck, Name: p.Colors[ck].Name})
		}
		products = append(products, item)
	}
	var storage []catOpt
	for _, k := range config.SortedKeys(config.StorageOptions) {
		storage = append(storage, catOpt{Key: k, Name: config.StorageOptions[k].Name})
	}
	return map[string]any{"products": products, "storage": storage, "defaultCheck10": config.Check10Seconds}
}

const pageHTML = `<!doctype html>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>抢购客户端 @@VERSION@@</title>
<style>
  body{font-family:-apple-system,BlinkMacSystemFont,sans-serif;margin:0;background:#f6f7f9;color:#1a1a1a}
  main{max-width:820px;margin:0 auto;padding:28px 20px 48px}
  h1{font-size:22px;margin:0 0 8px}
  p.lead{margin:0 0 20px;color:#444;line-height:1.5}
  section{background:#fff;border:1px solid #e3e5e8;border-radius:12px;padding:16px 16px 8px;margin:0 0 16px}
  h2{font-size:15px;margin:0 0 12px}
  label{display:block;font-size:13px;color:#555;margin:0 0 4px}
  input,select{width:100%;box-sizing:border-box;font:inherit;padding:8px 10px;border:1px solid #ccc;border-radius:8px;margin:0 0 12px;background:#fff}
  .row{display:grid;grid-template-columns:1fr 1fr;gap:10px}
  .row3{display:grid;grid-template-columns:1.4fr 1fr 1fr;gap:10px}
  .card{border:1px solid #e8eaed;border-radius:10px;padding:12px 12px 0;margin:0 0 12px;background:#fafbfc}
  .card-head{display:flex;justify-content:space-between;align-items:center;margin:0 0 8px}
  .card-head span{font-size:13px;color:#666}
  button{font:inherit;border:0;border-radius:8px;padding:10px 16px;background:#111;color:#fff;cursor:pointer}
  button.ghost{background:#fff;color:#111;border:1px solid #ccc}
  button.danger{background:#fff;color:#a40000;border:1px solid #e0b4b4;padding:6px 10px;font-size:13px}
  .actions{display:flex;gap:8px;margin:4px 0 16px;flex-wrap:wrap}
  #msg{min-height:1.4em;margin:8px 0 0;white-space:pre-wrap}
  #msg.bad{color:#a40000}
  #listen{display:none}
  table{width:100%;border-collapse:collapse;font-size:14px}
  td,th{border-bottom:1px solid #eee;padding:6px 4px;text-align:left;vertical-align:top}
  a{color:#0b57d0}
  .stat{font-size:14px;margin:0 0 10px;color:#333}
  .stat b{font-size:18px}
</style>
<main>
  <h1>抢购客户端 <span style="font-size:14px;font-weight:normal;color:#666">@@VERSION@@</span></h1>
  <p class="lead">纯本机模式：在下方添加账号后开启。本机弹出 Chrome 登录并监控；抢到会响铃、打开付款页，并自动发邮件通知。邮件/授权配置已内置。不连远端抢购服务器。</p>
  <div id="authBox" class="err" style="display:block">正在校验授权…</div>
  <div id="payAlert" class="err" style="display:none;background:#fff3cd;border-color:#f0d58a;color:#664d03"></div>
  <form id="form">
    <section>
      <h2>账号与抢购配置</h2>
      <div id="accounts"></div>
      <div class="actions"><button type="button" class="ghost" id="add">再加一个账号</button></div>
    </section>
    <button type="submit" id="go">开启</button>
    <p id="msg"></p>
  </form>
  <section id="listen">
    <h2>正在监听通知</h2>
    <p id="listenDetail"></p>
    <p>抢到后会打开付款页。人机会自动点；若系统弹出「辅助功能」权限，请允许终端/payclient 后重开。</p>
    <h2>各账号状态</h2>
    <table><thead><tr><th>账号</th><th>角色</th><th>状态</th></tr></thead><tbody id="workers"></tbody></table>
  </section>
  <section>
    <h2>抢购成功统计</h2>
    <p class="stat">成功 <b id="successCount">0</b> 单</p>
    <table>
      <thead><tr><th>时间</th><th>账号</th><th>商品</th><th>金额</th><th>付款</th></tr></thead>
      <tbody id="successes"></tbody>
    </table>
  </section>
</main>
<script>
const catalog = @@CATALOG@@;
const accounts = document.getElementById("accounts");
let accountSeq = 0;
(async function checkAuth(){
  const box = document.getElementById("authBox");
  try {
    const res = await fetch("/api/auth");
    const data = await res.json();
    if (data.ok) {
      box.style.background = "#e8f5e9";
      box.style.borderColor = "#a5d6a7";
      box.style.color = "#1b5e20";
      box.textContent = "✅ " + (data.detail || "授权已通过");
    } else {
      box.textContent = "❌ " + (data.detail || "授权失败，无法开启抢购");
      document.getElementById("go").disabled = true;
    }
  } catch (e) {
    box.textContent = "❌ 无法校验授权（请确认 payclient 正在运行且能访问授权服务器）";
    document.getElementById("go").disabled = true;
  }
})();
function optList(items, selected){
  return items.map(it => {
    const sel = (it.key === selected) ? " selected" : "";
    return '<option value="'+it.key+'"'+sel+'>'+it.key+". "+it.name+'</option>';
  }).join("");
}
function colorsFor(productKey){
  const p = catalog.products.find(x => x.key === productKey);
  return p ? p.colors : [];
}
function fillCardColors(card){
  const product = card.querySelector(".product");
  const color = card.querySelector(".color");
  const cur = color.value;
  const colors = colorsFor(product.value);
  color.innerHTML = optList(colors, colors.some(c => c.key === cur) ? cur : (colors[0] ? colors[0].key : ""));
}
function addRow(){
  accountSeq += 1;
  const card = document.createElement("div");
  card.className = "card";
  const defProduct = "7";
  const defStorage = "2";
  const defCheck = catalog.defaultCheck10 || 13;
  card.innerHTML =
    '<div class="card-head"><span>账号 '+accountSeq+'</span><button type="button" class="danger remove">删除</button></div>'+
    '<div class="row">'+
      '<div><label>邮箱</label><input class="email" autocomplete="off"></div>'+
      '<div><label>密码</label><input class="pass" type="password" autocomplete="new-password"></div>'+
    '</div>'+
    '<div class="row3">'+
      '<div><label>商品</label><select class="product">'+optList(catalog.products, defProduct)+'</select></div>'+
      '<div><label>颜色</label><select class="color"></select></div>'+
      '<div><label>容量</label><select class="storage">'+optList(catalog.storage, defStorage)+'</select></div>'+
    '</div>'+
    '<label>每多少秒检查 10 次库存</label><input class="check10" inputmode="decimal" value="'+defCheck+'">';
  accounts.appendChild(card);
  fillCardColors(card);
  card.querySelector(".product").onchange = () => fillCardColors(card);
  card.querySelector(".remove").onclick = () => {
    if (accounts.querySelectorAll(".card").length <= 1) return;
    card.remove();
  };
}
addRow();
document.getElementById("add").onclick = () => addRow();
const msg = document.getElementById("msg");
function show(text, bad){ msg.textContent = text || ""; msg.className = bad ? "bad" : ""; }
document.getElementById("form").onsubmit = async (ev) => {
  ev.preventDefault();
  const acc = [...accounts.querySelectorAll(".card")].map(card => ({
    email: card.querySelector(".email").value.trim(),
    password: card.querySelector(".pass").value,
    product: card.querySelector(".product").value,
    color: card.querySelector(".color").value,
    storage: card.querySelector(".storage").value,
    check10: Number(card.querySelector(".check10").value)
  })).filter(a => a.email || a.password);
  show("正在开启…", false);
  document.getElementById("go").disabled = true;
  const ac = new AbortController();
  const timer = setTimeout(() => ac.abort(), 25000);
  try {
    const res = await fetch("/api/start", {method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify({
      accounts: acc
    }), signal: ac.signal});
    const data = await res.json();
    if (!data.ok) { show(data.detail || "开启失败", true); document.getElementById("go").disabled = false; return; }
    show(data.detail, false);
    document.getElementById("listen").style.display = "block";
    document.getElementById("listenDetail").textContent = data.detail;
    document.getElementById("go").disabled = false;
    document.getElementById("go").textContent = "按当前配置重新开启";
    refreshSuccesses();
  } catch (e) {
    const hung = e && e.name === "AbortError";
    show(hung
      ? "开启超时：多半是授权被代理卡住。请把 177.4.13.2 设为 Clash 直连后重试"
      : "提交失败：连不上本机客户端（请确认 payclient 正在运行，并刷新页面）", true);
    document.getElementById("go").disabled = false;
  } finally {
    clearTimeout(timer);
  }
};
function renderSuccessRows(items){
  const tb = document.getElementById("successes");
  tb.innerHTML = "";
  document.getElementById("successCount").textContent = String(items.length);
  items.forEach(p => {
    const tr = document.createElement("tr");
    const cells = [p.time||"", p.account||"", p.name||"", p.amount||""];
    cells.forEach(v => {
      const td = document.createElement("td");
      td.textContent = v;
      tr.appendChild(td);
    });
    const td = document.createElement("td");
    if (p.url) {
      const a = document.createElement("a");
      a.href = p.url; a.target = "_blank"; a.rel = "noopener"; a.textContent = "打开付款页";
      td.appendChild(a);
    } else {
      td.textContent = "-";
    }
    tr.appendChild(td);
    tb.appendChild(tr);
  });
}
async function refreshSuccesses(){
  try {
    const res = await fetch("/api/successes");
    const data = await res.json();
    if (data && data.items) renderSuccessRows(data.items);
  } catch (e) {}
}
const es = new EventSource("/api/events");
es.onmessage = (ev) => {
  const data = JSON.parse(ev.data);
  if (data.kind === "hello") {
    if (data.pays) refreshSuccesses();
    if (data.phase === "listening") {
      document.getElementById("listen").style.display = "block";
      document.getElementById("listenDetail").textContent = data.detail || "";
    }
  }
  if (data.kind === "started") {
    document.getElementById("listen").style.display = "block";
    document.getElementById("listenDetail").textContent = data.detail || "";
  }
  if (data.kind === "pay" && data.pay) {
    refreshSuccesses();
    const el = document.getElementById("payAlert");
    if (el) {
      const p = data.pay;
      el.style.display = "block";
      el.textContent = "🎉 抢到了！账号 "+(p.account||"")+"  "+(p.name||"")+" 金额 "+(p.amount||"")+" — 已响铃并尝试打开付款页，邮件已发送";
    }
  }
};
async function poll(){
  if (document.getElementById("listen").style.display === "none") return;
  try {
    const res = await fetch("/api/status");
    const data = await res.json();
    const tb = document.getElementById("workers");
    tb.innerHTML = "";
    (data.clients || []).filter(c => c.role !== "payer").forEach(c => {
      const tr = document.createElement("tr");
      [c.account, c.role, c.state].forEach(v => {
        const td = document.createElement("td");
        td.textContent = v || "";
        tr.appendChild(td);
      });
      tb.appendChild(tr);
    });
  } catch (e) {}
  refreshSuccesses();
}
setInterval(poll, 3000);
refreshSuccesses();
</script>
`
