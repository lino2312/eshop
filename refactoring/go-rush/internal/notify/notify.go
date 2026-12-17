// Package notify 成功邮件（QQ SMTP：465 SSL，失败转 587 STARTTLS，多轮重试）与提示音
package notify

import (
	"bytes"
	"crypto/tls"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"mime"
	"net"
	"net/smtp"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

//go:embed smtp.json
var embeddedSMTP []byte

// SMTPConfig 从 smtp.json 读取：{"host","from","password","from_name"}
type SMTPConfig struct {
	Host     string `json:"host"`
	From     string `json:"from"`
	Password string `json:"password"`
	FromName string `json:"from_name"`
}

type Mailer struct {
	cfg    SMTPConfig
	logger *log.Logger
}

func mailerFromJSON(data []byte, logger *log.Logger) (*Mailer, error) {
	var cfg SMTPConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("smtp 配置格式错误: %w", err)
	}
	if cfg.Host == "" {
		cfg.Host = "smtp.qq.com"
	}
	if cfg.From == "" || cfg.Password == "" {
		return nil, errors.New("smtp 配置缺少 from / password")
	}
	return &Mailer{cfg: cfg, logger: logger}, nil
}

// LoadEmbedded 使用打进二进制的 SMTP 配置（用户无需自备 smtp.json）。
func LoadEmbedded(logger *log.Logger) (*Mailer, error) {
	if len(embeddedSMTP) == 0 {
		return nil, errors.New("二进制未内置 smtp 配置")
	}
	return mailerFromJSON(embeddedSMTP, logger)
}

// Load 优先读目录下 smtp.json（便于服务器覆盖）；没有则用内置配置。
func Load(dir string, logger *log.Logger) (*Mailer, error) {
	path := filepath.Join(dir, "smtp.json")
	data, err := os.ReadFile(path)
	if err == nil {
		return mailerFromJSON(data, logger)
	}
	m, e2 := LoadEmbedded(logger)
	if e2 == nil {
		if logger != nil {
			logger.Printf("未找到 %s，使用内置邮件配置", path)
		}
		return m, nil
	}
	return nil, fmt.Errorf("读取 smtp.json 失败: %w（内置亦不可用: %v）", err, e2)
}

func (m *Mailer) message(to, subject, body string) []byte {
	var b bytes.Buffer
	name := m.cfg.FromName
	if name == "" {
		name = m.cfg.From
	}
	fmt.Fprintf(&b, "From: %s <%s>\r\n", mime.BEncoding.Encode("UTF-8", name), m.cfg.From)
	fmt.Fprintf(&b, "To: %s\r\n", to)
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.BEncoding.Encode("UTF-8", subject))
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
	enc := base64.StdEncoding.EncodeToString([]byte(body))
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	return b.Bytes()
}

// errMaybeSent 信已整封发出后连接断开（QQ 常见），服务器很可能已收下，重发会让对方收到两封
type errMaybeSent struct{ err error }

func (e errMaybeSent) Error() string {
	return "发完信后连接断开（可能已发出，不再重发）: " + e.err.Error()
}

func (m *Mailer) deliver(c *smtp.Client, to string, msg []byte) error {
	defer c.Close()
	if err := c.Auth(smtp.PlainAuth("", m.cfg.From, m.cfg.Password, m.cfg.Host)); err != nil {
		return err
	}
	if err := c.Mail(m.cfg.From); err != nil {
		return err
	}
	if err := c.Rcpt(to); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		var tp *textproto.Error
		if errors.As(err, &tp) {
			return err
		}
		return errMaybeSent{err}
	}
	_ = c.Quit() // 服务器已回 250 收下，QUIT 失败不影响
	return nil
}

func (m *Mailer) sendSSL(to string, msg []byte) error {
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 20 * time.Second}, "tcp", m.cfg.Host+":465",
		&tls.Config{ServerName: m.cfg.Host})
	if err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	c, err := smtp.NewClient(conn, m.cfg.Host)
	if err != nil {
		conn.Close()
		return err
	}
	return m.deliver(c, to, msg)
}

func (m *Mailer) sendSTARTTLS(to string, msg []byte) error {
	conn, err := net.DialTimeout("tcp", m.cfg.Host+":587", 20*time.Second)
	if err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	c, err := smtp.NewClient(conn, m.cfg.Host)
	if err != nil {
		conn.Close()
		return err
	}
	if err := c.StartTLS(&tls.Config{ServerName: m.cfg.Host}); err != nil {
		c.Close()
		return err
	}
	return m.deliver(c, to, msg)
}

// Send 单个收件人：每次尝试先 465 再 587，最多 retries 次
func (m *Mailer) Send(to, subject, body string, retries int) error {
	msg := m.message(to, subject, body)
	var last error
	for i := 1; i <= retries; i++ {
		err := m.sendSSL(to, msg)
		if err == nil || m.maybeSent(to, err) {
			return nil
		}
		err2 := m.sendSTARTTLS(to, msg)
		if err2 == nil || m.maybeSent(to, err2) {
			return nil
		}
		last = fmt.Errorf("465: %v; 587: %v", err, err2)
		m.logger.Printf("⚠️ 邮件发送失败 %s (第 %d/%d 次): %v", to, i, retries, last)
		time.Sleep(time.Duration(2*i) * time.Second)
	}
	return last
}

func (m *Mailer) maybeSent(to string, err error) bool {
	var ms errMaybeSent
	if !errors.As(err, &ms) {
		return false
	}
	m.logger.Printf("⚠️ %s: %v，按已发送处理", to, ms)
	return true
}

// SendAll 发给全部收件人；没成功的再跑多轮，返回仍失败的地址
func (m *Mailer) SendAll(emails []string, subject, body string) []string {
	pending := append([]string(nil), emails...)
	for round := 1; round <= 5 && len(pending) > 0; round++ {
		var mu sync.Mutex
		var failed []string
		var wg sync.WaitGroup
		for _, to := range pending {
			wg.Add(1)
			go func(to string) {
				defer wg.Done()
				if err := m.Send(to, subject, body, 8); err != nil {
					mu.Lock()
					failed = append(failed, to)
					mu.Unlock()
					return
				}
				m.logger.Printf("📧 邮件已发送: %s", to)
			}(to)
		}
		wg.Wait()
		pending = failed
		if len(pending) > 0 {
			m.logger.Printf("⚠️ 第 %d 轮仍有 %d 个邮箱未发送成功: %s", round, len(pending), strings.Join(pending, ", "))
			time.Sleep(10 * time.Second)
		}
	}
	return pending
}

// PlaySound 后台播放提示音 repeat 次（mac afplay / Linux aplay|paplay / Windows PowerShell）
func PlaySound(path string, repeat int) {
	if _, err := os.Stat(path); err != nil {
		return
	}
	go func() {
		for i := 0; i < repeat; i++ {
			var cmd *exec.Cmd
			switch runtime.GOOS {
			case "darwin":
				cmd = exec.Command("afplay", path)
			case "windows":
				cmd = exec.Command("powershell", "-NoProfile", "-Command",
					fmt.Sprintf("(New-Object Media.SoundPlayer '%s').PlaySync()", strings.ReplaceAll(path, "'", "''")))
			default:
				cmd = exec.Command("aplay", "-q", path)
				if _, err := exec.LookPath("aplay"); err != nil {
					cmd = exec.Command("paplay", path)
				}
			}
			if cmd.Run() != nil {
				return
			}
		}
	}()
}
