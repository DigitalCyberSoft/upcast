//go:build !windows

package fs

// firewall_other.go is the honest no-op of the firewall self-heal on
// non-Windows platforms (issue #8 is Windows-only): the cast server's inbound
// ports are opened by the Windows installer and re-asserted by the in-app
// self-heal. There is no installer rule and no self-heal elsewhere:
//
//   - Linux: distributions usually ship with no host firewall active; where
//     firewalld/ufw is in use the admin opens the ports with the documented
//     commands (see docs/INSTALL-windows.md) - we never mutate a Linux
//     firewall automatically.
//   - macOS: inbound access is governed by the application firewall plus the
//     Local Network runtime permission prompt - an OS dialog the app triggers
//     by binding, not an installer rule; the cast-reachability diagnostic
//     already names it.
//
// Callers (the boot wiring in internal/session and the reachability
// diagnostic) need no build tags of their own.

// EnsureCastFirewallRule reports the platform as unsupported without touching
// any firewall.
func EnsureCastFirewallRule(program, ports string) FirewallState { return FirewallUnsupported }

// FirewallSelfHealState reports unsupported, so the reachability diagnostic
// keeps its generic message on non-Windows platforms.
func FirewallSelfHealState() FirewallState { return FirewallUnsupported }
