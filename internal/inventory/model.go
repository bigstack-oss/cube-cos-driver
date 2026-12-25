// Package inventory defines the machine (BMC) records and their fetched
// hardware facts, and persists them with encrypted credentials.
package inventory

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

type BMC struct {
	Address  string `json:"address"`
	Username string `json:"username"`
	// Cipher pins the IPMI cipher suite (e.g. 17); 0 lets the library try all.
	Cipher int `json:"cipher,omitempty"`
}

type NIC struct {
	Name      string `json:"name,omitempty"`
	MAC       string `json:"mac,omitempty"`
	PCIAddr   string `json:"pciAddr,omitempty"`
	PCIVendor string `json:"pciVendor,omitempty"`
	SpeedMbps int    `json:"speedMbps,omitempty"`
	Up        bool   `json:"up,omitempty"`
	// Carrier (physical link up) is a pointer so inventory captured before the
	// agent reported it reads as unknown rather than a false "link down".
	Carrier *bool `json:"carrier,omitempty"`
}

type Disk struct {
	Name      string `json:"name,omitempty"`
	Model     string `json:"model,omitempty"`
	SizeBytes int64  `json:"sizeBytes,omitempty"`
	Type      string `json:"type,omitempty"` // HDD | SSD | NVMe
	Tran      string `json:"tran,omitempty"` // transport: sata|sas|nvme|iscsi|fc|usb
	// OSEligible: safe as a CubeCOS OS-install target. A pointer so unclassified
	// disks (inventory captured before the agent computed this) serialize as
	// absent — the UI then falls back to its model/transport heuristic instead of
	// treating a zero-value false as "not eligible" and hiding every disk.
	OSEligible *bool `json:"osEligible,omitempty"`
}

type Card struct {
	Slot string `json:"slot,omitempty"`
	Name string `json:"name,omitempty"`
	Type string `json:"type,omitempty"`
}

type Inventory struct {
	FetchedAt    string `json:"fetchedAt"`
	Source       string `json:"source"` // redfish | ipmi
	Manufacturer string `json:"manufacturer,omitempty"`
	Model        string `json:"model,omitempty"`
	Serial       string `json:"serial,omitempty"`
	CPUModel     string `json:"cpuModel,omitempty"`
	CPUCount     int    `json:"cpuCount,omitempty"`
	CPUCores     int    `json:"cpuCores,omitempty"`
	MemoryBytes  int64  `json:"memoryBytes,omitempty"`
	NICs         []NIC  `json:"nics,omitempty"`
	Disks        []Disk `json:"disks,omitempty"`
	Cards        []Card `json:"cards,omitempty"`
}

// Assignment binds a machine to a cluster node (by hostname). A machine may be
// assigned across multiple clusters (Assignments); within one cluster it should
// map to a single node (a duplicate is surfaced as a non-blocking UI error).
type Assignment struct {
	ClusterID string `json:"clusterId"`
	Hostname  string `json:"hostname"`
	// OSDisk is the chosen install disk, a device name (/dev/sda) from an
	// Inspect; empty until picked in the assignment flow.
	OSDisk string `json:"osDisk,omitempty"`
}

// AssignmentFor returns this machine's assignment in the given cluster, or nil.
func (m Machine) AssignmentFor(clusterID string) *Assignment {
	for i := range m.Assignments {
		if m.Assignments[i].ClusterID == clusterID {
			return &m.Assignments[i]
		}
	}
	return nil
}

type FetchState string

const (
	FetchIdle     FetchState = "idle"
	FetchFetching FetchState = "fetching"
	FetchOK       FetchState = "ok"
	FetchError    FetchState = "error"
)

// Machine is the API-facing view: no password, HasPassword computed.
type Machine struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	BMC         BMC    `json:"bmc"`
	HasPassword bool   `json:"hasPassword"`
	// PasswordUnreadable: a password is stored but the driver's current key
	// cannot decrypt it; it has to be entered again.
	PasswordUnreadable bool         `json:"passwordUnreadable,omitempty"`
	Inventory          *Inventory   `json:"inventory,omitempty"`
	FetchState         FetchState   `json:"fetchState"`
	FetchError         string       `json:"fetchError,omitempty"`
	Assignment         *Assignment  `json:"assignment,omitempty"` // primary (first) — back-compat
	Assignments        []Assignment `json:"assignments,omitempty"`
}

// record is the on-disk form; the password is stored encrypted.
type record struct {
	ID          string       `json:"id"`
	Label       string       `json:"label"`
	BMC         BMC          `json:"bmc"`
	PasswordEnc string       `json:"passwordEnc,omitempty"`
	Inventory   *Inventory   `json:"inventory,omitempty"`
	FetchState  FetchState   `json:"fetchState"`
	FetchError  string       `json:"fetchError,omitempty"`
	Assignment  *Assignment  `json:"assignment,omitempty"` // legacy single (migrated)
	Assignments []Assignment `json:"assignments,omitempty"`
}

func (r *record) toMachine() Machine {
	// Migrate a legacy single assignment into the list on read.
	list := r.Assignments
	if len(list) == 0 && r.Assignment != nil {
		list = []Assignment{*r.Assignment}
	}
	var primary *Assignment
	if len(list) > 0 {
		primary = &list[0]
	}
	return Machine{
		ID:          r.ID,
		Label:       r.Label,
		BMC:         r.BMC,
		HasPassword: r.PasswordEnc != "",
		Inventory:   r.Inventory,
		FetchState:  fetchStateOr(r.FetchState),
		FetchError:  r.FetchError,
		Assignment:  primary,
		Assignments: list,
	}
}

func fetchStateOr(s FetchState) FetchState {
	if s == "" {
		return FetchIdle
	}
	return s
}

// MinOSDiskBytes is the smallest install disk the driver accepts. It is a floor
// that catches an obviously wrong pick (a boot DOM, a USB stick), not the size
// a CubeCOS image needs: the installer has no published minimum.
const MinOSDiskBytes int64 = 32 << 30

// ErrNoInventory: the server's hardware has not been read yet.
var ErrNoInventory = errors.New("no hardware inventory")

// diskKey is the name a disk is compared by: lower case, without /dev/.
func diskKey(name string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(name)), "/dev/")
}

// osDeviceRe matches a kernel block-device name given without /dev/.
var osDeviceRe = regexp.MustCompile(`^((sd|vd|xvd|hd)[a-z]+|nvme\d+n\d+|mmcblk\d+|md\d+|dm-\d+)$`)

// IsOSDeviceName reports whether name is a disk as the installer sees it
// (/dev/sda, nvme0n1), not as a BMC names it ("Physical Disk 0:1:3").
func IsOSDeviceName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if strings.HasPrefix(n, "/dev/") {
		return len(n) > len("/dev/") && !strings.ContainsAny(n, " \t")
	}
	return osDeviceRe.MatchString(n)
}

// OSDevicePath returns a device name as the installer takes it: a bare kernel
// name (sda) gets /dev/. Anything else is returned trimmed.
func OSDevicePath(name string) string {
	n := strings.TrimSpace(name)
	if osDeviceRe.MatchString(strings.ToLower(n)) {
		return "/dev/" + n
	}
	return n
}

// hasOSDeviceNames reports whether the disk list names disks by device, as an
// Inspect boot does. The names decide, not Source: a later Fetch changes
// Source and keeps such a list.
func (inv *Inventory) hasOSDeviceNames() bool {
	for _, d := range inv.Disks {
		if IsOSDeviceName(d.Name) {
			return true
		}
	}
	return false
}

// ErrNotDeviceName: the install disk is not a device name (a BMC disk name).
var ErrNotDeviceName = errors.New("not a device name")

// CheckOSDisk reports why osDisk cannot be this machine's install disk: the
// machine has no inventory; the name is empty or not a device name; or, when
// the inventory names its disks by device, the name is not one of them or the
// disk is smaller than MinOSDiskBytes. An inventory that lists disks by BMC
// names only, or no disks, cannot be matched to a device path: any device
// name passes. A disk of unknown size passes. The name matches with or
// without /dev/.
func (m Machine) CheckOSDisk(osDisk string) error {
	if m.Inventory == nil {
		return fmt.Errorf("server %s has %w — fetch its hardware first", m.Label, ErrNoInventory)
	}
	want := diskKey(osDisk)
	if want == "" {
		return fmt.Errorf("no install disk is set for server %s", m.Label)
	}
	// The installer ignores anything but a block device.
	if !IsOSDeviceName(osDisk) {
		return fmt.Errorf("install disk %q of server %s is %w such as /dev/sda — run Inspect on the server, then assign it again and pick the disk",
			osDisk, m.Label, ErrNotDeviceName)
	}
	if !m.Inventory.hasOSDeviceNames() {
		return nil
	}
	for _, d := range m.Inventory.Disks {
		if diskKey(d.Name) != want {
			continue
		}
		if d.SizeBytes > 0 && d.SizeBytes < MinOSDiskBytes {
			return fmt.Errorf("install disk %q of server %s is %.1f GiB, smaller than the %d GiB minimum",
				osDisk, m.Label, float64(d.SizeBytes)/(1<<30), MinOSDiskBytes>>30)
		}
		return nil
	}
	return fmt.Errorf("install disk %q is not in the inventory of server %s", osDisk, m.Label)
}
