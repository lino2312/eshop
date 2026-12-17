// Package supervisor 按客户端提交的账号拉起本机抢购工人（Chrome 跑在本进程所在机器）。
package supervisor

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"eshop/go-rush/internal/accounts"
	"eshop/go-rush/internal/api"
	"eshop/go-rush/internal/auth"
	"eshop/go-rush/internal/flow"
	"eshop/go-rush/internal/hub"
	"eshop/go-rush/internal/notify"
)

// Config 工人启动参数。
type Config struct {
	Logger      *log.Logger
	Out         io.Writer
	Dir         string
	AccountFile string // 密码误填成邮箱时，从这里回退
	ProxyFile   string
	ProxyMode   string // on / off
	Check10     float64
	WSURL       string // 工人连接的中心 ws，如 ws://127.0.0.1:8686/ws
	SoftAuth    bool   // true：无授权文件不阻断（本机客户端）
	Mailer      *notify.Mailer
}

// Supervisor 按 Start 请求启停工人；再次 Start 会取消上一轮。
type Supervisor struct {
	cfg Config

	mu     sync.Mutex
	cancel context.CancelFunc
}

func New(cfg Config) *Supervisor {
	if cfg.Check10 <= 0 {
		cfg.Check10 = 0 // jobsFrom 会回退到请求里的值
	}
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(cfg.Out, "[sup] ", log.LstdFlags)
	}
	return &Supervisor{cfg: cfg}
}

func (s *Supervisor) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}

type workerJob struct {
	Account accounts.Account
	Target  api.Target
	Check10 float64
}

// Start 校验账号并异步拉起工人。返回给客户端的说明文案。
func (s *Supervisor) Start(parent context.Context, hubSrv *hub.Server, req hub.StartRequest) (string, error) {
	jobs, err := s.jobsFrom(req)
	if err != nil {
		return "", err
	}
	var ac *auth.Client
	if s.cfg.SoftAuth {
		ac, err = LoadAuthLocal(s.cfg.Dir, s.cfg.Logger)
	} else {
		// 本机正式包：内置授权，校验失败直接拒绝开启
		ac, err = auth.LoadPreferEmbedded(s.cfg.Logger)
		if err != nil {
			return "", fmt.Errorf("加载授权失败: %w", err)
		}
		if err := ac.Verify(); err != nil {
			return "", fmt.Errorf("授权校验失败: %w", err)
		}
		s.cfg.Logger.Printf("✅ 授权通过")
	}
	if err != nil {
		return "", err
	}
	var proxy *accounts.Proxy
	if s.cfg.ProxyMode == "on" {
		p, perr := accounts.LoadProxy(s.cfg.ProxyFile)
		if perr != nil || p == nil {
			s.cfg.Logger.Printf("⚠️ 代理未就绪（%v），改为直连", perr)
		} else {
			proxy = p
		}
	}
	desc := SummarizeJobs(jobs)
	if hubSrv != nil {
		hubSrv.SetTarget(flow.Spec(jobs[0].Target), desc)
	}

	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
	}
	wctx, cancel := context.WithCancel(parent)
	s.cancel = cancel
	s.mu.Unlock()

	go runWorkers(wctx, s.cfg.Logger, s.cfg.Out, s.cfg.WSURL, jobs, proxy, ac, s.cfg.Mailer)
	msg := fmt.Sprintf("已开启 %d 个账号：%s。本机 Chrome 会登录并监控；抢到后自动打开付款页。", len(jobs), desc)
	if !s.cfg.SoftAuth {
		msg = "✅ 授权已通过。" + msg
	}
	return msg, nil
}

func SummarizeJobs(jobs []workerJob) string {
	parts := make([]string, 0, len(jobs))
	for _, j := range jobs {
		parts = append(parts, j.Account.Email+"→"+j.Target.String())
	}
	return strings.Join(parts, "；")
}

func (s *Supervisor) jobsFrom(req hub.StartRequest) ([]workerJob, error) {
	defCheck := req.Check10
	if defCheck == 0 {
		defCheck = s.cfg.Check10
	}
	if defCheck == 0 {
		defCheck = 13
	}
	if defCheck < 0 {
		return nil, fmt.Errorf("库存检查间隔无效")
	}
	var jobs []workerJob
	seen := map[string]bool{}
	for _, a := range req.Accounts {
		email := strings.TrimSpace(a.Email)
		pass := strings.TrimSpace(a.Password)
		if email == "" && pass == "" {
			continue
		}
		if !strings.Contains(email, "@") || pass == "" {
			return nil, fmt.Errorf("每个账号都要填写邮箱和密码")
		}
		if seen[email] {
			continue
		}
		seen[email] = true
		spec := hub.TargetSpec{
			Product: firstNonEmpty(a.Product, req.Target.Product),
			Color:   firstNonEmpty(a.Color, req.Target.Color),
			Storage: firstNonEmpty(a.Storage, req.Target.Storage),
		}
		tg, err := flow.ResolveTarget(spec)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", email, err)
		}
		check10 := a.Check10
		if check10 == 0 {
			check10 = defCheck
		}
		if check10 < 0 {
			return nil, fmt.Errorf("%s: 库存检查间隔无效", email)
		}
		jobs = append(jobs, workerJob{
			Account: accounts.Account{Email: email, Password: pass},
			Target:  tg,
			Check10: check10,
		})
	}
	if len(jobs) == 0 {
		return nil, fmt.Errorf("请至少填写一个账号")
	}
	accs := make([]accounts.Account, len(jobs))
	for i := range jobs {
		accs[i] = jobs[i].Account
	}
	accs, err := s.replacePasswordCopiedFromEmail(accs)
	if err != nil {
		return nil, err
	}
	for i := range jobs {
		jobs[i].Account = accs[i]
	}
	return jobs, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (s *Supervisor) replacePasswordCopiedFromEmail(accs []accounts.Account) ([]accounts.Account, error) {
	need := false
	for _, a := range accs {
		if a.Password == a.Email {
			need = true
			break
		}
	}
	if !need {
		for _, a := range accs {
			s.cfg.Logger.Printf("账号 %s 使用提交的密码，长度 %d", a.Email, len(a.Password))
		}
		return accs, nil
	}
	fileAccs, err := accounts.Load(s.cfg.AccountFile)
	if err != nil {
		return nil, fmt.Errorf("提交的密码与邮箱相同，且读取账号文件失败: %w", err)
	}
	byEmail := map[string]string{}
	for _, a := range fileAccs {
		byEmail[a.Email] = a.Password
	}
	for i := range accs {
		if accs[i].Password != accs[i].Email {
			s.cfg.Logger.Printf("账号 %s 使用提交的密码，长度 %d", accs[i].Email, len(accs[i].Password))
			continue
		}
		pw := byEmail[accs[i].Email]
		if pw == "" || pw == accs[i].Email {
			return nil, fmt.Errorf("账号 %s 提交的密码与邮箱相同，账号文件里没有可用密码", accs[i].Email)
		}
		s.cfg.Logger.Printf("账号 %s 提交的密码与邮箱相同（长度 %d），改用账号文件中的密码（长度 %d）", accs[i].Email, len(accs[i].Email), len(pw))
		accs[i].Password = pw
	}
	return accs, nil
}

// LoadAuth 读取授权；RUSH_SKIP_AUTH=1 时跳过。本机模式也可传 skipMissing=true 在无文件时跳过。
func LoadAuth(dir string, logger *log.Logger) (*auth.Client, error) {
	if os.Getenv("RUSH_SKIP_AUTH") == "1" {
		logger.Printf("⚠️ 已跳过授权校验（RUSH_SKIP_AUTH=1）")
		return nil, nil
	}
	c, err := auth.Load(dir)
	if err != nil {
		return nil, fmt.Errorf("读取授权失败: %w", err)
	}
	if err := c.Verify(); err != nil {
		return nil, err
	}
	logger.Printf("✅ 授权通过")
	return c, nil
}

// LoadAuthLocal 本机客户端：无授权文件时警告并跳过，不阻断开启。
func LoadAuthLocal(dir string, logger *log.Logger) (*auth.Client, error) {
	if os.Getenv("RUSH_SKIP_AUTH") == "1" {
		logger.Printf("⚠️ 已跳过授权校验（RUSH_SKIP_AUTH=1）")
		return nil, nil
	}
	c, err := auth.Load(dir)
	if err != nil {
		logger.Printf("⚠️ 无授权或不完整（%v），本机模式继续运行", err)
		return nil, nil
	}
	if err := c.Verify(); err != nil {
		logger.Printf("⚠️ 授权校验失败（%v），本机模式继续运行", err)
		return nil, nil
	}
	logger.Printf("✅ 授权通过")
	return c, nil
}

func runWorkers(ctx context.Context, logger *log.Logger, out io.Writer, wsURL string, jobs []workerJob, proxy *accounts.Proxy, ac *auth.Client, mailer *notify.Mailer) {
	for ctx.Err() == nil {
		logger.Printf("启动 %d 个抢购工人：%s", len(jobs), SummarizeJobs(jobs))
		var wg sync.WaitGroup
		for i, job := range jobs {
			wg.Add(1)
			go func(i int, job workerJob) {
				defer wg.Done()
				runOne(ctx, out, i, job, proxy, wsURL, ac, mailer)
			}(i, job)
			sleep(ctx, time.Second)
		}
		wg.Wait()
		if ctx.Err() != nil {
			return
		}
		logger.Printf("⚠️ 全部工人已退出，15 秒后重新拉起")
		sleep(ctx, 15*time.Second)
	}
}

func runOne(ctx context.Context, out io.Writer, i int, job workerJob, proxy *accounts.Proxy, wsURL string, ac *auth.Client, mailer *notify.Mailer) {
	a := job.Account
	tg := job.Target
	check10 := job.Check10
	lg := log.New(out, fmt.Sprintf("[工人%d %s] ", i+1, a.Email), log.LstdFlags)
	for ctx.Err() == nil {
		attemptCtx, cancel := context.WithCancel(ctx)
		hc := hub.Dial(attemptCtx, wsURL, a.Email, hub.RoleMonitor, lg)
		_, err := hc.WaitTarget(attemptCtx, 30*time.Second)
		if err != nil {
			cancel()
			lg.Printf("❌ 连中心失败: %v，15 秒后重试", err)
			sleep(ctx, 15*time.Second)
			continue
		}
		err = flow.Run(attemptCtx, flow.Options{
			Index: i, Account: a, Proxy: proxy, Target: tg,
			Role: hub.RoleMonitor, Check10: check10,
			Hub: hc, Auth: ac, Mailer: mailer,
			Logger: lg,
		})
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			lg.Printf("❌ %v", err)
		}
		lg.Printf("工人结束，20 秒后重新开始")
		sleep(ctx, 20*time.Second)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// LocalWSURL 把 listen 地址转成 ws:// 给工人/本机 payer 用。
func LocalWSURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "ws://127.0.0.1" + addr + "/ws"
	}
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		host = "127.0.0.1"
	}
	return "ws://" + net.JoinHostPort(host, port) + "/ws"
}
