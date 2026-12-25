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
	for _, ok := range []string{"/dev/sda", "sda", "SDA", " /dev/sdc ", "RAID virtual disk RAID1", "nosize"} {
		if err := m.CheckOSDisk(ok); err != nil {
			t.Errorf("CheckOSDisk(%q) = %v, want nil", ok, err)
		}
	}
	for disk, want := range map[string]string{
		"":         "no install disk is set for server srv-1",
		"sdz":      `install disk "sdz" is not in the inventory of server srv-1`,
		"/dev/sdb": "smaller than the 32 GiB minimum",
	} {
		if err := m.CheckOSDisk(disk); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("CheckOSDisk(%q) = %v, want %q", disk, err, want)
		}
	}
	if err := (Machine{Label: "imp-1"}).CheckOSDisk("sda"); !errors.Is(err, ErrNoInventory) {
		t.Errorf("no inventory: %v", err)
	}
	fru := Machine{Label: "fru", Inventory: &Inventory{Serial: "SN"}}
	if err := fru.CheckOSDisk("sda"); err == nil || !strings.Contains(err.Error(), "lists no disks") {
		t.Errorf("inventory without disks: %v", err)
	}
}
