// Package server implements the HTTP shell of the Upcast server: the express-style route table on the main
// port (default 5557) serving the UI, the ip-check / vs-installed /
// splash-image / payment-success endpoints, the session media routes, and
// the legacy /terminate lifecycle endpoint on the compat port (5556).
//
// Access control (issue #32): the whole main-port mux is wrapped in a
// source-IP + tier gate (access.go) - media stays LAN-reachable for the
// cast device, the UI/keystone API are localhost-only unless PublishLAN is
// set, and folder management is loopback-only (elevated-key seam #39).
// The compat port's /terminate is loopback-only.
package server
