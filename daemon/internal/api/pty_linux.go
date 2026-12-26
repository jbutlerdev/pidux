//go:build linux

package api

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"unsafe"
)

// A pty by hand rather than by dependency. The daemon is installed on somebody's box and every
// import is part of what lands there; this is four ioctls and a fork, so it stays in-tree.
const (
	ioctlTiocsptlck = 0x40045431 // TIOCSPTLCK — unlock the just-allocated pty
	ioctlTiocgptn   = 0x80045430 // TIOCGPTN   — which /dev/pts/N did I get
	ioctlTiocswinsz = 0x5414     // TIOCSWINSZ — tell the kernel the geometry
)

type winsize struct {
	rows, cols, xpix, ypix uint16
}

// openPTY allocates a pty and returns its master plus the slave path the child should be given as
// its stdin/stdout/stderr. The parent must close its own slave handle once the child has started:
// keeping it open is what makes reading the master hang forever after the shell exits instead of
// returning EIO, which is the difference between a tab that ends and a tab that spins.
func openPTY(cols, rows int) (*os.File, string, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, "", fmt.Errorf("open /dev/ptmx: %w", err)
	}
	var unlock int32
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTiocsptlck, uintptr(unsafe.Pointer(&unlock))); e != 0 {
		master.Close()
		return nil, "", fmt.Errorf("unlock pty: %v", e)
	}
	var n uint32
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTiocgptn, uintptr(unsafe.Pointer(&n))); e != 0 {
		master.Close()
		return nil, "", fmt.Errorf("pty number: %v", e)
	}
	if err := resizePTY(master, cols, rows); err != nil {
		master.Close()
		return nil, "", err
	}
	return master, fmt.Sprintf("/dev/pts/%d", n), nil
}

// resizePTY sets the geometry. It is the ioctl `stty size` reads back, so a test can ask the
// kernel rather than the daemon what it believes the window is.
func resizePTY(master *os.File, cols, rows int) error {
	ws := winsize{rows: uint16(rows), cols: uint16(cols)}
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), ioctlTiocswinsz, uintptr(unsafe.Pointer(&ws))); e != 0 {
		return fmt.Errorf("set winsize: %v", e)
	}
	return nil
}

// startTerminalChild gives the slave to the child as its stdin/stdout/stderr in a session of its
// own, with the slave as controlling terminal: that is what makes Ctrl-C work and `tty` answer, and
// Ctty 0 is the slave because Go dups Stdin/Stdout/Stderr onto 0,1,2. The parent closes its own
// slave handle immediately — keeping it open is what makes the master never report EOF, turning a
// finished shell into a goroutine that reads forever.
func startTerminalChild(shell, cwd, slavePath string) (*exec.Cmd, error) {
	slave, err := os.OpenFile(slavePath, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, fmt.Errorf("open pty slave: %w", err)
	}
	cmd := exec.Command(shell)
	cmd.Dir = cwd
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	// The shell inherits the daemon's environment minus anything the daemon itself keeps secret.
	// `os.Environ()` alone would hand every remote shell the operator's PIDUX_TOKEN (config.go
	// reads it from the environment, so plenty of deployments set it) — one `env` command and the
	// full daemon credential is in the transcript, which is exactly what a thin-client shell must
	// not do. PATH, HOME and locale still come through: a shell that cannot find its binaries is
	// not usable.
	//
	// shortcut: only the PIDUX_* namespace is stripped. Anything else the operator left in the
	// daemon's environment (a cloud key, a git token) still travels to the shell; upgrade when the
	// daemon owns a documented env contract for shells — an allow-list of keys, or a
	// `shell_env` config block — rather than subtracting from whatever the process happens to hold.
	cmd.Env = append(childBaseEnv(os.Environ()), "TERM=xterm-256color", "PIDUX=1")
	// All three, not two: Setsid alone gives the child a session with no controlling terminal, and
	// Ctty is only read when Setctty is set. Without it `sh` prints "can't access tty", job control
	// dies, and Ctrl-C goes nowhere — the terminal looks fine until the first thing a person does
	// with it fails.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		slave.Close()
		return nil, fmt.Errorf("start %s: %w", shell, err)
	}
	slave.Close()
	return cmd, nil
}

// childBaseEnv is the daemon's environment with the daemon's own secrets removed. Case-insensitive
// on the prefix because the point is to survive an operator who wrote pidux_token.
func childBaseEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if len(kv) >= 6 && strings.EqualFold(kv[:6], "PIDUX_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}
