package pxe

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Flipper implements orchestrator.PXEFlipper against a PXE root (grub.cfg dir).
// It repoints the default to a chosen image under the shared advisory lock and
// returns a restore func that sets the previous default back and releases the
// lock. The pre-flip state is kept in a record next to the lock for as long as
// the flip is live, so a flip outlived by its process can still be undone.
type Flipper struct {
	Root   string // grub.cfg directory (local, or an NFS mount of the PXE export)
	Holder string // this driver's identity recorded in the lock (host:pid)
	// Owner is the driver's id across restarts (see OwnerID). Empty: this
	// driver never claims a flip left by an earlier process.
	Owner string

	mu   sync.Mutex
	live bool // this process holds a flip it has not restored yet
}

// NewFlipper builds a Flipper; holder defaults to hostname:pid.
func NewFlipper(root string) *Flipper {
	host, _ := os.Hostname()
	return &Flipper{Root: root, Holder: fmt.Sprintf("%s:%d", host, os.Getpid())}
}

// OwnerID returns the driver id stored at path, creating it on first use.
func OwnerID(path string) (string, error) {
	if b, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(b)); id != "" {
			return id, nil
		}
	}
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	id := hex.EncodeToString(raw)
	if err := os.WriteFile(path, []byte(id+"\n"), 0o644); err != nil {
		return "", err
	}
	return id, nil
}

// stateName is the pre-flip record in the PXE root, next to the lock.
const stateName = ".cube-default.flip.json"

// flipState is grub.cfg's state before a flip. It is written once per flip,
// under the lock and before grub.cfg changes, and removed after the restore.
type flipState struct {
	Owner       string `json:"owner"`
	Lock        string `json:"lock"` // the lock file line of this flip
	PrevDefault string `json:"prevDefault"`
	Target      string `json:"target"`
	PrevArgs    string `json:"prevArgs"`
	PrevTimeout string `json:"prevTimeout"`
	// The target's kernel-arg segment and the default line(s) as written, so
	// the restore is byte for byte. Absent in a record from an older driver.
	PrevArgsRaw    *string  `json:"prevArgsRaw,omitempty"`
	PrevDefaultRaw []string `json:"prevDefaultRaw,omitempty"`
	At             string   `json:"at"`
}

func statePath(root string) string { return filepath.Join(root, stateName) }

// readState loads the flip record; ok is false when there is none.
func readState(root string) (st flipState, ok bool, err error) {
	b, err := os.ReadFile(statePath(root))
	if os.IsNotExist(err) {
		return st, false, nil
	}
	if err != nil {
		return st, false, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		// Unusable, and keeping it would block every later flip.
		fmt.Fprintf(os.Stderr, "pxe: dropping unreadable flip record: %v\n", err)
		_ = os.Remove(statePath(root))
		return flipState{}, false, nil
	}
	return st, true, nil
}

// lockLine returns the lock file's holder line ("" if there is no lock).
func lockLine(root string) string {
	f, err := os.Open(filepath.Join(root, lockName))
	if err != nil {
		return ""
	}
	defer f.Close()
	return scanFirstLine(f)
}

// restoreState puts grub.cfg back to st. It can be repeated. An entry that is
// no longer in grub.cfg is skipped; only a failed read or write is an error.
func restoreState(root string, st flipState) error {
	b, err := os.ReadFile(grubPath(root))
	if err != nil {
		return err
	}
	text := string(b)
	lines := strings.Split(text, "\n")
	if i := entryLine(lines, st.Target); i >= 0 && reEntryArgs.MatchString(lines[i]) {
		var err error
		if st.PrevArgsRaw != nil {
			err = setEntrySegment(root, st.Target, *st.PrevArgsRaw)
		} else {
			err = SetEntryArgs(root, st.Target, st.PrevArgs)
		}
		if err != nil {
			return err
		}
	}
	if st.PrevTimeout != "" {
		if err := SetTimeout(root, st.PrevTimeout); err != nil {
			return err
		}
	}
	hasPrev := false
	for _, m := range reMenu.FindAllStringSubmatch(text, -1) {
		hasPrev = hasPrev || m[1] == st.PrevDefault
	}
	if !hasPrev || !reDefault.MatchString(text) {
		fmt.Fprintf(os.Stderr, "pxe: previous default %q is gone from grub.cfg, default left as is\n", st.PrevDefault)
		return nil
	}
	if ok, err := setDefaultLines(root, st.PrevDefaultRaw); ok || err != nil {
		return err
	}
	return SetDefault(root, st.PrevDefault)
}

// recoverOwn undoes a flip this driver left behind before a restart: restores
// grub.cfg, then removes the record and the lock. Caller holds f.mu and has no
// live flip.
func (f *Flipper) recoverOwn() (string, error) {
	st, ok, err := readState(f.Root)
	if err != nil {
		return "", err
	}
	cur := lockLine(f.Root)
	if !ok {
		if cur != "" {
			return fmt.Sprintf("PXE default lock held by %s has no flip record, left in place; if no driver is deploying, grub.cfg may still be armed: check it by hand", cur), nil
		}
		return "", nil
	}
	if f.Owner == "" || st.Owner != f.Owner {
		return "", nil // another driver's flip
	}
	if cur != "" && cur != st.Lock {
		// Another driver took the lock over; grub.cfg is its to change now.
		return fmt.Sprintf("PXE default lock now held by %s; flip record kept for the next flip", cur), nil
	}
	if err := restoreState(f.Root, st); err != nil {
		return "", fmt.Errorf("restore grub.cfg after an interrupted flip: %w", err)
	}
	_ = os.Remove(statePath(f.Root))
	if cur != "" {
		_ = os.Remove(filepath.Join(f.Root, lockName))
	}
	return fmt.Sprintf("restored grub.cfg after an interrupted flip: default %q, entry %q disarmed, lock removed", st.PrevDefault, st.Target), nil
}

// Recover undoes a flip that an earlier process of this driver did not live to
// restore. Call it at start-up. msg says what was done or found ("" = nothing).
func (f *Flipper) Recover() (msg string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.live {
		return "", nil
	}
	return f.recoverOwn()
}

// Flip prepares the PXE entry for a driver-initiated boot: it points the
// default at the target image (the picked image, or the current default when
// image is "") and injects armArgs — the zero-touch arming (e.g. "autoinstall
// driver_server=http://<this-driver>") — into that entry's kernel line, all
// under the shared advisory lock. The returned restore func strips the args,
// puts the previous default back, and releases the lock. So the shared grub
// entry is armed only while THIS driver's deploy is booting.
func (f *Flipper) Flip(image, armArgs string) (func(), error) {
	if err := Check(f.Root); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.live {
		if _, err := f.recoverOwn(); err != nil {
			return nil, err
		}
	}
	release, err := AcquireLock(f.Root, f.Holder, time.Now)
	if err != nil {
		return nil, err
	}
	// A record that outlived its lock is a dead flip: undo it first, so the
	// state read below is never an armed one.
	if dead, ok, err := readState(f.Root); err != nil {
		release()
		return nil, err
	} else if ok {
		if err := restoreState(f.Root, dead); err != nil {
			release()
			return nil, err
		}
		_ = os.Remove(statePath(f.Root))
	}
	st := flipState{Owner: f.Owner, Lock: lockLine(f.Root), At: time.Now().UTC().Format(time.RFC3339)}
	if st.PrevDefault, err = CurrentDefault(f.Root); err != nil {
		release()
		return nil, err
	}
	st.Target = image
	if st.Target == "" {
		st.Target = st.PrevDefault // no image picked — arm whatever boots by default
	}
	seg, err := entrySegment(f.Root, st.Target)
	if err != nil {
		release()
		return nil, err
	}
	st.PrevArgs, st.PrevArgsRaw = strings.TrimSpace(seg), &seg
	if st.PrevDefaultRaw, err = defaultLines(f.Root); err != nil {
		release()
		return nil, err
	}
	if st.PrevTimeout, err = CurrentTimeout(f.Root); err != nil {
		release()
		return nil, err
	}
	rec, _ := json.Marshal(st)
	if err := writeFileAtomic(statePath(f.Root), rec, 0o644); err != nil {
		release()
		return nil, err
	}
	// Returns false when grub.cfg could not be restored; the record is then
	// kept so the next flip or start-up retries.
	undo := func() bool {
		if e := restoreState(f.Root, st); e != nil {
			fmt.Fprintf(os.Stderr, "pxe: restore grub.cfg: %v\n", e)
			return false
		}
		_ = os.Remove(statePath(f.Root))
		return true
	}
	arm := func() error {
		if st.Target != st.PrevDefault {
			if err := SetDefault(f.Root, st.Target); err != nil {
				return err
			}
		}
		if err := SetEntryArgs(f.Root, st.Target, armArgs); err != nil {
			return err
		}
		// Force auto-boot of the armed default; without this an ambient timeout=-1
		// leaves the node stuck at the grub menu and the deploy silently hangs.
		return SetTimeout(f.Root, "0")
	}
	if err := arm(); err != nil {
		undo()
		release()
		return nil, err
	}
	f.live = true
	var once sync.Once
	return func() {
		once.Do(func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			undo()
			release()
			f.live = false
		})
	}, nil
}
