package config

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	Site              = "https://eshop.hkcsl.com"
	HomePage          = Site + "/zh_HK/" // 对齐旧版：先开首页等 CF 自动放行，再进登录页
	APIBase           = "/on/demandware.store/Sites-hkt-hk-Site/zh_HK/"
	LoginPage         = Site + APIBase + "Login-Show"
	LoginSubmitPath   = APIBase + "Login-Submit"
	LoginSwitchPath   = APIBase + "Login-Switch"
	CartPage          = Site + "/zh_HK/cart"
	CheckoutPage      = Site + APIBase + "Checkout-Begin?stage=payment"
	PaymentURLPrefix  = "https://onepayment.pccw.com/ecom/web/v2/pay?p="
	HonorURL          = Site + "/zh_HK/HONOR/2474761scol.html"
	AddCartAPI        = Site + APIBase + "Cart-AddProduct"
	VariationAPI      = APIBase + "Product-Variation"
	CartAddPath       = APIBase + "Cart-AddProduct"
	MiniCartPath      = APIBase + "Cart-MiniCartShow"
	UpdateQtyPath     = APIBase + "Cart-UpdateQuantity"
	RemoveLinePath    = APIBase + "Cart-RemoveProductLineItem"
	CheckoutBegin     = APIBase + "Checkout-Begin"
	SetPaymentPath    = APIBase + "Checkout-SetPaymentInstrument"
	PlaceOrderPath    = APIBase + "CheckoutServices-PlaceOrder"
	HonorPID          = "2474761scol"
	Check10Seconds    = 13.0 // 默认每多少秒检查10次库存，与 csl0253/rush_buy.py 一致；7 秒在服务器 IP 上几次就 429
	BlockedBackoff    = 5 * time.Second
	CFWaitTimeout     = 180 * time.Second
	CFAutoWait        = 45 * time.Second // 先静默等 Turnstile 自动过，再提示人手点
	OrderQuantity     = 2
	ScavengeInterval  = 500 * time.Millisecond // 捡漏：轮询结账/提交间隔（对齐旧版）
	PayKeepAliveEvery = 40                     // 监控每查这么多次库存，检查一次结账页是否还在
	PageRefreshEvery  = 30 * time.Minute       // 监控中定时刷新商品主页，保持会话/CF 新鲜
)

var NotifyEmails = []string{
	"k2049@qq.com",
	"leontang2010@gmail.com",
	"jimmy1231cwec@gmail.com",
	"felix8889990001111@gmail.com",
}

// StorageOptions: 菜单编号 -> (显示名, data-id)
var StorageOptions = map[string]Option{
	"1": {Name: "256GB", Value: "1025"},
	"2": {Name: "512GB", Value: "1026"},
	"3": {Name: "1TB", Value: "1027"},
	"4": {Name: "2TB", Value: "4697"},
}

type Option struct {
	Name  string
	Value string
}

type Product struct {
	Name     string
	Master   string
	URL      string
	Colors   map[string]Option
	Variants map[[2]string]string // [color, storage] -> variant pid
}

var proColors = map[string]Option{
	"1": {Name: "銀色", Value: "927"},
	"2": {Name: "宇宙橙色", Value: "31033"},
	"3": {Name: "深墨藍色", Value: "31034"},
}

var ip18Colors = map[string]Option{
	"1": {Name: "黑色", Value: "25"},
	"2": {Name: "銀色", Value: "927"},
	"3": {Name: "布根地紅色", Value: "33609"},
	"4": {Name: "冰川色", Value: "33610"},
}

// Products 菜单与 csl0253/rush_buy.py goods_options 对齐（含 iPhone 18）
var Products = map[string]Product{
	"1": {
		Name: "iphone_17_pro_max", Master: "IP17_promaxscol",
		URL: Site + "/zh_HK/apple/iPhone/IP17_promaxscol.html", Colors: proColors,
	},
	"2": {
		Name: "iphone_17_pro", Master: "IP17_proscol",
		URL: Site + "/zh_HK/apple/iPhone/IP17_proscol.html", Colors: proColors,
	},
	"3": {
		Name: "iphone_17", Master: "IP17scol",
		URL: Site + "/zh_HK/apple/IP17scol.html",
		Colors: map[string]Option{
			"1": {Name: "黑色", Value: "25"}, "2": {Name: "白色", Value: "962"},
			"3": {Name: "藍色", Value: "16827"}, "4": {Name: "薰衣草紫色", Value: "15121"},
			"5": {Name: "鼠尾草綠色", Value: "31032"},
		},
	},
	"4": {
		Name: "iphone_17_promax_and_airpods_pro_3", Master: "P3_IP17_promaxscol",
		URL: Site + "/zh_HK/apple/iPhone/P3_IP17_promaxscol.html", Colors: proColors,
	},
	"5": {
		Name: "iphone_17_pro_and_airpods_pro_3", Master: "P3_IP17_proscol",
		URL: Site + "/zh_HK/apple/iPhone/P3_IP17_proscol.html", Colors: proColors,
	},
	"6": {
		Name: "iphone_18_pro_max", Master: "IP18_promaxscol",
		URL: Site + "/zh_HK/apple/iPhone/IP18_promaxscol.html", Colors: ip18Colors,
	},
	"7": {
		Name: "iphone_18_pro", Master: "IP18_proscol",
		URL: Site + "/zh_HK/apple/iPhone/IP18_proscol.html", Colors: ip18Colors,
	},
}

// ProductKeys 菜单顺序
var ProductKeys = []string{"1", "2", "3", "4", "5", "6", "7"}

// SortedKeys 返回 "1","2",... 数字顺序的键
func SortedKeys(m map[string]Option) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, _ := strconv.Atoi(keys[i])
		b, _ := strconv.Atoi(keys[j])
		return a < b
	})
	return keys
}

// FindByValue 按 data-id 反查菜单项
func FindByValue(m map[string]Option, value string) (Option, bool) {
	for _, o := range m {
		if o.Value == value {
			return o, true
		}
	}
	return Option{}, false
}

// AppDir 放 account.txt / proxy.txt / auth.json / smtp.json / 日志的目录。
// 优先 RUSH_HOME；否则可执行文件所在目录和当前目录里，哪个有 account.txt 用哪个。
func AppDir() string {
	if d := os.Getenv("RUSH_HOME"); d != "" {
		return d
	}
	var dirs []string
	if exe, err := os.Executable(); err == nil && !strings.Contains(exe, "go-build") {
		d := filepath.Dir(exe)
		dirs = append(dirs, d)
		// 安装成 /opt/go-rush/bin/rush 时，配置在上一级
		if filepath.Base(d) == "bin" {
			dirs = append(dirs, filepath.Dir(d))
		}
	}
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, wd)
	}
	for _, d := range dirs {
		if _, err := os.Stat(filepath.Join(d, "auth.json")); err == nil {
			return d
		}
		if _, err := os.Stat(filepath.Join(d, "account.txt")); err == nil {
			return d
		}
	}
	if len(dirs) > 0 {
		return dirs[0]
	}
	return "."
}

// PhoneModel 'iPhone 18 Pro Max' / 'iphone_18_pro_max' -> "iphone18promax"；套装或非 iPhone 返回 ""
func PhoneModel(name string) string {
	s := strings.ToLower(name)
	if strings.Contains(s, "airpods") {
		return ""
	}
	m := phoneRe.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	return "iphone" + m[1] + strings.NewReplacer(" ", "", "_", "").Replace(m[2])
}

var phoneRe = regexp.MustCompile(`iphone[\s_]*(\d+)[\s_]*(pro[\s_]*max|pro|plus|air)?`)

// ParseCheck10 把输入解析成"每多少秒检查10次"；空输入返回默认值，非数字或负数 ok=false
func ParseCheck10(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Check10Seconds, true
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 || v != v || v > 1e6 {
		return 0, false
	}
	return v, true
}

// CheckPeriod 每次检查从开始到下一次开始的间隔
func CheckPeriod(secondsPer10 float64) time.Duration {
	if secondsPer10 <= 0 {
		return 0
	}
	return time.Duration(secondsPer10 / 10 * float64(time.Second))
}

// DWKey 站点 dwvar_ 参数里下划线写成双下划线
func DWKey(master string) string {
	out := make([]byte, 0, len(master)+4)
	for i := 0; i < len(master); i++ {
		if master[i] == '_' {
			out = append(out, '_', '_')
		} else {
			out = append(out, master[i])
		}
	}
	return string(out)
}
