// Package auth 对接授权服务器（与 csl0253/auth_client.py 的 v2/verify、stats 协议一致）
package auth

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed auth.json
var embeddedAuth []byte

const DefaultServer = "http://177.4.13.2:8080/api"

// Config 从 auth.json 读取：{"server_url": "...", "app_key": "..."}
type Config struct {
	ServerURL string `json:"server_url"`
	AppKey    string `json:"app_key"`
}

type Client struct {
	cfg        Config
	deviceInfo string
	http       *http.Client
}

// 进程内共享：页面 /api/auth 刚通过后，开启不必再打一次授权（避免 Clash 卡死）。
var (
	verifyMu      sync.Mutex
	verifyOKUntil time.Time
)

func clientFromJSON(data []byte) (*Client, error) {
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("auth 配置格式错误: %w", err)
	}
	if cfg.AppKey == "" {
		return nil, errors.New("auth 配置缺少 app_key")
	}
	if cfg.ServerURL == "" {
		cfg.ServerURL = DefaultServer
	}
	// Clash TUN 会劫持直连；缩短超时避免「正在开启」卡死，失败时提示把授权 IP 加直连。
	tr := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 8 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DisableKeepAlives:     true,
	}
	return &Client{
		cfg:        cfg,
		deviceInfo: deviceInfo(),
		http:       &http.Client{Timeout: 10 * time.Second, Transport: tr},
	}, nil
}

// LoadEmbedded 使用打进二进制的授权配置。
func LoadEmbedded() (*Client, error) {
	if len(embeddedAuth) == 0 {
		return nil, errors.New("二进制未内置 auth 配置")
	}
	return clientFromJSON(embeddedAuth)
}

func Load(dir string) (*Client, error) {
	path := filepath.Join(dir, "auth.json")
	data, err := os.ReadFile(path)
	if err == nil {
		return clientFromJSON(data)
	}
	c, e2 := LoadEmbedded()
	if e2 == nil {
		return c, nil
	}
	return nil, fmt.Errorf("读取 auth.json 失败: %w（内置亦不可用: %v）", err, e2)
}

// LoadPreferEmbedded 本机客户端：强制用内置配置，避免用户改文件绕过。
func LoadPreferEmbedded(logger *log.Logger) (*Client, error) {
	c, err := LoadEmbedded()
	if err != nil {
		return nil, err
	}
	if logger != nil {
		logger.Printf("🔐 已加载内置授权配置 → %s", c.cfg.ServerURL)
	}
	return c, nil
}

// deviceInfo 与 Python platform.system()/release()/machine() 拼法相同，如 "Darwin 24.6.0 - arm64"
func deviceInfo() string {
	if runtime.GOOS != "windows" {
		s, r, m := uname("-s"), uname("-r"), uname("-m")
		if s != "" && r != "" && m != "" {
			return fmt.Sprintf("%s %s - %s", s, r, m)
		}
	}
	if runtime.GOOS == "windows" {
		return "Windows 10 - " + strings.ToUpper(runtime.GOARCH)
	}
	return runtime.GOOS + " - " + runtime.GOARCH
}

func uname(flag string) string {
	out, err := exec.Command("uname", flag).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func uuid4() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// Verify 授权校验，通过返回 nil。短时缓存通过结果，避免开启时再卡一次代理。
func (c *Client) Verify() error {
	verifyMu.Lock()
	cached := time.Now().Before(verifyOKUntil)
	verifyMu.Unlock()
	if cached {
		return nil
	}

	ts := time.Now().Unix()
	nonce := uuid4()
	mac := hmac.New(sha256.New, []byte(c.cfg.AppKey))
	mac.Write([]byte(c.cfg.AppKey + strconv.FormatInt(ts, 10) + nonce + c.deviceInfo))
	sig := hex.EncodeToString(mac.Sum(nil))

	body, _ := json.Marshal(map[string]any{
		"app_key":     c.cfg.AppKey,
		"device_info": c.deviceInfo,
		"timestamp":   ts,
		"nonce":       nonce,
	})
	req, _ := http.NewRequest(http.MethodPost, c.cfg.ServerURL+"/v2/verify", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("X-Nonce", nonce)
	req.Header.Set("X-Signature", sig)

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("无法连接到授权服务器（Clash/TUN 请把 177.4.13.2 设为直连）: %w", err)
	}
	defer resp.Body.Close()
	var r struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Allowed bool `json:"allowed"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&r)
	if resp.StatusCode == http.StatusOK && r.Code == 0 && r.Data.Allowed {
		verifyMu.Lock()
		verifyOKUntil = time.Now().Add(3 * time.Minute)
		verifyMu.Unlock()
		return nil
	}
	if r.Message != "" {
		return fmt.Errorf("授权失败 (code %d): %s", r.Code, r.Message)
	}
	return fmt.Errorf("授权请求失败 (HTTP %d)", resp.StatusCode)
}

// ReportOrderSuccess 上报下单成功统计，失败只返回错误不影响主流程
func (c *Client) ReportOrderSuccess(data any) error {
	ev, _ := json.Marshal(data)
	body, _ := json.Marshal(map[string]any{
		"app_key":    c.cfg.AppKey,
		"event_type": "order_success",
		"event_data": string(ev),
	})
	cl := &http.Client{Timeout: 5 * time.Second}
	resp, err := cl.Post(c.cfg.ServerURL+"/stats", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
