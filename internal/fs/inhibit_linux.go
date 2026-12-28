//go:build linux

package fs

import (
	"os/exec"
	"syscall"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// inhibitState holds the systemd-inhibit child process (nil when idle or when
// systemd-inhibit is unavailable).
type inhibitState struct {
	cmd *exec.Cmd
}

// engage takes a logind sleep/idle lock via systemd-inhibit. systemd-inhibit
// holds the lock for as long as the command it runs stays alive, so we run a
// long-lived `sleep` as that command and end it on release. On systems without
// systemd-inhibit (non-systemd distros) this is a logged best-effort no-op -
// the caller keeps working, the desktop just may sleep.
func (st *inhibitState) engage(reason string) {
	path, err := exec.LookPath("systemd-inhibit")
	if err != nil {
		log.Infof(inhibitNS, "stay-awake: systemd-inhibit not found; the desktop may sleep during casting")
		return
	}
	cmd := exec.Command(path,
		"--what=sleep:idle",
		"--who=Upcast",
		"--why="+reason,
		"--mode=block",
		"sleep", "2147483647", // ~68 years; busybox sleep accepts a bare integer
	)
	// Own process group so release can end systemd-inhibit and its sleep child
	// together (killing only systemd-inhibit would orphan the sleep process).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		log.Errorf(inhibitNS, "stay-awake: systemd-inhibit failed to start: %v", err)
		return
	}
	st.cmd = cmd
}

func (st *inhibitState) release() {
	if st.cmd == nil || st.cmd.Process == nil {
		return
	}
	if pgid, err := syscall.Getpgid(st.cmd.Process.Pid); err == nil {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	} else {
		_ = st.cmd.Process.Kill()
	}
	_ = st.cmd.Wait()
	st.cmd = nil
}

func (st *inhibitState) close() {}
