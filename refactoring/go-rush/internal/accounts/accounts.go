package accounts

import (
	"bufio"
	"fmt"
	"os"
	"strings"
)

type Account struct {
	Email    string
	Password string
}

// Proxy 上游 HTTP 代理，proxy.txt 格式 IP:端口:用户名:密码（无认证时只有 IP:端口）
type Proxy struct {
	Host string
	Port string
	User string
	Pass string
}

func (p Proxy) Addr() string { return p.Host + ":" + p.Port }

// Load 读取 account.txt，每行 邮箱——密码，# 开头为注释
func Load(path string) ([]Account, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Account
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\ufeff"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		email, pass, ok := strings.Cut(line, "——")
		if !ok {
			return nil, fmt.Errorf("account.txt 格式错误（应为 邮箱——密码）: %s", strings.SplitN(line, "—", 2)[0])
		}
		out = append(out, Account{Email: strings.TrimSpace(email), Password: strings.TrimSpace(pass)})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s 中没有账号", path)
	}
	return out, nil
}

// LoadProxy 读取 proxy.txt 第一条有效行；文件不存在或为空返回 nil
func LoadProxy(path string) (*Proxy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "\ufeff"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return ParseProxy(line)
	}
	return nil, nil
}

func ParseProxy(s string) (*Proxy, error) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	switch {
	case len(parts) == 2:
		return &Proxy{Host: parts[0], Port: parts[1]}, nil
	case len(parts) >= 4:
		return &Proxy{Host: parts[0], Port: parts[1], User: parts[2], Pass: strings.Join(parts[3:], ":")}, nil
	}
	return nil, fmt.Errorf("代理格式错误，应为 IP:端口:用户名:密码")
}
