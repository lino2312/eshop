package browser

import (
	"context"
	"encoding/base64"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

// Captured 一条站内请求（开发抓包用）
type Captured struct {
	Time     string `json:"time"`
	Method   string `json:"method"`
	URL      string `json:"url"`
	Type     string `json:"type"`
	PostData string `json:"postData,omitempty"`
	Status   int64  `json:"status"`
	MIME     string `json:"mime,omitempty"`
	Body     string `json:"body,omitempty"`
}

// Capture 记录 tab 发出的、URL 含 match 的请求
type Capture struct {
	mu      sync.Mutex
	byID    map[network.RequestID]*Captured
	order   []network.RequestID
	pending sync.WaitGroup
}

var secretField = regexp.MustCompile(`(?i)((?:password|passwd|csrf_token|token)[^=&]*=)[^&]*`)

// StartCapture 开启 Network 监听；XHR/Fetch 的响应体保留前 bodyMax 字节
func (t *Tab) StartCapture(match string, bodyMax int) (*Capture, error) {
	c := &Capture{byID: map[network.RequestID]*Captured{}}
	chromedp.ListenTarget(t.ctx, func(ev any) {
		switch e := ev.(type) {
		case *network.EventRequestWillBeSent:
			if !strings.Contains(e.Request.URL, match) {
				return
			}
			pd := ""
			if len(e.Request.PostDataEntries) > 0 {
				for _, p := range e.Request.PostDataEntries {
					if b, err := base64.StdEncoding.DecodeString(p.Bytes); err == nil {
						pd += string(b)
					} else {
						pd += p.Bytes
					}
				}
			}
			c.mu.Lock()
			if _, ok := c.byID[e.RequestID]; !ok {
				c.order = append(c.order, e.RequestID)
			}
			c.byID[e.RequestID] = &Captured{
				Time: time.Now().Format("15:04:05.000"), Method: e.Request.Method, URL: e.Request.URL,
				Type: string(e.Type), PostData: secretField.ReplaceAllString(pd, "${1}***"),
			}
			c.mu.Unlock()
		case *network.EventResponseReceived:
			c.mu.Lock()
			if r, ok := c.byID[e.RequestID]; ok {
				r.Status, r.MIME = e.Response.Status, e.Response.MimeType
			}
			c.mu.Unlock()
		case *network.EventLoadingFinished:
			c.mu.Lock()
			r, ok := c.byID[e.RequestID]
			c.mu.Unlock()
			if !ok || (r.Type != "XHR" && r.Type != "Fetch") {
				return
			}
			c.pending.Add(1)
			go func(id network.RequestID, r *Captured) {
				defer c.pending.Done()
				var body []byte
				_ = chromedp.Run(t.ctx, chromedp.ActionFunc(func(ctx context.Context) error {
					var err error
					body, err = network.GetResponseBody(id).Do(ctx)
					return err
				}))
				if len(body) > bodyMax {
					body = body[:bodyMax]
				}
				c.mu.Lock()
				r.Body = string(body)
				c.mu.Unlock()
			}(e.RequestID, r)
		}
	})
	return c, t.run(10*time.Second, network.Enable())
}

// Entries 已记录的请求（按发出顺序）
func (c *Capture) Entries() []Captured {
	c.pending.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Captured, 0, len(c.order))
	for _, id := range c.order {
		out = append(out, *c.byID[id])
	}
	return out
}
