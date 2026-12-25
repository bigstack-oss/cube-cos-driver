package inventory

import (
	"errors"
	"strings"
	"testing"
)

func TestCheckOSDisk(t *testing.T) {
	m := Machine{Label: "srv-1", Inventory: &Inventory{Disks: []Disk{
		{Name: "/dev/sda", SizeBytes: 480 << 30},
		{Name: "/dev/sdb", SizeBytes: MinOSDiskBytes - 1},
		{Name: "sdc", SizeBytes: MinOSDiskBytes},
		{Model: "RAID virtual disk RAID1", SizeBytes: 446 << 30},
		{Name: "nosize"},
	}}}
	for _, ok := range []string{"/dev/sda", "sda", "SDA", " /dev/sdc "} {
		if err := m.CheckOSDisk(ok); err != nil {
			t.Errorf("CheckOSDisk(%q) = %v, want nil", ok, err)
		}
	}
	for disk, want := range map[string]string{
		"":         "no install disk is set for server srv-1",
		"sdz":      `install disk "sdz" is not in the inventory of server srv-1`,
		"/dev/sdb": "smaller than the 32 GiB minimum",
		// Not device names, although the inventory lists them.
		"RAID virtual disk RAID1": "is not a device name",
		"nosize":                  "is not a device name",
	} {
		if err := m.CheckOSDisk(disk); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("CheckOSDisk(%q) = %v, want %q", disk, err, want)
		}
	}
	if err := (Machine{Label: "imp-1"}).CheckOSDisk("sda"); !errors.Is(err, ErrNoInventory) {
		t.Errorf("no inventory: %v", err)
	}
}

// bmcDisks is a disk list as Redfish reports it: BMC names, no device paths.
var bmcDisks = []Disk{
	{Name: "Solid State Disk 0:1:0", Model: "EXAMPLE SSD 480", SizeBytes: 480103981056, Type: "SSD"},
	{Name: "Solid State Disk 0:1:1", Model: "EXAMPLE SSD 800", SizeBytes: 800166076416, Type: "SSD"},
	{Name: "Physical Disk 0:1:3", Model: "EXAMPLE HDD 4T", SizeBytes: 4000225165312, Type: "HDD"},
}

// A device path cannot be matched to a disk the BMC names: it is accepted, not
// refused. Seen on a server that had a Fetch (Redfish, then IPMI) and no
// Inspect: deploy start answered "is not in the inventory".
func TestCheckOSDiskAcceptsWhatItCannotMap(t *testing.T) {
	for _, source := range []string{"redfish", "ipmi"} {
		m := Machine{Label: "srv-bmc", Inventory: &Inventory{Source: source, Disks: bmcDisks}}
		for _, disk := range []string{"/dev/sda", "sda", "/dev/nvme0n1"} {
			if err := m.CheckOSDisk(disk); err != nil {
				t.Errorf("%s inventory, CheckOSDisk(%q) = %v, want nil", source, disk, err)
			}
		}
		// A BMC name is never an install disk: the installer ignores it.
		for _, disk := range []string{"Solid State Disk 0:1:0", "Physical Disk 9:9:9"} {
			want := `install disk "` + disk + `" of server srv-bmc is not a device name such as /dev/sda — run Inspect on the server, then assign it again and pick the disk`
			err := m.CheckOSDisk(disk)
			if err == nil || err.Error() != want || !errors.Is(err, ErrNotDeviceName) {
				t.Errorf("%s inventory, CheckOSDisk(%q) = %v, want %q", source, disk, err, want)
			}
		}
		if err := m.CheckOSDisk(" "); err == nil || !strings.Contains(err.Error(), "no install disk is set") {
			t.Errorf("%s inventory, empty disk: %v", source, err)
		}
	}
	// IPMI FRU only: no disk list at all.
	fru := Machine{Label: "fru", Inventory: &Inventory{Source: "ipmi", Serial: "SN"}}
	if err := fru.CheckOSDisk("/dev/sda"); err != nil {
		t.Errorf("inventory without disks: %v, want nil", err)
	}
	if err := fru.CheckOSDisk(""); err == nil {
		t.Error("inventory without disks accepted an empty install disk")
	}
}

// An Inspect inventory names disks as the installer sees them: there the
// path must be listed and large enough.
func TestCheckOSDiskEnforcedOnDeviceNames(t *testing.T) {
	m := Machine{Label: "srv-insp", Inventory: &Inventory{Source: "inspect", Disks: []Disk{
		{Name: "/dev/sda", Model: "EXAMPLE SSD 480", SizeBytes: 480103981056},
		{Name: "/dev/sdb", Model: "TINY-DOM", SizeBytes: 4 << 30},
		{Name: "/dev/sdg", Model: "EXAMPLE HDD 4T", SizeBytes: 4000225165312},
	}}}
	if err := m.CheckOSDisk("/dev/sda"); err != nil {
		t.Errorf("listed disk: %v", err)
	}
	for disk, want := range map[string]string{
		"/dev/sdz":               `install disk "/dev/sdz" is not in the inventory of server srv-insp`,
		"/dev/sdb":               "is 4.0 GiB, smaller than the 32 GiB minimum",
		"Solid State Disk 0:1:0": "is not a device name",
	} {
		if err := m.CheckOSDisk(disk); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("CheckOSDisk(%q) = %v, want %q", disk, err, want)
		}
	}
	// A later Fetch keeps source "ipmi" on an Inspect disk list: the names decide.
	m.Inventory.Source = "ipmi"
	if err := m.CheckOSDisk("/dev/sdz"); err == nil {
		t.Error("device-named list with source ipmi accepted an unlisted disk")
	}
}

func TestIsOSDeviceName(t *testing.T) {
	for _, n := range []string{"/dev/sda", "sda", "SDB", "sdaa", "nvme0n1", "/dev/nvme1n2", "vda", "xvdb", "hdc", "mmcblk0", "md126", "dm-0", "/dev/disk/by-id/wwn-0x5000"} {
		if !IsOSDeviceName(n) {
			t.Errorf("IsOSDeviceName(%q) = false", n)
		}
	}
	for _, n := range []string{"", "Solid State Disk 0:1:0", "Physical Disk 0:1:3", "Virtual Disk 0", "dom", "unsized", "RAID virtual disk RAID1", "sd", "nvme0", "/dev/", "/dev/Solid State Disk 0:1:0"} {
		if IsOSDeviceName(n) {
			t.Errorf("IsOSDeviceName(%q) = true", n)
		}
	}
}

// The installer takes a block device path only: a bare name gets /dev/.
func TestOSDevicePath(t *testing.T) {
	for in, want := range map[string]string{
		"sda":                        "/dev/sda",
		" nvme0n1 ":                  "/dev/nvme0n1",
		"/dev/sda":                   "/dev/sda",
		"/dev/disk/by-id/wwn-0x5000": "/dev/disk/by-id/wwn-0x5000",
		"":                           "",
		"Solid State Disk 0:1:0":     "Solid State Disk 0:1:0",
	} {
		if got := OSDevicePath(in); got != want {
			t.Errorf("OSDevicePath(%q) = %q, want %q", in, got, want)
		}
	}
}
