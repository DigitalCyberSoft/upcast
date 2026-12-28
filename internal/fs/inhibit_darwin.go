//go:build darwin

package fs

import (
	"os/exec"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// inhibitState holds the caffeinate child process (nil when idle).
type inhibitState struct {
	cmd *exec.Cmd
}

// engage prevents idle system sleep with `caffeinate -i`, which holds the
// assertion for as long as it runs; we end it on release. A native
// IOPMAssertion via IOKit would avoid the child process but needs cgo/extra
// bindings - caffeinate keeps this dependency-free (IOKit noted as the nicer
// future option).
func (st *inhibitState) engage(reason string) {
	// caffeinate has no --why equivalent (unlike systemd-inhibit), so the
	// reason is surfaced in the log rather than silently dropped - it stays
	// attached to the assertion for operators inspecting the process tree.
	log.Infof(inhibitNS, "stay-awake: engaging caffeinate -i (%s)", reason)
	cmd := exec.Command("caffeinate", "-i")
	if err := cmd.Start(); err != nil {
		log.Errorf(inhibitNS, "stay-awake: caffeinate failed to start: %v", err)
		return
	}
	st.cmd = cmd
}

func (st *inhibitState) release() {
	if st.cmd == nil || st.cmd.Process == nil {
		return
	}
	_ = st.cmd.Process.Kill()
	_ = st.cmd.Wait()
	st.cmd = nil
}

func (st *inhibitState) close() {}
