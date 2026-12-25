package pxe

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// realGrub has the line shape a PXE server writes for an entry with no custom
// kernel arguments: two spaces between erst_disable and pxe_via_nfs=.
const realGrub = `set default='v3.1.0-rc6 (UEFI)'
set timeout=10

menuentry  'v3.1.0-rc6 (UEFI)' { linuxefi /v3.1.0-rc6/vmlinuz rw root=/dev/ram0 ramdisk_size=1077280KB net.ifnames=0 init= console=tty0 console=ttyS0 quiet erst_disable  pxe_via_nfs=192.0.2.10:/pxe/v3.1.0-rc6 ; initrdefi /v3.1.0-rc6/initrd.img }
menuentry 'v3.2.0-rc5 (UEFI)' { linuxefi /v3.2.0-rc5/vmlinuz rw root=/dev/ram0 ramdisk_size=1077280KB net.ifnames=0 init= console=tty0 console=ttyS0 quiet erst_disable pxe_via_nfs=192.0.2.10:/pxe/v3.2.0-rc5 ; initrdefi /v3.2.0-rc5/initrd.img }
menuentry  'CUBE_3.2.0 (UEFI)' { linuxefi /CUBE_3.2.0/bzImage rw root=/dev/ram0 ramdisk_size=692388KB net.ifnames=0 init= console=tty0 console=ttyS0 quiet erst_disable  pxe_via_nfs=192.0.2.10:/pxe/CUBE_3.2.0 ; initrdefi /CUBE_3.2.0/pxe_initramfs.cgz }
menuentry  'custom args (UEFI)' { linuxefi /custom/bzImage rw root=/dev/ram0 quiet erst_disable   foo=1  bar=2  pxe_via_nfs=192.0.2.10:/pxe/custom ; initrdefi /custom/pxe_initramfs.cgz }
`

const cube = "CUBE_3.2.0 (UEFI)"

func writeGrubText(t *testing.T, text string) string {
	t.Helper()
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "grub.cfg"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return d
}

// wantExact asserts grub.cfg equals want byte for byte, with no lock or record.
func wantExact(t *testing.T, root, want, when string) {
	t.Helper()
	if got := readGrub(t, root); got != want {
		t.Fatalf("%s: grub.cfg differs from the pre-arm file\n got: %q\nwant: %q", when, got, want)
	}
	if exists(root, lockName) || exists(root, stateName) {
		t.Fatalf("%s: lock or flip record left behind", when)
	}
}

// Arm then restore gives back the same bytes, round after round.
func TestRestoreIsByteForByte(t *testing.T) {
	for _, image := range []string{cube, "", "v3.2.0-rc5 (UEFI)", "custom args (UEFI)"} {
		root := writeGrubText(t, realGrub)
		f := &Flipper{Root: root, Holder: "test:1", Owner: "drv-a"}
		for round := 1; round <= 3; round++ {
			restore, err := f.Flip(image, armArg)
			if err != nil {
				t.Fatal(err)
			}
			if readGrub(t, root) == realGrub {
				t.Fatalf("image %q: flip did not arm grub.cfg", image)
			}
			restore()
			wantExact(t, root, realGrub, "image "+image)
		}
	}
}

// The default line keeps its own quoting and indent.
func TestRestoreKeepsDefaultLineAsWritten(t *testing.T) {
	text := "# pxe menu\n\n  set default=\"v3.1.0-rc6 (UEFI)\"\n" + realGrub[len("set default='v3.1.0-rc6 (UEFI)'\n"):]
	for _, image := range []string{cube, ""} {
		root := writeGrubText(t, text)
		f := &Flipper{Root: root, Holder: "test:1", Owner: "drv-a"}
		restore, err := f.Flip(image, armArg)
		if err != nil {
			t.Fatal(err)
		}
		restore()
		wantExact(t, root, text, "image "+image)
	}
}

// A restarted driver restores the same bytes from the record on disk.
func TestRecoverIsByteForByte(t *testing.T) {
	root := writeGrubText(t, realGrub)
	crash(t, root, "drv-a", cube)
	f := &Flipper{Root: root, Holder: "new:2", Owner: "drv-a"}
	if msg, err := f.Recover(); err != nil || msg == "" {
		t.Fatalf("Recover = %q, %v", msg, err)
	}
	wantExact(t, root, realGrub, "after restart")

	// A dead flip found by the next flip is undone exactly too.
	crash(t, root, "drv-a", cube)
	_ = os.Remove(filepath.Join(root, lockName))
	g := &Flipper{Root: root, Holder: "new:3", Owner: "drv-b"}
	restore, err := g.Flip("", armArg)
	if err != nil {
		t.Fatal(err)
	}
	restore()
	wantExact(t, root, realGrub, "after a dead flip")
}

// A record written before the raw fields existed still restores.
func TestRecoverOldRecordWithoutRawFields(t *testing.T) {
	root := writeGrubText(t, realGrub)
	crash(t, root, "drv-a", cube)
	st, ok, err := readState(root)
	if err != nil || !ok {
		t.Fatalf("no flip record: %v", err)
	}
	st.PrevArgsRaw, st.PrevDefaultRaw = nil, nil
	rec, _ := json.Marshal(st)
	if err := os.WriteFile(statePath(root), rec, 0o644); err != nil {
		t.Fatal(err)
	}
	f := &Flipper{Root: root, Holder: "new:2", Owner: "drv-a"}
	if _, err := f.Recover(); err != nil {
		t.Fatal(err)
	}
	if a, _ := EntryArgs(root, cube); a != "" {
		t.Fatalf("entry still armed: %q", a)
	}
	if d, _ := CurrentDefault(root); d != "v3.1.0-rc6 (UEFI)" {
		t.Fatalf("default = %q", d)
	}
}
