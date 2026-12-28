//go:build windows

package fs

import "os"

// GetDriveList enumerates the existing drive letters A: through Z: by testing
// each root with os.Stat. It is
// best-effort and dependency-free: each present drive becomes a Drive with the
// "X:" letter as its label/device and "X:\\" as its single mountpoint. Size
// and system detection are not available without additional tooling, so they
// are left at their zero values.
func GetDriveList() ([]Drive, error) {
	var drives []Drive
	for letter := 'A'; letter <= 'Z'; letter++ {
		root := string(letter) + ":\\"
		if _, err := os.Stat(root); err != nil {
			continue
		}
		drives = append(drives, Drive{
			Device:      string(letter) + ":",
			Description: "Hard drive",
			Mountpoints: []MountPoint{{Path: root}},
			Label:       string(letter) + ":",
		})
	}
	return drives, nil
}
