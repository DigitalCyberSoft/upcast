//go:build darwin

package fs

import (
	"os"
	"path/filepath"
)

// GetDriveList enumerates the mounted volumes under /Volumes, where macOS mounts
// them. It is best-effort: each
// entry becomes a Drive with the entry name as its label and /Volumes/<name>
// as its single mountpoint. Size and system detection are not available
// without additional tooling, so they are left at their zero values.
func GetDriveList() ([]Drive, error) {
	const volumes = "/Volumes"
	entries, err := os.ReadDir(volumes)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var drives []Drive
	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(volumes, name)
		drives = append(drives, Drive{
			Device:      path,
			Description: "Hard drive",
			Mountpoints: []MountPoint{{Path: path, Label: name}},
			Label:       name,
		})
	}
	return drives, nil
}
