package inventory

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bigstack-oss/cube-cos-driver/internal/secret"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	box, err := secret.Load("", filepath.Join(dir, ".key"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(filepath.Join(dir, "machines"), box)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func ptr(s string) *string { return &s }

func TestCreateStripsPasswordButFlagsIt(t *testing.T) {
	s := newStore(t)
	m, err := s.Create(Input{Label: "node-1", Address: "10.0.0.1", Username: "admin", Password: ptr("secret")})
	if err != nil {
		t.Fatal(err)
	}
	if m.HasPassword != true {
		t.Fatal("HasPassword should be true")
	}
	// API view never carries the password value or ciphertext (hasPassword
	// is a boolean flag, not the secret).
	b, _ := json.Marshal(m)
	if strings.Contains(string(b), "secret") || strings.Contains(string(b), "passwordEnc") {
		t.Fatalf("API machine leaks password material: %s", b)
	}
	// On-disk record stores ciphertext, not plaintext.
	raw, _ := os.ReadFile(filepath.Join(s.dir, m.ID+".json"))
	if strings.Contains(string(raw), "secret") {
		t.Fatalf("on-disk record contains plaintext password: %s", raw)
	}
	if !strings.Contains(string(raw), "passwordEnc") {
		t.Fatal("expected encrypted password on disk")
	}
}

func TestCredentialsRoundTrip(t *testing.T) {
	s := newStore(t)
	m, _ := s.Create(Input{Label: "n", Address: "10.0.0.2", Username: "root", Password: ptr("p@ss")})
	addr, user, pass, err := s.Credentials(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if addr != "10.0.0.2" || user != "root" || pass != "p@ss" {
		t.Fatalf("creds = %q %q %q", addr, user, pass)
	}
}

func TestUpdateKeepsPasswordWhenNil(t *testing.T) {
	s := newStore(t)
	m, _ := s.Create(Input{Label: "n", Address: "10.0.0.3", Username: "u", Password: ptr("keepme")})
	// Update without touching password.
	_, err := s.Update(m.ID, Input{Label: "renamed", Address: "10.0.0.9", Username: "u2", Password: nil})
	if err != nil {
		t.Fatal(err)
	}
	_, _, pass, _ := s.Credentials(m.ID)
	if pass != "keepme" {
		t.Fatalf("password not preserved: %q", pass)
	}
	got, _ := s.Get(m.ID)
	if got.Label != "renamed" || got.BMC.Address != "10.0.0.9" {
		t.Fatalf("update not applied: %+v", got)
	}
	if !got.HasPassword {
		t.Fatal("HasPassword should remain true")
	}
}

func TestUpdateClearsPasswordWhenEmpty(t *testing.T) {
	s := newStore(t)
	m, _ := s.Create(Input{Label: "n", Address: "a", Username: "u", Password: ptr("x")})
	_, err := s.Update(m.ID, Input{Label: "n", Address: "a", Username: "u", Password: ptr("")})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(m.ID)
	if got.HasPassword {
		t.Fatal("password should be cleared")
	}
}

func TestListSortedAndDelete(t *testing.T) {
	s := newStore(t)
	s.Create(Input{Label: "zebra", Address: "a"})
	s.Create(Input{Label: "alpha", Address: "b"})
	list, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Label != "alpha" {
		t.Fatalf("list not sorted: %+v", list)
	}
	if err := s.Delete(list[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(list[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestValidation(t *testing.T) {
	s := newStore(t)
	if _, err := s.Create(Input{Label: "", Address: "a"}); err == nil {
		t.Fatal("expected label required")
	}
	if _, err := s.Create(Input{Label: "n", Address: ""}); err == nil {
		t.Fatal("expected address required")
	}
}

func TestFetchStateAndInventory(t *testing.T) {
	s := newStore(t)
	m, _ := s.Create(Input{Label: "n", Address: "a"})
	if got, _ := s.Get(m.ID); got.FetchState != FetchIdle {
		t.Fatalf("initial state = %q", got.FetchState)
	}
	if err := s.SetFetchState(m.ID, FetchFetching, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(m.ID); got.FetchState != FetchFetching {
		t.Fatal("state not updated")
	}
	if err := s.SetInventory(m.ID, Inventory{Source: "redfish", Serial: "SN1", CPUCount: 2}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(m.ID)
	if got.FetchState != FetchOK || got.Inventory == nil || got.Inventory.Serial != "SN1" {
		t.Fatalf("inventory not stored: %+v", got)
	}
}

func disksOf(t *testing.T, s *Store, id string) []string {
	t.Helper()
	m, err := s.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, d := range m.Inventory.Disks {
		names = append(names, d.Name)
	}
	return names
}

// A Fetch lists disks by BMC name; it must not replace the device names an
// Inspect stored, or the install disk can no longer be picked or checked.
func TestFetchKeepsInspectDiskNames(t *testing.T) {
	yes := true
	inspect := Inventory{Source: "inspect", Serial: "SN1", CPUCount: 1, MemoryBytes: 64 << 30,
		NICs: []NIC{{Name: "eth0", MAC: "aa:01"}},
		Disks: []Disk{
			{Name: "/dev/sda", Model: "EXAMPLE SSD 480", SizeBytes: 480103981056, Type: "SSD", Tran: "sas", OSEligible: &yes},
			{Name: "/dev/sdb", Model: "EXAMPLE HDD 4T", SizeBytes: 4000225165312, Type: "HDD", Tran: "sas", OSEligible: &yes},
		}}
	redfish := Inventory{Source: "redfish", Serial: "SN1", CPUCount: 2, MemoryBytes: 128 << 30,
		NICs:  []NIC{{Name: "NIC.Integrated.1-1", MAC: "aa:01"}, {Name: "NIC.Integrated.1-2", MAC: "aa:02"}},
		Disks: bmcDisks}
	bmcNames := []string{"Solid State Disk 0:1:0", "Solid State Disk 0:1:1", "Physical Disk 0:1:3"}
	devNames := []string{"/dev/sda", "/dev/sdb"}
	same := func(a, b []string) bool { return strings.Join(a, "|") == strings.Join(b, "|") }

	t.Run("inspect then redfish keeps the device names", func(t *testing.T) {
		s := newStore(t)
		m, _ := s.Create(Input{Label: "n", Address: "a"})
		s.SetInventory(m.ID, inspect)
		s.SetInventory(m.ID, redfish)
		got, _ := s.Get(m.ID)
		if !same(disksOf(t, s, m.ID), devNames) {
			t.Fatalf("disks = %v, want %v", disksOf(t, s, m.ID), devNames)
		}
		d := got.Inventory.Disks[0]
		if d.SizeBytes != 480103981056 || d.Tran != "sas" || d.OSEligible == nil || !*d.OSEligible {
			t.Fatalf("Inspect's disk fields lost: %+v", d)
		}
		// Everything else is the new fetch.
		if inv := got.Inventory; inv.Source != "redfish" || inv.CPUCount != 2 || inv.MemoryBytes != 128<<30 || len(inv.NICs) != 2 {
			t.Fatalf("rest of the inventory not updated: %+v", inv)
		}
		if err := got.CheckOSDisk("/dev/sdz"); err == nil {
			t.Fatal("install disk no longer checked after a fetch")
		}
	})
	t.Run("redfish then inspect replaces", func(t *testing.T) {
		s := newStore(t)
		m, _ := s.Create(Input{Label: "n", Address: "a"})
		s.SetInventory(m.ID, redfish)
		s.SetInventory(m.ID, inspect)
		if !same(disksOf(t, s, m.ID), devNames) {
			t.Fatalf("disks = %v, want %v", disksOf(t, s, m.ID), devNames)
		}
	})
	t.Run("inspect then inspect replaces", func(t *testing.T) {
		s := newStore(t)
		m, _ := s.Create(Input{Label: "n", Address: "a"})
		s.SetInventory(m.ID, inspect)
		again := inspect
		again.Disks = []Disk{{Name: "/dev/nvme0n1", SizeBytes: 960 << 30}}
		s.SetInventory(m.ID, again)
		if got := disksOf(t, s, m.ID); !same(got, []string{"/dev/nvme0n1"}) {
			t.Fatalf("disks = %v, want the second Inspect's", got)
		}
	})
	t.Run("redfish then redfish replaces", func(t *testing.T) {
		s := newStore(t)
		m, _ := s.Create(Input{Label: "n", Address: "a"})
		s.SetInventory(m.ID, redfish)
		again := redfish
		again.Disks = bmcDisks[:1]
		s.SetInventory(m.ID, again)
		if got := disksOf(t, s, m.ID); !same(got, bmcNames[:1]) {
			t.Fatalf("disks = %v, want %v", got, bmcNames[:1])
		}
	})
	t.Run("empty result keeps", func(t *testing.T) {
		for _, first := range []Inventory{inspect, redfish} {
			s := newStore(t)
			m, _ := s.Create(Input{Label: "n", Address: "a"})
			s.SetInventory(m.ID, first)
			s.SetInventory(m.ID, Inventory{Source: "ipmi", Serial: "SN1"})
			if got := disksOf(t, s, m.ID); len(got) != len(first.Disks) {
				t.Fatalf("after an empty %s fetch disks = %v", first.Source, got)
			}
		}
	})
}
