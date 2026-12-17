# go-rush — 本机纯客户端（payclient）

对照已跑通的 `csl0253/rush_buy.py`，用 Go 做本机抢购客户端：本机开 Chrome，登录 / 监控 / 加车 / 下单，抢到后打开付款页。

## 目录

```
go-rush/
├── cmd/payclient/   # 本机客户端入口
├── bin/payclient    # 编译产物
├── python/          # Drission 启动脚本（过 CF 用）
└── internal/...     # 业务逻辑
```

## 用法

```bash
go build -o bin/payclient ./cmd/payclient
./bin/payclient
# 浏览器打开 http://127.0.0.1:8787/
```

人机验证在本机 Chrome 窗口里点；不绕过 Cloudflare。
