package session_test

// noopReg is a keystone.RegistrationClient (structural: Register([]string) error)
// that does nothing. The real Manager registers its LAN IPs with the cloud
// discovery registry synchronously at boot (keystone first-boot CheckIPs); with
// the default HTTP client that POST stalls for its whole timeout on an offline
// test box (~8s per Manager). Injecting this stub keeps the env deterministic
// and instant. Production still uses the default client (NewManager(...,nil)).
type noopReg struct{}

func (noopReg) Register([]string) error { return nil }
