package fs

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// These unit tests cover the pure, cross-platform half of the Windows
// firewall work (issue #8): the shared rule identity, the port-range
// canonicalization and the netsh-argument builders. They run in the main CI
// matrix on all three OSes. The real netsh behavior is covered by the
// Windows-only integration test (firewall_windows_test.go, env-gated) and by
// the package-windows job's installer smoke test.

// TestFirewallPortRange: the canonical localport value from the two server
// ports, sorted regardless of argument order; no range when a port is missing.
func TestFirewallPortRange(t *testing.T) {
	cases := []struct {
		p1, p2 int
		want   string
	}{
		{5556, 5557, "5556-5557"}, // the defaults
		{5557, 5556, "5556-5557"}, // canonical regardless of argument order
		{5557, 5557, "5557"},      // single port when the two coincide
		{0, 5557, ""},             // no real ports configured -> no self-heal
		{5556, 0, ""},
	}
	for _, c := range cases {
		if got := FirewallPortRange(c.p1, c.p2); got != c.want {
			t.Errorf("FirewallPortRange(%d, %d) = %q, want %q", c.p1, c.p2, got, c.want)
		}
	}
}

// TestFirewallRuleName: the shared rule name is stable, identifies the port
// pair, and carries no platform-specific path so the installer and the
// self-heal can both use it verbatim.
func TestFirewallRuleName(t *testing.T) {
	if FirewallRuleName == "" {
		t.Fatal("FirewallRuleName is empty")
	}
	for _, want := range []string{"5556-5557", "TCP"} {
		if !strings.Contains(FirewallRuleName, want) {
			t.Errorf("FirewallRuleName %q does not mention %q", FirewallRuleName, want)
		}
	}
	if strings.ContainsAny(FirewallRuleName, `\/`) {
		t.Errorf("FirewallRuleName %q contains a path separator", FirewallRuleName)
	}
}

// TestFirewallShowAndDeleteArgs: the show/delete commands key on the exact
// shared rule name.
func TestFirewallShowAndDeleteArgs(t *testing.T) {
	want := []string{"advfirewall", "firewall", "show", "rule", `name="` + FirewallRuleName + `"`}
	if got := firewallShowArgs(FirewallRuleName); !reflect.DeepEqual(got, want) {
		t.Errorf("firewallShowArgs = %#v, want %#v", got, want)
	}
	want = []string{"advfirewall", "firewall", "delete", "rule", `name="` + FirewallRuleName + `"`}
	if got := firewallDeleteArgs(FirewallRuleName); !reflect.DeepEqual(got, want) {
		t.Errorf("firewallDeleteArgs = %#v, want %#v", got, want)
	}
}

// TestFirewallAddArgs: the canonical rule shape - inbound allow, program-scoped
// to the server exe, TCP on 5556-5557, domain+private profiles only (never
// public), enabled.
func TestFirewallAddArgs(t *testing.T) {
	const program = `C:\Program Files\Upcast\upcast.exe`
	got := firewallAddArgs(FirewallRuleName, program, "5556-5557")
	want := []string{
		"advfirewall", "firewall", "add", "rule",
		`name="` + FirewallRuleName + `"`,
		"dir=in",
		"action=allow",
		`program="C:\Program Files\Upcast\upcast.exe"`,
		"protocol=TCP",
		"localport=5556-5557",
		"profile=domain,private",
		"enable=yes",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("firewallAddArgs = %#v, want %#v", got, want)
	}
	// The rule must never be narrowed to loopback (a loopback-only media
	// server would be unreachable from the TV) and must never open public
	// profiles.
	for _, forbidden := range []string{"127.0.0.1", "loopback", "profile=public", "profile=any"} {
		for _, a := range got {
			if strings.Contains(strings.ToLower(a), forbidden) {
				t.Errorf("firewallAddArgs mentions forbidden %q: %#v", forbidden, got)
			}
		}
	}
}

// TestFirewallRepairSequenceDeleteThenAdd: the installer's idempotency
// ordering - the named rule is deleted BEFORE the canonical add, so upgrades
// never stack duplicates under the shared name.
func TestFirewallRepairSequenceDeleteThenAdd(t *testing.T) {
	seq := firewallRepairSequence(FirewallRuleName, `C:\Upcast\upcast.exe`, "5556-5557")
	if len(seq) == 0 {
		t.Fatal("repair sequence is empty")
	}
	if !strings.HasPrefix(seq[0], "advfirewall") || seq[2] != "delete" {
		t.Fatalf("repair sequence must start with the delete command: %#v", seq)
	}
	var sawDelete, sawAdd bool
	for _, a := range seq {
		if a == "delete" {
			sawDelete = true
		}
		if a == "add" {
			sawAdd = true
			if !sawDelete {
				t.Fatalf("add appears before delete in the repair sequence: %#v", seq)
			}
		}
	}
	if !sawDelete || !sawAdd {
		t.Fatalf("repair sequence missing delete or add: %#v", seq)
	}
	// Exactly one rule-name occurrence per command segment would be ideal;
	// the delete-then-add ordering above is the guard the tests promise.
	if got := strings.Count(strings.Join(seq, " "), FirewallRuleName); got != 2 {
		t.Errorf("repair sequence mentions the rule name %d times, want 2 (delete + add): %#v", got, seq)
	}
}

// TestFirewallStateString: the typed states used by the boot wiring and the
// reachability diagnostic.
func TestFirewallStateString(t *testing.T) {
	cases := []struct {
		st   FirewallState
		want string
	}{
		{FirewallUnsupported, "unsupported"},
		{FirewallPresent, "present"},
		{FirewallCreated, "created"},
		{FirewallNeedsElevation, "needs-elevation"},
		{FirewallFailed, "failed"},
		{FirewallSkipped, "skipped"},
	}
	for _, c := range cases {
		if got := c.st.String(); got != c.want {
			t.Errorf("FirewallState(%d).String() = %q, want %q", c.st, got, c.want)
		}
	}
	if got := FirewallState(99).String(); got != "unknown" {
		t.Errorf("unknown state String() = %q, want %q", got, "unknown")
	}
}

// TestInstallerSharesFirewallIdentity: the Inno Setup installer must use the
// exact same rule name and rule shape - a mismatch would stack duplicate rules
// (or leave the install-time rule undeletable at uninstall). This guards the
// cross-file invariant between internal/fs and packaging/windows/upcast.iss.
func TestInstallerSharesFirewallIdentity(t *testing.T) {
	iss := filepath.Join("..", "..", "packaging", "windows", "upcast.iss")
	b, err := os.ReadFile(iss)
	if err != nil {
		t.Fatalf("read %s: %v", iss, err)
	}
	for _, want := range []string{
		FirewallRuleName,         // the one shared rule name
		"localport=5556-5557",    // the port pair
		"profile=domain,private", // never public
		"dir=in",
		"action=allow",
		"protocol=TCP",
	} {
		if !bytes.Contains(b, []byte(want)) {
			t.Errorf("%s does not contain %q", iss, want)
		}
	}
}
