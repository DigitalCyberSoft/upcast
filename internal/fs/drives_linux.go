//go:build linux

package fs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// lsblkColumns are the lsblk columns that lsblkDevice reads.
var lsblkColumns = "NAME,SIZE,MOUNTPOINT,LABEL,TYPE"

// lsblkPath is overridable for tests.
var lsblkPath = "lsblk"

// GetDriveList returns the machine's drives via `lsblk -J -b -o ...`.
// Loop devices and partitions are folded into their parent disk's
// mountpoints; devices mounted at "/", "/boot" or "/boot/efi" are marked
// system.
func GetDriveList() ([]Drive, error) {
	cmd := exec.Command(lsblkPath, "-J", "-b", "-o", lsblkColumns)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("fs: lsblk failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	drives, err := ParseLsblk(stdout.Bytes())
	if err != nil {
		return nil, fmt.Errorf("fs: parse lsblk output: %w", err)
	}
	return drives, nil
}

type lsblkOutput struct {
	Blockdevices []lsblkDevice `json:"blockdevices"`
}

type lsblkDevice struct {
	Name       string        `json:"name"`
	Size       int64         `json:"size"`
	Mountpoint string        `json:"mountpoint"`
	Label      string        `json:"label"`
	Type       string        `json:"type"`
	Children   []lsblkDevice `json:"children"`
}

// ParseLsblk parses `lsblk -J -b -o NAME,SIZE,MOUNTPOINT,LABEL,TYPE` output
// into drives. Exported for tests.
func ParseLsblk(data []byte) ([]Drive, error) {
	var out lsblkOutput
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	var drives []Drive
	for _, dev := range out.Blockdevices {
		if dev.Type != "disk" {
			continue
		}
		d := Drive{
			Device:      "/dev/" + dev.Name,
			Description: "Hard drive",
			Size:        dev.Size,
			System:      isSystemMountpoint(dev.Mountpoint),
		}
		collectMountpoints(&dev, &d)
		if dev.Label != "" && d.Label == "" {
			d.Label = dev.Label
		}
		drives = append(drives, d)
	}
	return drives, nil
}

// collectMountpoints gathers the mountpoints of a disk and its partition tree.
func collectMountpoints(dev *lsblkDevice, d *Drive) {
	if dev.Mountpoint != "" {
		mp := MountPoint{Path: dev.Mountpoint, Label: dev.Label}
		d.Mountpoints = append(d.Mountpoints, mp)
		if d.System || isSystemMountpoint(dev.Mountpoint) {
			d.System = true
		}
	}
	for i := range dev.Children {
		collectMountpoints(&dev.Children[i], d)
	}
}

// isSystemMountpoint tells the mounts of the system itself, root and boot.
func isSystemMountpoint(mountpoint string) bool {
	switch mountpoint {
	case "/", "/boot", "/boot/efi":
		return true
	}
	return false
}
