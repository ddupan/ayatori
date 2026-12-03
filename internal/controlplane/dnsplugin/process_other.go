//go:build !linux

package dnsplugin

import "os/exec"

// dieWithParent 只在 Linux 上有效；控制面只部署在 Linux。
func dieWithParent(*exec.Cmd) {}
