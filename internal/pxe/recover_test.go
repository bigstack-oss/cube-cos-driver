package pxe

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	rc6    = "v3.1.0-rc6 (UEFI)"
	armArg = "autoinstall driver_server=http://x:1"
)

func readGrub(t *testing.T, root string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "grub.cfg"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(root, name string) bool {
	_, err := os.Stat(filepath.Join(root, name))
	return err == nil
}

// wantClean asserts grub.cfg is back to the sample, with no lock and no record.
func wantClean(t *testing.T, root string) {
	t.Helper()
	if got := readGrub(t, root); got != sampleGrub {
		t.Fatalf("grub.cfg not back to its pre-deploy content:\n%s", got)
	}
	if exists(root, lockName) {
		t.Fatal("lock file left behind")
	}
	if exists(root, stateName) {
		t.Fatal("flip record left behind")
	}
}

// crash flips as owner and drops the restore func, like a killed driver.
func crash(t *testing.T, root, owner, image string) {
	t.Helper()
	f := &Flipper{Root: root, Holder: "old:1", Owner: owner}
	if _, err := f.Flip(image, armArg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readGrub(t, root), "autoinstall") {
		t.Fatal("flip did not arm grub.cfg")
	}
}

// The pre-flip state is on disk for as long as the flip is live.
func TestFlipKeepsPreFlipStateOnDisk(t *testing.T) {
	root := writeGrub(t)
	f := &Flipper{Root: root, Holder: "test:1", Owner: "drv-a"}
	restore, err := f.Flip(rc6, armArg)
	if err != nil {
		t.Fatal(err)
	}
	st, ok, err := readState(root)
	if err != nil || !ok {
		t.Fatalf("no flip record while armed: ok=%v err=%v", ok, err)
	}
	if st.Owner != "drv-a" || st.PrevDefault != "travis_cubecos (UEFI)" || st.Target != rc6 || st.PrevArgs != "" || st.PrevTimeout != "5" {
		t.Fatalf("flip record = %+v", st)
	}
	if st.Lock == "" || st.Lock != lockLine(root) {
		t.Fatalf("record lock %q does not name the lock file %q", st.Lock, lockLine(root))
	}
	restore()
	wantClean(t, root)
}

// A restarted driver undoes the flip its old process left behind.
func TestRecoverRestoresAfterCrash(t *testing.T) {
	root := writeGrub(t)
	crash(t, root, "drv-a", rc6)
	f := &Flipper{Root: root, Holder: "new:2", Owner: "drv-a"}
	msg, err := f.Recover()
	if err != nil {
		t.Fatal(err)
	}
	if msg == "" {
		t.Fatal("Recover reported nothing for an interrupted flip")
	}
	wantClean(t, root)
	// Nothing left to do on the next start.
	if msg, err := f.Recover(); err != nil || msg != "" {
		t.Fatalf("second Recover = %q, %v; want nothing", msg, err)
	}
	wantClean(t, root)
}

// Two restarts in a row, and a restart in the middle of a recovery, still end
// at the pre-deploy grub.cfg.
func TestRestartTwiceNeverRestoresArmedState(t *testing.T) {
	root := writeGrub(t)
	crash(t, root, "drv-a", rc6)
	// Second process dies half-way through its recovery: args stripped, the
	// default and timeout still flipped, record and lock still there.
	if err := SetEntryArgs(root, rc6, ""); err != nil {
		t.Fatal(err)
	}
	// Third process recovers.
	if _, err := (&Flipper{Root: root, Holder: "p3:3", Owner: "drv-a"}).Recover(); err != nil {
		t.Fatal(err)
	}
	wantClean(t, root)

	// Crash, then flip again without a recovery in between, then crash again.
	crash(t, root, "drv-a", rc6)
	crash(t, root, "drv-a", "")
	st, _, _ := readState(root)
	if st.PrevDefault != "travis_cubecos (UEFI)" || st.PrevArgs != "" || st.PrevTimeout != "5" {
		t.Fatalf("second flip recorded an armed state as previous: %+v", st)
	}
	if _, err := (&Flipper{Root: root, Holder: "p5:5", Owner: "drv-a"}).Recover(); err != nil {
		t.Fatal(err)
	}
	wantClean(t, root)
}

// A flip that takes over a dead driver's expired lock restores to the state
// before that driver's flip, not to its armed state.
func TestFlipNeverTreatsArmedStateAsPrevious(t *testing.T) {
	root := writeGrub(t)
	crash(t, root, "drv-dead", rc6)
	old := time.Now().Add(-lockTTL - time.Minute)
	if err := os.Chtimes(filepath.Join(root, lockName), old, old); err != nil {
		t.Fatal(err)
	}
	f := &Flipper{Root: root, Holder: "b:1", Owner: "drv-b"}
	restore, err := f.Flip("", armArg)
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := EntryArgs(root, rc6); a != "" {
		t.Fatalf("dead driver's arming left on %q: %q", rc6, a)
	}
	if a, _ := EntryArgs(root, "travis_cubecos (UEFI)"); a != armArg {
		t.Fatalf("new flip did not arm the real default: %q", a)
	}
	restore()
	wantClean(t, root)
}

// Another driver's live flip is not ours to undo.
func TestRecoverLeavesAnotherDriversFlip(t *testing.T) {
	root := writeGrub(t)
	crash(t, root, "drv-b", rc6)
	armed := readGrub(t, root)
	for _, owner := range []string{"drv-a", ""} {
		f := &Flipper{Root: root, Holder: "a:1", Owner: owner}
		if _, err := f.Recover(); err != nil {
			t.Fatal(err)
		}
		if readGrub(t, root) != armed || !exists(root, lockName) || !exists(root, stateName) {
			t.Fatalf("owner %q undid another driver's flip", owner)
		}
		if _, err := f.Flip("", armArg); err == nil {
			t.Fatalf("owner %q flipped over another driver's live lock", owner)
		}
	}
}

// A second flip from the same process is still refused while the first is live.
func TestFlipRefusedWhileOwnFlipIsLive(t *testing.T) {
	root := writeGrub(t)
	f := &Flipper{Root: root, Holder: "a:1", Owner: "drv-a"}
	restore, err := f.Flip(rc6, armArg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Flip("", armArg); err == nil {
		t.Fatal("second flip accepted while the first is live")
	}
	if msg, err := f.Recover(); err != nil || msg != "" {
		t.Fatalf("Recover touched a live flip: %q, %v", msg, err)
	}
	if a, _ := EntryArgs(root, rc6); a != armArg {
		t.Fatalf("live flip was disturbed: %q", a)
	}
	restore()
	restore() // idempotent
	wantClean(t, root)
}

// An image removed from grub.cfg since the flip must not wedge recovery.
func TestRecoverWhenFlippedEntryIsGone(t *testing.T) {
	root := writeGrub(t)
	crash(t, root, "drv-a", rc6)
	var kept []string
	for _, ln := range strings.Split(readGrub(t, root), "\n") {
		if !strings.Contains(ln, "'"+rc6+"'") || strings.HasPrefix(ln, "set default") {
			kept = append(kept, ln)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "grub.cfg"), []byte(strings.Join(kept, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &Flipper{Root: root, Holder: "new:2", Owner: "drv-a"}
	if _, err := f.Recover(); err != nil {
		t.Fatal(err)
	}
	if d, _ := CurrentDefault(root); d != "travis_cubecos (UEFI)" {
		t.Fatalf("default = %q", d)
	}
	if to, _ := CurrentTimeout(root); to != "5" {
		t.Fatalf("timeout = %q", to)
	}
	if exists(root, lockName) || exists(root, stateName) {
		t.Fatal("lock or record left behind")
	}
}

// A lock with no record (an older driver's) cannot be attributed: report it,
// leave it.
func TestRecoverReportsLockWithoutRecord(t *testing.T) {
	root := writeGrub(t)
	if _, err := AcquireLock(root, "old:1", time.Now); err != nil {
		t.Fatal(err)
	}
	msg, err := (&Flipper{Root: root, Holder: "new:2", Owner: "drv-a"}).Recover()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "old:1") {
		t.Fatalf("Recover said %q, want the unknown lock holder named", msg)
	}
	if !exists(root, lockName) {
		t.Fatal("unattributed lock was removed")
	}
}

func TestOwnerIDIsStable(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".driver-id")
	a, err := OwnerID(p)
	if err != nil || len(a) < 16 {
		t.Fatalf("OwnerID = %q, %v", a, err)
	}
	b, err := OwnerID(p)
	if err != nil || a != b {
		t.Fatalf("OwnerID changed across starts: %q then %q (%v)", a, b, err)
	}
}
