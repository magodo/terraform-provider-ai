//go:build !unix

package agent

import "os/exec"

func configureProcessGroup(*exec.Cmd) {}
