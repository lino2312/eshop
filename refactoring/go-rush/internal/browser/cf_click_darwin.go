//go:build darwin

package browser

import (
	"fmt"
	"log"
	"os/exec"
	"strings"
	"time"
)

// tryPassCFOutsideCDP 在未接管（无 chromedp）时，用系统级操作帮过 Cloudflare。
// 不能用 CDP 点选框（一点控件就失效）；macOS 用 AppleScript / 鼠标坐标点。
func tryPassCFOutsideCDP(lg *log.Logger, attempt int) {
	if attempt == 1 {
		_ = chromeAppleScript(`tell application "Google Chrome" to reload active tab of front window`)
		if lg != nil {
			lg.Printf("🔄 刷新一次页面，尝试让人机自动放行…")
		}
		time.Sleep(2 * time.Second)
	}
	// 在验证窗常见位置点几次（Turnstile 勾选框多在卡片左侧）
	if err := clickChromeCFCheckbox(lg); err != nil && lg != nil && attempt <= 2 {
		lg.Printf("⚠️ 自动点人机未成功（%v）。若提示辅助功能权限，请到 系统设置→隐私与安全性→辅助功能 允许「终端」或 payclient", err)
	}
}

func chromeAppleScript(script string) error {
	out, err := exec.Command("osascript", "-e", script).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func clickChromeCFCheckbox(lg *log.Logger) error {
	// 把 Chrome 提到前台，再对「Just a moment / eshop」窗口点候选坐标
	script := `
tell application "Google Chrome" to activate
delay 0.25
tell application "System Events"
  tell process "Google Chrome"
    set frontmost to true
    set wins to windows
    if (count of wins) is 0 then return "no-window"
    set win to missing value
    repeat with w in wins
      try
        set t to name of w as text
        if t contains "Just a moment" or t contains "請稍候" or t contains "请稍候" or t contains "eshop" or t contains "csl" then
          set win to w
          exit repeat
        end if
      end try
    end repeat
    if win is missing value then set win to front window
    set {wx, wy} to position of win
    set {ww, wh} to size of win
    -- 候选点：卡片内左侧勾选区域（相对窗口）
    set pts to {{110, 280}, {120, 320}, {140, 360}, {160, 300}, {100, 400}, {ww / 2, 320}}
    repeat with p in pts
      set cx to wx + (item 1 of p)
      set cy to wy + (item 2 of p)
      click at {cx, cy}
      delay 0.35
    end repeat
  end tell
end tell
return "ok"
`
	out, err := exec.Command("osascript", "-e", script).CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if err != nil {
		return fmt.Errorf("%v (%s)", err, msg)
	}
	if lg != nil {
		lg.Printf("🖱️ 已尝试系统级点击人机勾选框")
	}
	return nil
}
