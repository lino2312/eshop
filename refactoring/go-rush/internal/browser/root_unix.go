//go:build !windows

package browser

import "os"

func runningAsRoot() bool { return os.Geteuid() == 0 }
