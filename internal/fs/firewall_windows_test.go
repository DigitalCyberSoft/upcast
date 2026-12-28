//go:build windows

package fs

// firewall_windows_test.go exercises the real Windows Defender Firewall
// through the self-heal's own netsh plumbing. It runs only when
// UPCAST_FIREWALL_INTEGRATION=1 (and the process is elevated): the
// package-windows CI job enables it on a windows-latest runner, while the
// routine main-matrix `go test ./...` keeps the host firewall untouched.

import (
	"os"
	"strings"
	"testing"
)

// normalizeFold collapses whitespace and lowercases, so rule-attribute
// assertions survive netsh's aligned output columns.
func normalizeFold(s string) string {
	s = strings.ToLower(s)
	return strings.Join(strings.Fields(s), " ")
}

// TestFirewallWindowsIntegration: add the rule via EnsureCastFirewallRule,
// assert netsh reports the exact rule shape (enabled, inbound, allow, TCP,
// 5556-5557, domain+private, program-scoped), then delete it and assert it is
// gone. Also proves the check-before-add idempotency: a second ensure reports
// present and creates nothing.
func TestFirewallWindowsIntegration(t *testing.T) {
	if os.Getenv("UPCAST_FIREWALL_INTEGRATION") != "1" {
		t.Skip("set UPCAST_FIREWALL_INTEGRATION=1 and run elevated to exercise the real Windows firewall")
	}
	// A program path that never exists on the runner: the rule only needs the
	// path string, and a non-existent target keeps the test from accidentally
	// allowing anything real.
	const program = `C:\Upcast-Test\upcast.exe`
	const ports = "5556-5557"

	t.Cleanup(func() { runNetsh(firewallDeleteArgs(FirewallRuleName)) }) // best-effort
	runNetsh(firewallDeleteArgs(FirewallRuleName))                       // clean slate

	if st := EnsureCastFirewallRule(program, ports); st != FirewallCreated {
		t.Fatalf("EnsureCastFirewallRule = %s, want created", st)
	}
	if st := EnsureCastFirewallRule(program, ports); st != FirewallPresent {
		t.Fatalf("second EnsureCastFirewallRule = %s, want present (check-before-add)", st)
	}

	out, err := runNetsh(append(firewallShowArgs(FirewallRuleName), "verbose"))
	if err != nil {
		t.Fatalf("netsh show rule: %v", err)
	}
	for _, want := range []string{
		"Enabled: Yes",
		"Direction: In",
		"Action: Allow",
		"Profiles: Domain,Private",
		"Protocol: TCP",
		"LocalPort: 5556-5557", // netsh prints "LocalPort" (no space)
		"Program: " + program,
	} {
		if !strings.Contains(normalizeFold(string(out)), normalizeFold(want)) {
			t.Errorf("rule is missing %q in netsh output:\n%s", want, out)
		}
	}

	if _, err := runNetsh(firewallDeleteArgs(FirewallRuleName)); err != nil {
		t.Fatalf("netsh delete rule: %v", err)
	}
	if _, err := runNetsh(firewallShowArgs(FirewallRuleName)); err == nil {
		t.Fatal("rule still present after delete")
	}
}
