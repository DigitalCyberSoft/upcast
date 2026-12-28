package fs

// firewall.go is the cross-platform core of the Windows inbound-firewall work
// (issue #8): the stable rule identity shared by the installer
// (packaging/windows/upcast.iss) and the in-app self-heal, plus the
// netsh-argument builders (pure string logic, so they are unit-tested on every
// OS in the CI matrix). The OS-specific mechanics live in the build-tagged
// firewall_windows.go / firewall_other.go files.
//
// Why a firewall rule at all: cast is pull-based - after the desktop sends a
// LOAD the TV opens an *inbound* TCP connection back to this machine to fetch
// the media, and the default Windows firewall silently blocks that, hanging
// the cast in BUFFERING. The installer adds the allow rule at install time and
// the in-app self-heal re-asserts it for portable/zip installs; the
// cast-reachability watchdog (internal/session/reachability.go) remains the
// diagnostic that names the failure when a third-party firewall still blocks.

import "strconv"

// FirewallRuleName is the stable name of the inbound allow rule for the cast
// server. The installer and the in-app self-heal share ONE name so re-installs
// and upgrades never stack duplicate rules: the installer does delete-then-add
// and the self-heal does check-before-add, both keyed on this exact string.
// (The port pair in the name is the standard one; the rule's `localport` value
// follows the actually configured ports - see FirewallPortRange.)
const FirewallRuleName = "Upcast - Cast server (TCP 5556-5557)"

// FirewallPortRange renders two server ports as the netsh `localport` value
// (the defaults 5556 + 5557 -> "5556-5557"), sorted so the result is canonical
// regardless of argument order. Returns "" when either port is missing
// (<= 0), which callers treat as "no self-heal".
func FirewallPortRange(p1, p2 int) string {
	if p1 <= 0 || p2 <= 0 {
		return ""
	}
	if p1 > p2 {
		p1, p2 = p2, p1
	}
	if p1 == p2 {
		return strconv.Itoa(p1)
	}
	return strconv.Itoa(p1) + "-" + strconv.Itoa(p2)
}

// firewallShowArgs builds `netsh advfirewall firewall show rule name="..."`
// (exit code 0 = the rule exists).
func firewallShowArgs(name string) []string {
	return []string{"advfirewall", "firewall", "show", "rule", "name=" + quoteNetSh(name)}
}

// firewallDeleteArgs builds `netsh advfirewall firewall delete rule name="..."`.
func firewallDeleteArgs(name string) []string {
	return []string{"advfirewall", "firewall", "delete", "rule", "name=" + quoteNetSh(name)}
}

// firewallAddArgs builds the shared rule shape of the installer and the
// self-heal: inbound-only, program-scoped to the server exe, TCP on the given
// ports, on the domain+private profiles only - never public, because the Cast
// device and the phone are on the home/LAN (Private) profile and coffee-shop
// networks must stay closed. Program-scoping keeps the attack surface narrower
// than a bare port rule.
func firewallAddArgs(name, program, ports string) []string {
	return []string{
		"advfirewall", "firewall", "add", "rule",
		"name=" + quoteNetSh(name),
		"dir=in",
		"action=allow",
		"program=" + quoteNetSh(program),
		"protocol=TCP",
		"localport=" + ports,
		"profile=domain,private",
		"enable=yes",
	}
}

// firewallRepairSequence is the idempotent delete-then-add sequence the
// installer runs ([Run] in upcast.iss): delete the named rule first (ignoring
// "no rules match" on a first install) so an upgrade never stacks a duplicate,
// then add the canonical rule. The self-heal path uses check-before-add
// instead (firewall_windows.go); both are keyed on FirewallRuleName.
func firewallRepairSequence(name, program, ports string) []string {
	args := firewallDeleteArgs(name)
	return append(args, firewallAddArgs(name, program, ports)...)
}

// quoteNetSh wraps a value in double quotes for netsh arguments.
func quoteNetSh(v string) string { return `"` + v + `"` }

// FirewallState is the typed result of EnsureCastFirewallRule, so callers (the
// boot wiring and the cast-reachability diagnostic) can act on exactly what
// happened instead of string-matching.
type FirewallState int

const (
	// FirewallUnsupported: no self-heal exists on this platform (non-Windows).
	FirewallUnsupported FirewallState = iota
	// FirewallPresent: the rule already exists - nothing to do.
	FirewallPresent
	// FirewallCreated: the rule was missing and has been created.
	FirewallCreated
	// FirewallNeedsElevation: adding the rule requires administrator rights
	// (callers may offer the one-click elevated fix; nothing may prompt on
	// its own).
	FirewallNeedsElevation
	// FirewallFailed: netsh rejected the add for another reason (e.g. a
	// GPO-managed firewall that overrides local rules).
	FirewallFailed
	// FirewallSkipped: the caller opted out via UPCAST_SKIP_FIREWALL=1.
	FirewallSkipped
)

func (s FirewallState) String() string {
	switch s {
	case FirewallUnsupported:
		return "unsupported"
	case FirewallPresent:
		return "present"
	case FirewallCreated:
		return "created"
	case FirewallNeedsElevation:
		return "needs-elevation"
	case FirewallFailed:
		return "failed"
	case FirewallSkipped:
		return "skipped"
	}
	return "unknown"
}
