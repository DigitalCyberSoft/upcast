//go:build linux

package fs

import (
	"testing"
)

// lsblkFixture is a realistic `lsblk -J -b -o NAME,SIZE,MOUNTPOINT,LABEL,TYPE`
// document: a root disk with partitions, a data disk, a USB stick and a loop
// device (which must be ignored).
const lsblkFixture = `{
  "blockdevices": [
    {"name": "sda", "size": 500107862016, "mountpoint": null, "label": null, "type": "disk",
     "children": [
       {"name": "sda1", "size": 104857600, "mountpoint": "/boot/efi", "label": "EFI", "type": "part"},
       {"name": "sda2", "size": 499708164096, "mountpoint": "/", "label": null, "type": "part"}
     ]},
    {"name": "sdb", "size": 1000204886016, "mountpoint": null, "label": null, "type": "disk",
     "children": [
       {"name": "sdb1", "size": 1000204883968, "mountpoint": "/mnt/data", "label": "Data", "type": "part"}
     ]},
    {"name": "sdc", "size": 32017047552, "mountpoint": null, "label": null, "type": "disk",
     "children": [
       {"name": "sdc1", "size": 32016953344, "mountpoint": "/run/media/user/USB", "label": "USB", "type": "part"}
     ]},
    {"name": "loop0", "size": 4096, "mountpoint": "/snap/x", "label": null, "type": "loop"}
  ]
}`

func TestParseLsblk(t *testing.T) {
	drives, err := ParseLsblk([]byte(lsblkFixture))
	if err != nil {
		t.Fatal(err)
	}
	if len(drives) != 3 {
		t.Fatalf("drives = %d, want 3 (loop ignored)", len(drives))
	}
	root := drives[0]
	if root.Device != "/dev/sda" || !root.System {
		t.Errorf("sda = %+v (want device /dev/sda, system)", root)
	}
	if root.Size != 500107862016 {
		t.Errorf("sda size = %d", root.Size)
	}
	if len(root.Mountpoints) != 2 {
		t.Fatalf("sda mountpoints = %+v", root.Mountpoints)
	}
	if root.Mountpoints[0].Path != "/boot/efi" || root.Mountpoints[0].Label != "EFI" {
		t.Errorf("sda mountpoints = %+v", root.Mountpoints)
	}
	if root.Mountpoints[1].Path != "/" {
		t.Errorf("sda mountpoints = %+v", root.Mountpoints)
	}

	data := drives[1]
	if data.System {
		t.Errorf("data drive marked system")
	}
	if len(data.Mountpoints) != 1 || data.Mountpoints[0].Path != "/mnt/data" ||
		data.Mountpoints[0].Label != "Data" {
		t.Errorf("data mountpoints = %+v", data.Mountpoints)
	}
	if data.Description != "Hard drive" || data.Device != "/dev/sdb" {
		t.Errorf("data = %+v", data)
	}

	usb := drives[2]
	if usb.System {
		t.Errorf("usb marked system")
	}
	if len(usb.Mountpoints) != 1 || usb.Mountpoints[0].Path != "/run/media/user/USB" {
		t.Errorf("usb mountpoints = %+v", usb.Mountpoints)
	}
}

func TestParseLsblkEmpty(t *testing.T) {
	drives, err := ParseLsblk([]byte(`{"blockdevices": []}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(drives) != 0 {
		t.Fatalf("drives = %d", len(drives))
	}
}

func TestParseLsblkInvalid(t *testing.T) {
	if _, err := ParseLsblk([]byte("not json")); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestIsSystemMountpoint(t *testing.T) {
	for mp, want := range map[string]bool{
		"/": true, "/boot": true, "/boot/efi": true, "/mnt/data": false,
	} {
		if got := isSystemMountpoint(mp); got != want {
			t.Errorf("isSystemMountpoint(%q) = %v, want %v", mp, got, want)
		}
	}
}
