package flow

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"eshop/go-rush/internal/api"
	"eshop/go-rush/internal/config"
	"eshop/go-rush/internal/hub"
)

var stdin = bufio.NewReader(os.Stdin)

func Prompt(msg string) string {
	fmt.Print(msg)
	s, _ := stdin.ReadString('\n')
	return strings.TrimSpace(s)
}

func choose(title string, keys []string, label func(string) string) string {
	fmt.Println("\n" + title)
	for _, k := range keys {
		fmt.Printf("  %s. %s\n", k, label(k))
	}
	for {
		in := Prompt("请输入编号: ")
		for _, k := range keys {
			if in == k {
				return k
			}
		}
		fmt.Println("输入无效，请重新输入")
	}
}

// SessionOpts 交互菜单选出的运行方式（对齐旧版：测试模式 / 正常 / 捡漏）
type SessionOpts struct {
	DryRun   bool
	Scavenge bool
	Pair     bool // 双账号协作：本机起中心
	Target   api.Target
	Check10  float64
}

// AskSession 无命令行参数时的完整菜单
func AskSession() SessionOpts {
	fmt.Println("\n是否在测试模式：")
	fmt.Println("  1. 不是")
	fmt.Println("  2. 是（只登录/预结账/监控，有货不加购不下单）")
	dry := Prompt("请输入 (1-2，默认1): ") == "2"

	fmt.Println("\n请选择运行模式:")
	fmt.Println("  1. 正常抢购模式")
	fmt.Println("  2. CSL捡漏模式（跳过库存，轮询结账页提交；购物车里需已有要买的货）")
	fmt.Println("  3. 双账号协作（本机起中心：账号1监控+加购，其余只等广播）")
	mode := Prompt("请输入模式 (1-3，默认1): ")
	if mode == "" {
		mode = "1"
	}

	o := SessionOpts{DryRun: dry, Check10: config.Check10Seconds}
	switch mode {
	case "2":
		o.Scavenge = true
		fmt.Printf("\n已选择: CSL捡漏模式（每 %v 轮询结账页）\n", config.ScavengeInterval)
		// 捡漏仍选一个机型，供预结账校验购物车里是否串了别的手机
		o.Target = ChooseTarget()
	case "3":
		o.Pair = true
		fmt.Println("\n已选择: 双账号协作")
		o.Target = ChooseTarget()
		o.Check10 = AskCheck10()
	default:
		o.Target = ChooseTarget()
		o.Check10 = AskCheck10()
	}
	return o
}

// ChooseTarget 交互选择 机型/颜色/容量
func ChooseTarget() api.Target {
	pk := choose("请选择商品:", config.ProductKeys, func(k string) string {
		p := config.Products[k]
		return p.Name + "  (" + p.Master + ")"
	})
	p := config.Products[pk]
	ck := choose("请选择颜色:", config.SortedKeys(p.Colors), func(k string) string { return p.Colors[k].Name })
	sk := choose("请选择容量:", config.SortedKeys(config.StorageOptions), func(k string) string { return config.StorageOptions[k].Name })
	return api.Target{Key: pk, Product: p, Color: p.Colors[ck].Value, Storage: config.StorageOptions[sk].Value}
}

// AskCheck10 询问每多少秒检查10次库存，输入无效就重新问
func AskCheck10() float64 {
	for {
		in := Prompt(fmt.Sprintf("\n请输入每多少秒检查10次库存 (直接回车默认 %g 秒): ", config.Check10Seconds))
		if v, ok := config.ParseCheck10(in); ok {
			return v
		}
		fmt.Println("错误：请输入不小于 0 的数字，例如 7")
	}
}

// ResolveTarget 命令行/中心服务器给的规格 → Target。color/storage 可以是菜单编号或 data-id
func ResolveTarget(spec hub.TargetSpec) (api.Target, error) {
	p, ok := config.Products[spec.Product]
	if !ok {
		return api.Target{}, fmt.Errorf("商品编号 %q 不存在（可选 1-7）", spec.Product)
	}
	color, ok := resolveOpt(p.Colors, spec.Color)
	if !ok {
		return api.Target{}, fmt.Errorf("颜色 %q 不属于 %s", spec.Color, p.Name)
	}
	storage, ok := resolveOpt(config.StorageOptions, spec.Storage)
	if !ok {
		return api.Target{}, fmt.Errorf("容量 %q 无效", spec.Storage)
	}
	return api.Target{Key: spec.Product, Product: p, Color: color, Storage: storage}, nil
}

func resolveOpt(m map[string]config.Option, v string) (string, bool) {
	if o, ok := config.FindByValue(m, v); ok {
		return o.Value, true
	}
	if o, ok := m[v]; ok {
		return o.Value, true
	}
	return "", false
}

func Spec(t api.Target) hub.TargetSpec {
	return hub.TargetSpec{Product: t.Key, Color: t.Color, Storage: t.Storage}
}

// sameTarget 判断广播里的机型是否与本账号目标一致（商品/颜色/容量都对上才一起抢）。
func sameTarget(spec hub.TargetSpec, t api.Target) bool {
	want := Spec(t)
	if spec.Product != "" && spec.Product != want.Product {
		return false
	}
	if spec.Color != "" && spec.Color != want.Color {
		return false
	}
	if spec.Storage != "" && spec.Storage != want.Storage {
		return false
	}
	return true
}
