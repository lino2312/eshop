//go:build !darwin

package browser

import "log"

func tryPassCFOutsideCDP(lg *log.Logger, attempt int) {
	_ = lg
	_ = attempt
}
