//go:build !unix

package mcp

import "os/exec"

func setDetachedSysProcAttr(_ *exec.Cmd) {}
