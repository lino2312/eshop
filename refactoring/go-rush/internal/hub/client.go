package hub

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// Client 客户端到中心服务器的长连接，断线自动重连
type Client struct {
	url     string
	account string
	role    string
	logger  *log.Logger

	out       chan Msg
	Buy       chan Msg // monitor/buyer：收到加购广播
	Pay       chan Msg // payer：收到支付推送
	Ack       chan Msg // payer：开启抢购的回执
	connected atomic.Bool

	mu       sync.Mutex
	state    string
	target   *TargetSpec
	targetCh chan struct{}
}

func Dial(ctx context.Context, url, account, role string, logger *log.Logger) *Client {
	c := &Client{
		url: url, account: account, role: role, logger: logger,
		out: make(chan Msg, 64), Buy: make(chan Msg, 8), Pay: make(chan Msg, 16), Ack: make(chan Msg, 8), targetCh: make(chan struct{}),
	}
	go c.loop(ctx)
	return c
}

func (c *Client) Connected() bool { return c.connected.Load() }

// WaitConnected 等到 WebSocket 握手完成。
func (c *Client) WaitConnected(ctx context.Context, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if c.Connected() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("连接服务器超时")
		case <-tick.C:
		}
	}
}

// WaitTarget 等中心服务器下发机型
func (c *Client) WaitTarget(ctx context.Context, timeout time.Duration) (TargetSpec, error) {
	select {
	case <-c.targetCh:
		c.mu.Lock()
		defer c.mu.Unlock()
		return *c.target, nil
	case <-time.After(timeout):
		return TargetSpec{}, errors.New("连不上中心服务器或未收到机型配置")
	case <-ctx.Done():
		return TargetSpec{}, ctx.Err()
	}
}

// Send 已连接时排队发送，未连接返回 false（调用方自行兜底，如本地发邮件）
func (c *Client) Send(m Msg) bool {
	if !c.Connected() {
		return false
	}
	m.Account = c.account
	select {
	case c.out <- m:
		return true
	default:
		return false
	}
}

func (c *Client) SetState(s string) {
	c.mu.Lock()
	c.state = s
	c.mu.Unlock()
	c.Send(Msg{Type: TypeState, State: s})
}

func (c *Client) loop(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		ws, _, err := websocket.DefaultDialer.DialContext(ctx, c.url, nil)
		if err != nil {
			c.logger.Printf("⚠️ 连接中心服务器失败: %v（%v 后重试）", err, backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			}
			if backoff < 15*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		c.logger.Printf("✅ 已连接中心服务器 %s", c.url)
		c.serve(ctx, ws)
		c.connected.Store(false)
		if ctx.Err() == nil {
			c.logger.Printf("⚠️ 与中心服务器断开，自动重连...")
		}
	}
}

func (c *Client) serve(ctx context.Context, ws *websocket.Conn) {
	defer ws.Close()
	c.mu.Lock()
	hello := Msg{Type: TypeHello, Account: c.account, Role: c.role, State: c.state, Time: time.Now().Unix()}
	c.mu.Unlock()
	data, _ := json.Marshal(hello)
	if ws.WriteMessage(websocket.TextMessage, data) != nil {
		return
	}
	c.connected.Store(true)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = ws.SetReadDeadline(time.Now().Add(60 * time.Second))
		ws.SetPingHandler(func(p string) error {
			_ = ws.SetReadDeadline(time.Now().Add(60 * time.Second))
			return ws.WriteControl(websocket.PongMessage, []byte(p), time.Now().Add(5*time.Second))
		})
		for {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			_ = ws.SetReadDeadline(time.Now().Add(60 * time.Second))
			var m Msg
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			switch m.Type {
			case TypeTarget:
				if m.Target != nil {
					c.mu.Lock()
					first := c.target == nil
					t := *m.Target
					c.target = &t
					c.mu.Unlock()
					if first {
						close(c.targetCh)
					}
				}
			case TypeBuy:
				select {
				case c.Buy <- m:
				default:
				}
			case TypePay:
				select {
				case c.Pay <- m:
				default:
				}
			case TypeAck:
				select {
				case c.Ack <- m:
				default:
				}
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
			return
		case <-done:
			return
		case m := <-c.out:
			m.Time = time.Now().Unix()
			data, _ := json.Marshal(m)
			_ = ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if ws.WriteMessage(websocket.TextMessage, data) != nil {
				return
			}
		}
	}
}
