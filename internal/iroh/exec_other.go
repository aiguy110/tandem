//go:build !linux

package iroh

import "os/exec"

const helperSupported = false

func helperCommand() (*exec.Cmd, func(), error) { return nil, nil, ErrNoHelper }
