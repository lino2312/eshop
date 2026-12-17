package browser

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"eshop/go-rush/internal/config"
)

// drissionReady 是 Python 就绪后打到 stdout 的一行 JSON。
type drissionReady struct {
	OK    bool   `json:"ok"`
	Port  int    `json:"port"`
	Title string `json:"title"`
	URL   string `json:"url"`
	Error string `json:"error"`
}

func envTruthy(key string) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func envFalsy(key string) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	return v == "0" || v == "false" || v == "no" || v == "off"
}

// useDrission 默认开启；GO_RUSH_DRISSION=0 可关掉回退到裸 Chrome。
func useDrission() bool {
	if envFalsy("GO_RUSH_DRISSION") {
		return false
	}
	if envTruthy("GO_RUSH_DRISSION") {
		return true
	}
	return true
}

func pythonCandidates() []string {
	if p := os.Getenv("GO_RUSH_PYTHON"); p != "" {
		return []string{p}
	}
	out := []string{}
	// 优先用随客户端安装的 venv
	for _, root := range drissionSearchRoots() {
		if runtime.GOOS == "windows" {
			out = append(out, filepath.Join(root, "python", "venv", "Scripts", "python.exe"))
		} else {
			out = append(out, filepath.Join(root, "python", "venv", "bin", "python3"))
			out = append(out, filepath.Join(root, "python", "venv", "bin", "python"))
		}
	}
	out = append(out, "python3", "python")
	return out
}

func drissionSearchRoots() []string {
	var roots []string
	if e := os.Getenv("GO_RUSH_HOME"); e != "" {
		roots = append(roots, e)
	}
	if exe, err := os.Executable(); err == nil {
		if abs, err2 := filepath.Abs(filepath.Dir(exe)); err2 == nil {
			roots = append(roots, abs)
			roots = append(roots, filepath.Dir(abs))
		}
	}
	if wd, err := os.Getwd(); err == nil {
		roots = append(roots, wd)
		roots = append(roots, filepath.Join(wd, "refactoring", "go-rush"))
	}
	roots = append(roots, ".")
	return roots
}

func findDrissionScript() (string, error) {
	if p := os.Getenv("GO_RUSH_DRISSION_SCRIPT"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("GO_RUSH_DRISSION_SCRIPT 不存在: %s", p)
	}
	names := []string{
		filepath.Join("python", "drission_launch.py"),
		"drission_launch.py",
	}
	for _, root := range drissionSearchRoots() {
		for _, n := range names {
			p := n
			if !filepath.IsAbs(n) {
				p = filepath.Join(root, n)
			}
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p, nil
			}
		}
	}
	return "", fmt.Errorf("找不到 drission_launch.py（可设 GO_RUSH_DRISSION_SCRIPT 或把 python/ 放到客户端目录）")
}

func findPythonWithDrission() (string, error) {
	var tried []string
	for _, cand := range pythonCandidates() {
		path, err := exec.LookPath(cand)
		if err != nil {
			if filepath.IsAbs(cand) {
				if _, err2 := os.Stat(cand); err2 != nil {
					continue
				}
				path = cand
			} else {
				continue
			}
		}
		tried = append(tried, path)
		cmd := exec.Command(path, "-c", "import DrissionPage; print('ok')")
		out, err := cmd.CombinedOutput()
		if err == nil && strings.Contains(string(out), "ok") {
			return path, nil
		}
	}
	if len(tried) == 0 {
		return "", fmt.Errorf("找不到 python3")
	}
	return "", fmt.Errorf("python 未安装 DrissionPage（已试: %s）。请: pip install -r python/requirements.txt", strings.Join(tried, ", "))
}

// startChromeViaDrission 用 DrissionPage 起浏览器并等人机；成功后 Chrome 仍由 Python 进程托管。
func startChromeViaDrission(parent context.Context, o Options) (cmd *exec.Cmd, port int, err error) {
	py, err := findPythonWithDrission()
	if err != nil {
		return nil, 0, err
	}
	script, err := findDrissionScript()
	if err != nil {
		return nil, 0, err
	}
	port, err = freePort()
	if err != nil {
		return nil, 0, err
	}
	start := o.StartURL
	if start == "" {
		start = "about:blank"
	}
	args := []string{
		script,
		"--port", strconv.Itoa(port),
		"--user-data-dir", o.ProfileDir,
		"--url", start,
		"--window-x", strconv.Itoa(o.WindowX),
		"--window-y", strconv.Itoa(o.WindowY),
		"--window-w", strconv.Itoa(windowSize(o.WindowW, 900)),
		"--window-h", strconv.Itoa(windowSize(o.WindowH, 800)),
		"--cf-timeout", strconv.FormatFloat(config.CFWaitTimeout.Seconds(), 'f', 0, 64),
	}
	if o.ProxyLocal != "" {
		args = append(args, "--proxy", "http://"+o.ProxyLocal)
	}

	cmd = exec.CommandContext(parent, py, args...)
	setProcessGroup(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, 0, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, 0, err
	}
	if err := cmd.Start(); err != nil {
		return nil, 0, err
	}

	// 把 Python 日志转到本账号 logger
	go pipeDrissionLog(stderr, o.Logger, o.Email)

	ready, err := readDrissionReady(stdout, config.CFWaitTimeout+30*time.Second)
	if err != nil {
		_ = stdin.Close()
		killChromeTree(cmd)
		return nil, 0, err
	}
	if !ready.OK {
		_ = stdin.Close()
		killChromeTree(cmd)
		msg := ready.Error
		if msg == "" {
			msg = "DrissionPage 启动/验证失败"
		}
		return nil, 0, fmt.Errorf("%s", msg)
	}
	if ready.Port > 0 {
		port = ready.Port
	}
	registerDrissionStdin(cmd.Process.Pid, stdin)

	if o.Logger != nil {
		o.Logger.Printf("✅ DrissionPage 人机已通过，接管调试口 %d（%s）", port, py)
	}
	return cmd, port, nil
}

func pipeDrissionLog(r io.Reader, lg *log.Logger, email string) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if lg != nil {
			lg.Printf("[drission] %s", line)
		} else {
			fmt.Fprintf(os.Stderr, "[drission %s] %s\n", email, line)
		}
	}
}

func readDrissionReady(r io.Reader, timeout time.Duration) (drissionReady, error) {
	type result struct {
		v   drissionReady
		err error
	}
	ch := make(chan result, 1)
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || !strings.HasPrefix(line, "{") {
				continue
			}
			var v drissionReady
			if err := json.Unmarshal([]byte(line), &v); err != nil {
				ch <- result{err: fmt.Errorf("解析 DrissionPage 输出失败: %w (%s)", err, line)}
				return
			}
			ch <- result{v: v}
			return
		}
		if err := sc.Err(); err != nil {
			ch <- result{err: fmt.Errorf("读 DrissionPage 输出: %w", err)}
			return
		}
		ch <- result{err: fmt.Errorf("DrissionPage 进程结束且未返回就绪状态")}
	}()
	select {
	case res := <-ch:
		return res.v, res.err
	case <-time.After(timeout):
		return drissionReady{}, fmt.Errorf("等待 DrissionPage 就绪超时（%v）", timeout)
	}
}
