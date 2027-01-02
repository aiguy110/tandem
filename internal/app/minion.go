package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aiguy110/tandem/internal/daemon"
	"golang.org/x/sys/unix"
)

const minionMarker = "tandem-minion-v1\n"
const minionUsage = "usage: tandem minion [--stay] [--home-key KEY] | stop | create | list | approve | dismiss"

// A minion may only manage the private installation it was executed from.
// Never derive the cleanup target from TANDEM_HOME, flags, or the working dir.
type minionInstall struct {
	dir  string
	info os.FileInfo
}

type minionConfig struct {
	CWD     string
	HomeKey string
	Unit    string
}

func runMinion(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "create", "list", "approve", "dismiss":
			return runMinionHome(args, stdout, stderr)
		}
	}
	flags := flag.NewFlagSet("tandem minion", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, minionUsage) }
	stay := flags.Bool("stay", false, "install a systemd user service")
	key := flags.String("home-key", os.Getenv("TANDEM_MINION_HOME_KEY"), "expected home key or key prefix")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	mode := flags.Arg(0)
	if flags.NArg() > 1 || (mode != "" && mode != "stop" && mode != "_run") || (mode != "" && flags.NFlag() != 0) {
		flags.Usage()
		return 2
	}
	install, err := findMinionInstall()
	if err == nil {
		switch mode {
		case "stop":
			err = install.stop()
			if err == nil {
				fmt.Fprintln(stdout, "Minion stopped.")
			}
		case "_run":
			os.Unsetenv("TANDEM_MINION_PHRASE")
			err = install.run(stdout)
		default:
			err = install.start(*stay, *key, stdout, stderr)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "minion: %v\n", err)
		return 1
	}
	return 0
}

func findMinionInstall() (minionInstall, error) {
	exe, err := os.Executable()
	if err != nil {
		return minionInstall{}, err
	}
	dir := filepath.Dir(exe)
	info, err := os.Lstat(dir)
	if err != nil {
		return minionInstall{}, err
	}
	if filepath.Base(exe) == "tandem" && strings.HasPrefix(filepath.Base(dir), ".tandem-minion.") &&
		info.IsDir() && info.Mode().Perm() == 0700 && int(info.Sys().(*syscall.Stat_t).Uid) == os.Geteuid() {
		marker, err := os.ReadFile(filepath.Join(dir, "install"))
		if err == nil && string(marker) == minionMarker {
			return minionInstall{dir: dir, info: info}, nil
		}
	}
	return minionInstall{}, errors.New("run this command using the tandem binary installed by scripts/minion.sh")
}

func (m minionInstall) path(name string) string { return filepath.Join(m.dir, name) }

// A /proc alias keeps local sockets usable even when the installation is under
// a long home path. The directory stays open until bind/connect finishes.
func (m minionInstall) socket(name string) (*os.File, *net.UnixAddr, error) {
	dir, err := os.Open(m.dir)
	if err != nil {
		return nil, nil, err
	}
	return dir, &net.UnixAddr{Name: fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), name), Net: "unix"}, nil
}

func (m minionInstall) listen(name string) (*net.UnixListener, error) {
	dir, addr, err := m.socket(name)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if err := os.Remove(m.path(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", addr)
	if err == nil {
		listener.SetUnlinkOnClose(false)
	}
	return listener, err
}

func (m minionInstall) dial(name string) (*net.UnixConn, error) {
	dir, addr, err := m.socket(name)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return net.DialUnix("unix", nil, addr)
}

func (m minionInstall) lock() (*os.File, error) {
	file, err := os.OpenFile(m.path("runtime.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func (m minionInstall) config() (minionConfig, error) {
	var cfg minionConfig
	data, err := os.ReadFile(m.path("config.json"))
	if err == nil {
		err = json.Unmarshal(data, &cfg)
	}
	return cfg, err
}

func (m minionInstall) cleanup(cfg minionConfig) error {
	info, err := os.Lstat(m.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !os.SameFile(m.info, info) {
		return errors.New("private installation directory changed; refusing cleanup")
	}
	return errors.Join(m.removeUnit(cfg), os.RemoveAll(m.dir))
}

func (m minionInstall) stop() error {
	if lock, err := m.lock(); err == nil {
		defer lock.Close()
		cfg, err := m.config()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		revokeErr := daemon.StopMinion(ctx, m.path("home"))
		if revokeErr != nil {
			revokeErr = fmt.Errorf("could not notify the home host; its grant expires automatically: %w", revokeErr)
		}
		return errors.Join(revokeErr, m.cleanup(cfg))
	} else if !errors.Is(err, unix.EWOULDBLOCK) {
		return err
	}
	conn, err := m.dial("stop.sock")
	if err != nil {
		return fmt.Errorf("contact running minion: %w", err)
	}
	defer conn.Close()
	var status minionStartupEvent
	if err := json.NewDecoder(conn).Decode(&status); err != nil {
		return fmt.Errorf("confirm minion stopped: %w", err)
	}
	if status.Error != "" {
		return errors.New(status.Error)
	}
	return nil
}

func readMinionPhrase(ctx context.Context, stderr io.Writer) (string, error) {
	fmt.Fprintln(stderr, "This minion lets the inviting Tandem host run commands without asking, with your account's permissions.")
	if os.Geteuid() == 0 {
		fmt.Fprintln(stderr, "WARNING: You are root. Commands can modify this entire machine. Run as an unprivileged user unless you intend to grant root access.")
	}
	fmt.Fprintln(stderr, "Only continue if you trust the inviter. Supplying the phrase authorizes this access; use --home-key to pin the inviter's key.")
	phrase := os.Getenv("TANDEM_MINION_PHRASE")
	os.Unsetenv("TANDEM_MINION_PHRASE")
	if phrase == "" {
		tty, err := os.OpenFile("/dev/tty", os.O_RDWR|unix.O_NONBLOCK, 0)
		if err != nil {
			return "", errors.New("no controlling terminal; supply TANDEM_MINION_PHRASE for unattended use")
		}
		defer tty.Close()
		stop := context.AfterFunc(ctx, func() { tty.Close() })
		defer stop()
		fmt.Fprint(tty, "Enter the minion invite phrase: ")
		phrase, err = bufio.NewReader(tty).ReadString('\n')
		if err != nil {
			return "", fmt.Errorf("read invite phrase: %w", err)
		}
	}
	phrase = strings.TrimSpace(phrase)
	if phrase == "" {
		return "", errors.New("invite phrase is empty")
	}
	return phrase, nil
}

func (m minionInstall) start(stay bool, homeKey string, stdout, stderr io.Writer) (result error) {
	cfg := minionConfig{HomeKey: homeKey}
	file, err := os.OpenFile(m.path("config.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return errors.New("minion already started; use minion stop to remove this installation")
	}
	if err != nil {
		return err
	}
	defer func() {
		if result != nil {
			if lock, err := m.lock(); err == nil {
				defer lock.Close()
				result = errors.Join(result, m.cleanup(cfg))
			} else if errors.Is(err, os.ErrNotExist) {
				result = errors.Join(result, m.removeUnit(cfg))
			}
		}
	}()
	cfg.CWD, err = os.Getwd()
	if err == nil && stay {
		var configDir string
		configDir, err = os.UserConfigDir()
		if err == nil {
			cfg.Unit = filepath.Join(configDir, "systemd", "user", strings.TrimPrefix(filepath.Base(m.dir), ".")+".service")
		}
	}
	if err == nil {
		err = json.NewEncoder(file).Encode(cfg)
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	phrase, err := readMinionPhrase(ctx, stderr)
	if err != nil {
		return err
	}
	listener, err := m.listen("launch.sock")
	if err != nil {
		return err
	}
	defer listener.Close()
	defer os.Remove(m.path("launch.sock"))
	closeListener := context.AfterFunc(ctx, func() { listener.Close() })
	defer closeListener()
	if stay {
		if err := m.enableUnit(ctx, cfg, stderr); err != nil {
			return err
		}
	} else {
		log, err := os.OpenFile(m.path("minion.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
		if err != nil {
			return err
		}
		defer log.Close()
		cmd := exec.Command(m.path("tandem"), "minion", "_run")
		cmd.Stdin = nil // /dev/null, never the install pipe or the user's terminal
		cmd.Stdout, cmd.Stderr = log, log
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return err
		}
		go cmd.Wait()
	}
	if err := listener.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		return err
	}
	conn, err := listener.AcceptUnix()
	if err != nil {
		return fmt.Errorf("start private runtime: %w", err)
	}
	listener.Close()
	os.Remove(m.path("launch.sock"))
	defer conn.Close()
	closeConn := context.AfterFunc(ctx, func() { conn.Close() })
	defer closeConn()
	if err := json.NewEncoder(conn).Encode(phrase); err != nil {
		return err
	}
	decoder := json.NewDecoder(conn)
	for {
		var event minionStartupEvent
		if err := decoder.Decode(&event); err != nil {
			return fmt.Errorf("wait for minion approval: %w", err)
		}
		if event.Error != "" {
			return errors.New(event.Error)
		}
		if event.Ready {
			break
		}
		fmt.Fprint(stdout, event.Output)
	}
	fmt.Fprintf(stdout, "Minion running. To stop: '%s' minion stop\n", strings.ReplaceAll(m.path("tandem"), "'", "'\\''"))
	return nil
}

// The connected launcher receives approval progress and disappears at Ready.
// The child never depends on the launching terminal, even during approval.
type minionStartupEvent struct {
	Output string `json:",omitempty"`
	Error  string `json:",omitempty"`
	Ready  bool   `json:",omitempty"`
}

type minionStartup struct {
	mu     sync.Mutex
	conn   *net.UnixConn
	joined bool
	log    io.Writer
}

func (s *minionStartup) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		_ = json.NewEncoder(s.conn).Encode(minionStartupEvent{Output: string(p)})
	}
	return s.log.Write(p)
}

func (s *minionStartup) finish(event minionStartupEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.joined = event.Ready
	if s.conn != nil {
		_ = json.NewEncoder(s.conn).Encode(event)
		s.conn.Close()
		s.conn = nil
	}
}

func (s *minionStartup) disconnect(cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.joined {
		cancel()
	}
}

func (m minionInstall) run(stdout io.Writer) (result error) {
	lock, err := m.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	cfg, err := m.config()
	if err != nil {
		return err
	}
	var preserve, explicitStop atomic.Bool
	var stop *net.UnixListener
	var accepted chan *net.UnixConn
	defer func() {
		var conn *net.UnixConn
		if stop != nil {
			stop.Close()
			conn = <-accepted
		}
		if !preserve.Load() || explicitStop.Load() {
			result = errors.Join(result, m.cleanup(cfg))
		}
		if conn != nil {
			defer conn.Close()
			var event minionStartupEvent
			if result != nil {
				event.Error = result.Error()
			}
			_ = json.NewEncoder(conn).Encode(event)
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	startup := &minionStartup{log: stdout}
	launch, err := m.dial("launch.sock")
	if err != nil && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ECONNREFUSED) {
		return err
	}
	if launch == nil && cfg.Unit == "" {
		return errors.New("no active installer")
	}
	if launch != nil {
		startup.conn = launch
		defer launch.Close()
	}
	go func() {
		select {
		case sig := <-signals:
			startup.mu.Lock()
			// On managed shutdown, keep the grant and files for the next boot.
			// A cancelled join or an explicit stop never preserves the grant.
			preserve.Store(sig == syscall.SIGTERM && cfg.Unit != "" && (startup.joined || launch == nil))
			startup.mu.Unlock()
			cancel()
		case <-ctx.Done():
		}
	}()

	stop, err = m.listen("stop.sock")
	if err != nil {
		return err
	}
	accepted = make(chan *net.UnixConn, 1)
	// This socket avoids PID reuse and never signals other jobs. The stop
	// response is sent only after private state has finished cleaning up.
	go func() {
		conn, err := stop.AcceptUnix()
		if err == nil {
			explicitStop.Store(true)
			cancel()
		}
		accepted <- conn
	}()

	var phrase string
	if launch != nil {
		if err := json.NewDecoder(launch).Decode(&phrase); err != nil {
			return fmt.Errorf("read installer channel: %w", err)
		}
		go func() {
			_, _ = io.Copy(io.Discard, launch)
			startup.disconnect(cancel)
		}()
	}
	err = daemon.RunMinion(ctx, daemon.MinionOptions{
		Home: m.path("home"), CWD: cfg.CWD, Omp: m.path("omp"), Phrase: phrase, ExpectedHomeKey: cfg.HomeKey,
		Ready:            func() { startup.finish(minionStartupEvent{Ready: true}) },
		PreserveOnCancel: func() bool { return preserve.Load() && !explicitStop.Load() },
	}, startup)
	if err != nil {
		startup.finish(minionStartupEvent{Error: err.Error()})
	}
	return err
}

func (m minionInstall) unit() string {
	// Disable systemd's environment expansion with ':'; escape specifiers.
	return "[Unit]\nDescription=Tandem minion\n\n[Service]\nType=exec\nExecStart=:" +
		strconv.Quote(strings.ReplaceAll(m.path("tandem"), "%", "%%")) + " minion _run\n" +
		"UMask=0077\nKillMode=mixed\nRestart=on-failure\nRestartPreventExitStatus=1\n\n[Install]\nWantedBy=default.target\n"
}

func (m minionInstall) enableUnit(ctx context.Context, cfg minionConfig, stderr io.Writer) error {
	if err := os.MkdirAll(filepath.Dir(cfg.Unit), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(cfg.Unit, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, m.unit())
	if err := errors.Join(err, f.Close()); err != nil {
		return errors.Join(err, os.Remove(cfg.Unit))
	}
	out, err := exec.CommandContext(ctx, "systemctl", "--user", "enable", "--now", filepath.Base(cfg.Unit)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("enable systemd user service: %w: %s", err, strings.TrimSpace(string(out)))
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err = exec.CommandContext(probeCtx, "loginctl", "show-user", strconv.Itoa(os.Getuid()), "--property=Linger", "--value").Output()
	if err != nil || strings.TrimSpace(string(out)) != "yes" {
		fmt.Fprintln(stderr, "The enabled minion resumes when your systemd user manager starts. Enable user lingering if it must resume immediately after reboot without a login.")
	}
	return nil
}

func (m minionInstall) removeUnit(cfg minionConfig) error {
	if cfg.Unit == "" {
		return nil
	}
	name := strings.TrimPrefix(filepath.Base(m.dir), ".") + ".service"
	if !filepath.IsAbs(cfg.Unit) || !strings.HasSuffix(cfg.Unit, string(filepath.Separator)+filepath.Join("systemd", "user", name)) {
		return fmt.Errorf("unexpected systemd unit path %s; refusing to remove it", cfg.Unit)
	}
	info, err := os.Lstat(cfg.Unit)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("systemd unit %s is no longer a regular file", cfg.Unit)
	}
	body, err := os.ReadFile(cfg.Unit)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if string(body) != m.unit() {
		return fmt.Errorf("systemd unit %s changed; refusing to remove it", cfg.Unit)
	}
	link := filepath.Join(filepath.Dir(cfg.Unit), "default.target.wants", filepath.Base(cfg.Unit))
	if dest, err := os.Readlink(link); err == nil {
		if !filepath.IsAbs(dest) {
			dest = filepath.Join(filepath.Dir(link), dest)
		}
		if filepath.Clean(dest) == cfg.Unit {
			if err := os.Remove(link); err != nil {
				return err
			}
		}
	}
	if err := os.Remove(cfg.Unit); err != nil {
		return err
	}
	// The files are authoritative even when the user manager is not running.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run()
	return nil
}
