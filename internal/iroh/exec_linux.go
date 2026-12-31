package iroh

import (
	"io"
	"os"
	"os/exec"

	"golang.org/x/sys/unix"
)

const helperSupported = true

// helperCommand puts the embedded binary in a sealed anonymous file: nothing on
// disk to update, clean up or tamper with. release is called once it runs.
func helperCommand() (cmd *exec.Cmd, release func(), err error) {
	src, err := bin.Open(helperPath)
	if err != nil {
		return nil, nil, ErrNoHelper
	}
	defer src.Close()
	fd, err := unix.MemfdCreate("tandem-iroh", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fd), "tandem-iroh")
	if _, err := io.Copy(f, src); err != nil {
		f.Close()
		return nil, nil, err
	}
	if _, err := unix.FcntlInt(f.Fd(), unix.F_ADD_SEALS, unix.F_SEAL_WRITE|unix.F_SEAL_SHRINK|unix.F_SEAL_GROW|unix.F_SEAL_SEAL); err != nil {
		f.Close()
		return nil, nil, err
	}
	cmd = exec.Command("/proc/self/fd/3")
	cmd.Args = []string{"tandem-iroh"}
	cmd.ExtraFiles = []*os.File{f}
	return cmd, func() { f.Close() }, nil
}
