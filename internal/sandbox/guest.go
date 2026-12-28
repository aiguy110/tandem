//go:build unix

package sandbox

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

// guestGrace is how long processes get between a stop signal and the end of
// the container. It is shorter than the daemon's own grace periods, so the
// container is gone before its podman client would be killed.
const guestGrace = 1500 * time.Millisecond

// Exec is the container's first process (`tandem sandbox-exec -- argv`). It
// connects the container's loopback to the session's gateway socket, runs
// argv, and returns its exit code. The container ends when it returns.
func Exec(argv []string, stderr io.Writer) int {
	if len(argv) == 0 {
		fmt.Fprintln(stderr, "sandbox-exec: no command")
		return 2
	}
	env := map[string]string{}
	if err := json.Unmarshal([]byte(os.Getenv(envVariable)), &env); err != nil {
		fmt.Fprintln(stderr, "sandbox-exec: invalid environment")
		return 2
	}
	_ = os.Unsetenv(envVariable)
	for key, value := range env {
		_ = os.Setenv(key, value)
	}
	// After the image's own commands, so an image can bring its own version.
	_ = os.Setenv("PATH", os.Getenv("PATH")+":"+controlDir+"/bin")
	listener, err := net.Listen("tcp", controlAddress)
	if err != nil {
		fmt.Fprintf(stderr, "sandbox-exec: %v\n", err)
		return 1
	}
	go forward(listener)

	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT)
	path, err := exec.LookPath(argv[0])
	if err != nil {
		fmt.Fprintf(stderr, "sandbox-exec: %v\n", err)
		return 127
	}
	child, err := os.StartProcess(path, argv, &os.ProcAttr{Files: []*os.File{os.Stdin, os.Stdout, os.Stderr}})
	if err != nil {
		fmt.Fprintf(stderr, "sandbox-exec: %v\n", err)
		return 126
	}
	go func() {
		for sig := range signals {
			// The terminal delivers its own INT and QUIT to the foreground
			// program; only a stop from outside ends the container.
			if sig != syscall.SIGTERM && sig != syscall.SIGHUP {
				continue
			}
			_ = syscall.Kill(-1, sig.(syscall.Signal))
			time.AfterFunc(guestGrace, func() { os.Exit(143) })
		}
	}()
	// As the first process this one inherits every orphan, so it reaps all
	// children until its own ends.
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, 0, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			fmt.Fprintf(stderr, "sandbox-exec: %v\n", err)
			return 1
		}
		if pid != child.Pid {
			continue
		}
		if status.Signaled() {
			return 128 + int(status.Signal())
		}
		return status.ExitStatus()
	}
}

func forward(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			gateway, err := net.Dial("unix", filepath.Join(controlDir, socketName))
			if err != nil {
				_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
				return
			}
			defer gateway.Close()
			done := make(chan struct{}, 2)
			relay := func(dst, src net.Conn) {
				_, _ = io.Copy(dst, src)
				closeWrite(dst)
				done <- struct{}{}
			}
			go relay(gateway, conn)
			go relay(conn, gateway)
			<-done
			<-done
		}()
	}
}

// Connect relays stdin and stdout to an access target (`tandem
// sandbox-connect alias`), as an SSH ProxyCommand.
func Connect(alias string, in io.Reader, out io.Writer) error {
	conn, err := net.Dial("unix", filepath.Join(controlDir, socketName))
	if err != nil {
		return err
	}
	defer conn.Close()
	authority := net.JoinHostPort(alias+TargetSuffix, "0")
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", authority, authority); err != nil {
		return err
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var problem struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&problem)
		if problem.Error == "" {
			problem.Error = resp.Status
		}
		return errors.New(problem.Error)
	}
	go func() {
		_, _ = io.Copy(conn, in)
		closeWrite(conn)
	}()
	_, err = io.Copy(out, reader)
	return err
}
