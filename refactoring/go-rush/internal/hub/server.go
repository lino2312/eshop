package hub

import (
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"eshop/go-rush/internal/notify"
)

type Server struct {
	Target     TargetSpec
	TargetDesc string
	Cooldown   time.Duration
	Mailer     *notify.Mailer
	Emails     []string
	Logger     *log.Logger
	// OnStart 本机客户端提交账号和机型后调用。返回的说明会原样给客户端，不要包含密码。
	OnStart func(StartRequest) (string, error)

	mu       sync.Mutex
	clients  map[*conn]struct{}
	lastBuy  map[string]time.Time // 按机型分别冷却，避免 A 机型挡住 B 机型
	buyCount int
	lastSeen *Msg
	results  []Msg
	mailed   map[string]bool
	started  time.Time
}

type conn struct {
	ws        *websocket.Conn
	send      chan []byte
	done      chan struct{}
	remote    string
	account   string
	role      string
	state     string
	connected time.Time
	lastSeen  time.Time
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

func (s *Server) Handler() http.Handler {
	s.clients = map[*conn]struct{}{}
	s.mailed = map[string]bool{}
	s.lastBuy = map[string]time.Time{}
	s.started = time.Now()
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", s.serveWS)
	mux.HandleFunc("/status", s.serveStatus)
	mux.HandleFunc("/", s.serveIndex)
	return mux
}

func (s *Server) serveWS(w http.ResponseWriter, r *http.Request) {
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &conn{ws: ws, send: make(chan []byte, 64), done: make(chan struct{}), remote: r.RemoteAddr, connected: time.Now(), lastSeen: time.Now()}
	s.mu.Lock()
	s.clients[c] = struct{}{}
	s.mu.Unlock()
	go s.writeLoop(c)
	s.readLoop(c)
}

func (s *Server) readLoop(c *conn) {
	defer func() {
		s.mu.Lock()
		delete(s.clients, c)
		s.mu.Unlock()
		close(c.done)
		s.Logger.Printf("客户端断开: %s %s", c.account, c.remote)
	}()
	c.ws.SetReadLimit(1 << 20)
	_ = c.ws.SetReadDeadline(time.Now().Add(60 * time.Second))
	c.ws.SetPongHandler(func(string) error {
		return c.ws.SetReadDeadline(time.Now().Add(60 * time.Second))
	})
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		_ = c.ws.SetReadDeadline(time.Now().Add(60 * time.Second))
		var m Msg
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		s.handle(c, m)
	}
}

func (s *Server) writeLoop(c *conn) {
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	defer c.ws.Close()
	for {
		select {
		case <-c.done:
			return
		case data := <-c.send:
			_ = c.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if c.ws.WriteMessage(websocket.TextMessage, data) != nil {
				return
			}
		case <-ping.C:
			_ = c.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if c.ws.WriteMessage(websocket.PingMessage, nil) != nil {
				return
			}
		}
	}
}

func (s *Server) sendTo(c *conn, m Msg) {
	m.Time = time.Now().Unix()
	data, _ := json.Marshal(m)
	select {
	case c.send <- data:
	default:
	}
}

func (s *Server) handle(c *conn, m Msg) {
	s.mu.Lock()
	c.lastSeen = time.Now()
	if m.Account != "" {
		c.account = m.Account
	}
	if m.Role != "" {
		c.role = m.Role
	}
	if m.State != "" {
		c.state = m.State
	}
	s.mu.Unlock()

	switch m.Type {
	case TypeHello:
		s.Logger.Printf("客户端上线: %s (%s) %s", c.account, c.role, c.remote)
		t := s.Target
		s.sendTo(c, Msg{Type: TypeTarget, Target: &t, Name: s.TargetDesc})
		if c.role == RolePayer {
			s.pushPendingPays(c)
		}
	case TypeState:
		s.Logger.Printf("[%s] %s", c.account, m.State)
	case TypeStock:
		if m.InStock {
			s.onStock(c, m)
		}
	case TypeResult:
		s.onResult(c, m)
	case TypeStart:
		s.onStart(c, m)
	}
}

func (s *Server) onStart(c *conn, m Msg) {
	if c.role != RolePayer {
		s.sendTo(c, Msg{Type: TypeAck, OK: false, Detail: "只有本机客户端可以开启抢购"})
		return
	}
	if s.OnStart == nil {
		s.sendTo(c, Msg{Type: TypeAck, OK: false, Detail: "服务器还不能接收开启"})
		return
	}
	req := StartRequest{Accounts: m.Accounts, Check10: m.Check10}
	if m.Target != nil {
		req.Target = *m.Target
	}
	msg, err := s.OnStart(req)
	if err != nil {
		s.Logger.Printf("客户端开启被拒绝: %v", err)
		s.sendTo(c, Msg{Type: TypeAck, OK: false, Detail: err.Error()})
		return
	}
	s.Logger.Printf("客户端已开启抢购: %s", msg)
	s.sendTo(c, Msg{Type: TypeAck, OK: true, Detail: msg})
}

// SetTarget 更新当前机型，并通知已连接的抢购工人。
func (s *Server) SetTarget(t TargetSpec, desc string) {
	s.mu.Lock()
	s.Target = t
	s.TargetDesc = desc
	var workers []*conn
	for cl := range s.clients {
		if cl.role != RolePayer {
			workers = append(workers, cl)
		}
	}
	s.mu.Unlock()
	for _, cl := range workers {
		tt := t
		s.sendTo(cl, Msg{Type: TypeTarget, Target: &tt, Name: desc})
	}
}

func (s *Server) onStock(c *conn, m Msg) {
	key := "any"
	if m.Target != nil {
		key = m.Target.Key()
	} else if m.Variant != "" {
		key = m.Variant
	}
	s.mu.Lock()
	cp := m
	cp.From = c.account
	cp.Time = time.Now().Unix()
	s.lastSeen = &cp
	if t, ok := s.lastBuy[key]; ok && time.Since(t) < s.Cooldown {
		s.mu.Unlock()
		return
	}
	if s.lastBuy == nil {
		s.lastBuy = map[string]time.Time{}
	}
	s.lastBuy[key] = time.Now()
	s.buyCount++
	targets := make([]*conn, 0, len(s.clients))
	for cl := range s.clients {
		targets = append(targets, cl)
	}
	s.mu.Unlock()

	workers := 0
	for _, cl := range targets {
		if cl.role == RolePayer {
			continue // 支付客户端不参与加购
		}
		if cl.account == c.account {
			continue // 报告者本地已在加购，勿回推导致同一账号连打两次加车（易 429）
		}
		workers++
		buy := Msg{Type: TypeBuy, Variant: m.Variant, Name: m.Name, From: c.account, Target: m.Target}
		s.sendTo(cl, buy)
	}
	s.Logger.Printf("🔥 %s 报告有货 %s (%s)，广播加购给 %d 个其他抢购工人", c.account, m.Name, m.Variant, workers)
}

func (s *Server) onResult(c *conn, m Msg) {
	m.Account = c.account
	m.Time = time.Now().Unix()
	s.mu.Lock()
	s.results = append(s.results, m)
	first := m.OK && !s.mailed[m.Account]
	if first {
		s.mailed[m.Account] = true
	}
	payers := make([]*conn, 0)
	if m.OK && m.PaymentURL != "" {
		for cl := range s.clients {
			if cl.role == RolePayer {
				payers = append(payers, cl)
			}
		}
	}
	s.mu.Unlock()

	if !m.OK {
		s.Logger.Printf("❌ [%s] 下单失败: %s", m.Account, m.Detail)
		return
	}
	s.Logger.Printf("🎉 [%s] 抢购成功 %s 金额 %s", m.Account, m.Name, m.Amount)

	// 立刻推给所有本地支付客户端
	pay := Msg{
		Type: TypePay, Account: m.Account, Name: m.Name, Amount: m.Amount,
		PaymentURL: m.PaymentURL, Detail: m.Detail, Body: m.Body, Time: m.Time,
	}
	for _, cl := range payers {
		s.sendTo(cl, pay)
	}
	if len(payers) > 0 {
		s.Logger.Printf("📲 已向 %d 个支付客户端推送付款链接", len(payers))
	} else if m.PaymentURL != "" {
		s.Logger.Printf("⚠️ 暂无支付客户端在线，链接已记入结果；客户端上线后会补推")
	}

	if !first || s.Mailer == nil || m.Subject == "" {
		return
	}
	go func() {
		failed := s.Mailer.SendAll(s.Emails, m.Subject, m.Body)
		if len(failed) > 0 {
			s.Logger.Printf("⚠️ [%s] 以下邮箱多轮重试仍失败: %s", m.Account, strings.Join(failed, ", "))
		} else {
			s.Logger.Printf("📧 [%s] 成功邮件已全部发出", m.Account)
		}
	}()
}

// pushPendingPays 支付客户端刚上线时，把尚未推过的成功订单补发一遍（带支付链接的）
func (s *Server) pushPendingPays(c *conn) {
	s.mu.Lock()
	var pending []Msg
	for _, r := range s.results {
		if r.OK && r.PaymentURL != "" {
			pending = append(pending, r)
		}
	}
	s.mu.Unlock()
	for _, r := range pending {
		s.sendTo(c, Msg{
			Type: TypePay, Account: r.Account, Name: r.Name, Amount: r.Amount,
			PaymentURL: r.PaymentURL, Detail: r.Detail, Body: r.Body, Time: r.Time,
		})
	}
	if n := len(pending); n > 0 {
		s.Logger.Printf("📲 向新上线支付客户端补推 %d 条待付款", n)
	}
}

type clientView struct {
	Account   string `json:"account"`
	Role      string `json:"role"`
	State     string `json:"state"`
	Remote    string `json:"remote"`
	Connected string `json:"connected"`
	LastSeen  string `json:"last_seen"`
}

type resultView struct {
	Account    string `json:"account"`
	OK         bool   `json:"ok"`
	Name       string `json:"name"`
	Amount     string `json:"amount"`
	Detail     string `json:"detail"`
	PaymentURL string `json:"payment_url,omitempty"`
	Time       string `json:"time"`
}

type statusView struct {
	Target    TargetSpec   `json:"target"`
	TargetStr string       `json:"target_desc"`
	Uptime    string       `json:"uptime"`
	BuySignal int          `json:"buy_signals"`
	LastStock string       `json:"last_stock,omitempty"`
	Clients   []clientView `json:"clients"`
	Results   []resultView `json:"results"`
}

func (s *Server) snapshot() statusView {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := statusView{Target: s.Target, TargetStr: s.TargetDesc, Uptime: time.Since(s.started).Round(time.Second).String(), BuySignal: s.buyCount}
	if s.lastSeen != nil {
		v.LastStock = fmt.Sprintf("%s %s (%s 报告)", time.Unix(s.lastSeen.Time, 0).Format("15:04:05"), s.lastSeen.Name, s.lastSeen.From)
	}
	for c := range s.clients {
		v.Clients = append(v.Clients, clientView{
			Account: c.account, Role: c.role, State: c.state, Remote: c.remote,
			Connected: c.connected.Format("15:04:05"), LastSeen: c.lastSeen.Format("15:04:05"),
		})
	}
	sort.Slice(v.Clients, func(i, j int) bool { return v.Clients[i].Account < v.Clients[j].Account })
	for _, r := range s.results {
		v.Results = append(v.Results, resultView{
			Account: r.Account, OK: r.OK, Name: r.Name, Amount: r.Amount, Detail: r.Detail,
			PaymentURL: r.PaymentURL, Time: time.Unix(r.Time, 0).Format("01-02 15:04:05"),
		})
	}
	return v
}

func (s *Server) serveStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(s.snapshot())
}

func (s *Server) serveIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	v := s.snapshot()
	e := html.EscapeString
	var b strings.Builder
	b.WriteString(`<!doctype html><meta charset="utf-8"><meta http-equiv="refresh" content="3"><title>go-rush 中心</title>
<style>body{font-family:-apple-system,sans-serif;margin:24px}table{border-collapse:collapse;margin:8px 0 20px}td,th{border:1px solid #ccc;padding:4px 10px;text-align:left}.ok{color:#080}.bad{color:#c00}</style>`)
	fmt.Fprintf(&b, "<h2>go-rush 中心服务器</h2><p>目标: <b>%s</b>　运行: %s　广播加购次数: %d</p>", e(v.TargetStr), e(v.Uptime), v.BuySignal)
	if v.LastStock != "" {
		fmt.Fprintf(&b, "<p>最近有货: %s</p>", e(v.LastStock))
	}
	fmt.Fprintf(&b, "<h3>在线客户端 (%d)</h3><table><tr><th>账号</th><th>角色</th><th>状态</th><th>地址</th><th>上线</th><th>最近消息</th></tr>", len(v.Clients))
	for _, c := range v.Clients {
		fmt.Fprintf(&b, "<tr><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td></tr>", e(c.Account), e(c.Role), e(c.State), e(c.Remote), c.Connected, c.LastSeen)
	}
	b.WriteString("</table><h3>下单结果</h3><table><tr><th>时间</th><th>账号</th><th>结果</th><th>商品</th><th>金额</th><th>支付链接</th><th>说明</th></tr>")
	for _, r := range v.Results {
		cls, txt := "bad", "失败"
		if r.OK {
			cls, txt = "ok", "成功"
		}
		pay := "-"
		if r.PaymentURL != "" {
			pay = fmt.Sprintf(`<a href="%s" target="_blank" rel="noopener">打开支付</a>`, e(r.PaymentURL))
		}
		fmt.Fprintf(&b, "<tr><td>%s</td><td>%s</td><td class=%s>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td></tr>",
			r.Time, e(r.Account), cls, txt, e(r.Name), e(r.Amount), pay, e(r.Detail))
	}
	b.WriteString("</table>")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(b.String()))
}
