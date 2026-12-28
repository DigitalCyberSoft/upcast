package fs

// Drive is one GetDriveList result, with the fields the admin page's drive list
// and the folder picker show. System is true for the drive the computer starts
// from, which only Linux tells.
//
// The GetDriveList implementation is platform-specific: lsblk on Linux
// (drives_linux.go), the /Volumes mounts on macOS (drives_darwin.go) and the
// existing drive letters on Windows (drives_windows.go).
type Drive struct {
	Device      string       `json:"device"`
	Description string       `json:"description"`
	Size        int64        `json:"size"`
	Mountpoints []MountPoint `json:"mountpoints"`
	System      bool         `json:"system"`
	Label       string       `json:"label,omitempty"`
}

// MountPoint is a folder where a drive, or a partition of it, can be reached.
type MountPoint struct {
	Path  string `json:"path"`
	Label string `json:"label,omitempty"`
}
