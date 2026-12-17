package browser

import (
	"io"
	"sync"
)

var drissionStdin sync.Map // pid int -> io.WriteCloser

func registerDrissionStdin(pid int, w io.WriteCloser) {
	if pid <= 0 || w == nil {
		return
	}
	drissionStdin.Store(pid, w)
}

func quitDrission(cmdPid int) {
	if cmdPid <= 0 {
		return
	}
	v, ok := drissionStdin.LoadAndDelete(cmdPid)
	if !ok {
		return
	}
	w, _ := v.(io.WriteCloser)
	if w == nil {
		return
	}
	_, _ = io.WriteString(w, "quit\n")
	_ = w.Close()
}
