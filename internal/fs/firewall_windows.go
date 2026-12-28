//go:build windows

package fs

// firewall_windows.go implements the Windows inbound-firewall self-heal
// (issue #8): the cast server's ports must accept inbound connections from the
// TV (cast is pull-based - the TV fetches the media FROM this machine), and
// the default Windows firewall silently blocks that. The installer adds the
// rule at install time (packaging/windows/upcast.iss); this file re-asserts it
// for portable/zip installs and after a "reset firewall defaults". Pure Go,
// no cgo, no new dependencies - the syscall.NewLazyDLL idiom from
// inhibit_windows.go.

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// skipFirewallEnv disables the in-app self-heal (e.g. on GPO-managed machines
// that must not receive local firewall rules).
const skipFirewallEnv = "UPCAST_SKIP_FIREWALL"

// firewallNS is the log namespace for the Windows firewall self-heal (shared
// with the other fs backends, see inhibitNS).
const firewallNS = "upcast:fs"

// swHide hides the console window of the elevated helper (netsh is a console
// app; the user should see only the UAC prompt).
const swHide = 0

var (
	procShellExecuteW = syscall.NewLazyDLL("shell32.dll").NewProc("ShellExecuteW")

	lastHealMu sync.Mutex
	lastHeal   FirewallState // last EnsureCastFirewallRule outcome, read by the reachability diagnostic
)

// EnsureCastFirewallRule makes sure the program-scoped inbound allow rule for
// the cast server ports exists, and records the outcome for the
// cast-reachability diagnostic. It never prompts (no UAC on its own) and never
// blocks boot: when adding requires administrator rights it returns
// FirewallNeedsElevation for the caller to surface a one-click fix, and when
// netsh rejects the add for another reason (GPO-managed firewall, third-party
// policy) it returns FirewallFailed. The rule name is FirewallRuleName, shared
// with the installer, so this check-before-add never stacks duplicates.
func EnsureCastFirewallRule(program, ports string) FirewallState {
	if os.Getenv(skipFirewallEnv) == "1" {
		return recordFirewall(FirewallSkipped)
	}
	if _, err := runNetsh(firewallShowArgs(FirewallRuleName)); err == nil {
		return recordFirewall(FirewallPresent)
	}
	out, err := runNetsh(firewallAddArgs(FirewallRuleName, program, ports))
	if err != nil {
		st := FirewallFailed
		if strings.Contains(strings.ToLower(string(out)), "elevation") {
			st = FirewallNeedsElevation
		}
		log.Errorf(firewallNS, "add rule: %v: %s", err, strings.TrimSpace(string(out)))
		return recordFirewall(st)
	}
	log.Infof(firewallNS, "added rule %q for %s (ports %s)", FirewallRuleName, program, ports)
	return recordFirewall(FirewallCreated)
}

// FirewallSelfHealState returns the last EnsureCastFirewallRule outcome of
// this process (always FirewallUnsupported on platforms without a self-heal),
// so the cast-reachability diagnostic can reflect the auto-rule state.
func FirewallSelfHealState() FirewallState {
	lastHealMu.Lock()
	defer lastHealMu.Unlock()
	return lastHeal
}

func recordFirewall(st FirewallState) FirewallState {
	lastHealMu.Lock()
	lastHeal = st
	lastHealMu.Unlock()
	return st
}

// FixCastFirewallElevated re-adds the rule through a UAC-elevated netsh via
// shell32!ShellExecuteW (verb runas) - the one-click fix a UI can offer when
// the boot-time self-heal reported FirewallNeedsElevation. The user sees a
// single UAC prompt; the elevated netsh then adds the rule. Never call this
// from the boot path: it must stay behind an explicit user action so a
// non-elevated machine is not nagged on every boot.
func FixCastFirewallElevated(program, ports string) error {
	verb, _ := syscall.UTF16PtrFromString("runas")
	file, _ := syscall.UTF16PtrFromString(netshPath())
	params := strings.Join(firewallAddArgs(FirewallRuleName, program, ports), " ")
	args, _ := syscall.UTF16PtrFromString(params)
	r1, _, err := procShellExecuteW.Call(0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(file)),
		uintptr(unsafe.Pointer(args)),
		0, // lpDirectory: the current directory
		uintptr(swHide))
	// ShellExecuteW returns an HINSTANCE; values <= 32 are error codes.
	if r1 <= 32 {
		log.Errorf(firewallNS, "elevated fix: ShellExecuteW(runas, %s): %v (code %d)", netshPath(), err, r1)
		return fmt.Errorf("firewall: elevated netsh launch failed (code %d)", r1)
	}
	return nil
}

// netshPath resolves the netsh.exe path (System32) for the elevation helper;
// the runas verb needs an absolute file path.
func netshPath() string {
	if root := os.Getenv("SystemRoot"); root != "" {
		return root + `\System32\netsh.exe`
	}
	return `C:\Windows\System32\netsh.exe`
}

// runNetsh executes one netsh advfirewall command with a hidden window (no
// console flash) and returns its combined output. Exit code 0 = success.
//
// The command line is passed verbatim (SysProcAttr.CmdLine), joined the same
// way FixCastFirewallElevated builds its params. The args already carry
// netsh's own quoting (quoteNetSh: name="Upcast - Cast server (...)"), and
// exec.Command's default C-runtime escaping would turn that into
// "name=\"Upcast - ...\"", which netsh does not unescape: it splits the
// name at its spaces and rejects the add ("A specified IP address or address
// keyword is not valid"), so the self-heal never created the rule.
func runNetsh(args []string) ([]byte, error) {
	cmd := exec.Command(netshPath())
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow: true,
		CmdLine:    `"` + netshPath() + `" ` + strings.Join(args, " "),
	}
	return cmd.CombinedOutput()
}
