package dnsplugin

import (
	"os/exec"
	"syscall"
)

// dieWithParent 让子进程在主进程退出时收到 SIGKILL，不留孤儿。内核按创建它的线程判断：Go 运行时
// 只在锁定线程的 goroutine 退出时结束线程，这里不锁定线程。
func dieWithParent(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
}
