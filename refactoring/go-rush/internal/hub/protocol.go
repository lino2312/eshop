// Package hub 中心服务器：远端调度 + 支付推送。
//
// 典型拆分：
//   - 服务器上跑 rush 工人（monitor/buyer）做登录/监控/加车/下单；
//   - 用户本机跑 payclient（role=payer），只收支付地址并打开浏览器付款。
//
// 中心自己不直接访问 eshop（过不了 Cloudflare）。
package hub

const (
	TypeHello  = "hello"  // 客户端 → 中心：上线（account, role, state）
	TypeTarget = "target" // 中心 → 客户端：本次要抢的机型
	TypeState  = "state"  // 客户端 → 中心：状态变化
	TypeStock  = "stock"  // 客户端 → 中心：每次库存查询（有货/无货都报）
	TypeBuy    = "buy"    // 中心 → monitor/buyer：立即加购
	TypeResult = "result" // 抢购工人 → 中心：下单结果（ok, detail, subject/body 用于邮件）
	TypePay    = "pay"    // 中心 → payer：请打开支付页付款（payment_url, amount, name）
	TypeStart  = "start"  // 本机客户端 → 中心：提交账号和抢购配置并开启
	TypeAck    = "ack"    // 中心 → 本机客户端：开启结果（ok, detail）。detail 不得含密码

	RoleMonitor = "monitor"
	RoleBuyer   = "buyer"
	RolePayer   = "payer" // 本地客户端：提交配置、听通知、打开付款页
)

// AccountCred 本机客户端提交的登录账号。
// 密码只用于服务器登录官网，不进状态页、不写日志。
// Product/Color/Storage/Check10 可按账号单独设置；留空时回退到 StartRequest 顶层默认值。
type AccountCred struct {
	Email    string  `json:"email"`
	Password string  `json:"password"`
	Product  string  `json:"product,omitempty"`
	Color    string  `json:"color,omitempty"`
	Storage  string  `json:"storage,omitempty"`
	Check10  float64 `json:"check10,omitempty"`
}

// StartRequest 客户端点开启时交给服务器的一份配置。
// Target/Check10 是兼容旧客户端的全局默认；新客户端在每个 AccountCred 里带自己的机型。
type StartRequest struct {
	Target   TargetSpec
	Accounts []AccountCred
	Check10  float64
}

// TargetSpec 机型规格：菜单编号 + data-id
type TargetSpec struct {
	Product string `json:"product"`
	Color   string `json:"color"`
	Storage string `json:"storage"`
}

func (t TargetSpec) Key() string {
	return t.Product + "|" + t.Color + "|" + t.Storage
}

type Msg struct {
	Type       string        `json:"type"`
	Account    string        `json:"account,omitempty"`
	Role       string        `json:"role,omitempty"`
	State      string        `json:"state,omitempty"`
	Target     *TargetSpec   `json:"target,omitempty"`
	InStock    bool          `json:"in_stock"`
	Blocked    bool          `json:"blocked,omitempty"`
	Checks     int           `json:"checks,omitempty"`
	Variant    string        `json:"variant,omitempty"`
	Name       string        `json:"name,omitempty"`
	OK         bool          `json:"ok,omitempty"`
	Detail     string        `json:"detail,omitempty"`
	PaymentURL string        `json:"payment_url,omitempty"`
	Amount     string        `json:"amount,omitempty"`
	Subject    string        `json:"subject,omitempty"`
	Body       string        `json:"body,omitempty"`
	From       string        `json:"from,omitempty"`
	Time       int64         `json:"time,omitempty"`
	Accounts   []AccountCred `json:"accounts,omitempty"`
	Check10    float64       `json:"check10,omitempty"`
}
