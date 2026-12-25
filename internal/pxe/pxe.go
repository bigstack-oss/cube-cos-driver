// Package pxe manages a PXE server's GRUB boot config so the driver can offer
// an image dropdown at deploy time: enumerate the menu entries, temporarily
// repoint the default to an operator-picked image, and restore it after the
// nodes have booted. All writes to the shared grub.cfg are serialized by an
// advisory lock (the driver instances cooperate; see AcquireLock).
package pxe

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Entry is one GRUB menu entry (an installable PXE image).
type Entry struct {
	Name    string `json:"name"`
	Default bool   `json:"default"`
}

var (
	reMenu    = regexp.MustCompile(`(?m)^\s*menuentry\s+'([^']+)'`)
	reDefault = regexp.MustCompile(`(?m)^\s*set\s+default=(?:'([^']*)'|"([^"]*)"|(\S+))`)
)

// ErrUnusable: the PXE root has no readable grub.cfg.
var ErrUnusable = errors.New("PXE_ROOT has no readable grub.cfg")

// ErrBusy: another deploy or inspect holds the default-entry lock.
var ErrBusy = errors.New("PXE default is busy")

// Check reports whether root holds a readable grub.cfg.
func Check(root string) error {
	if _, err := os.ReadFile(grubPath(root)); err != nil {
		return fmt.Errorf("%w in %s — set it to the folder that holds the PXE server's grub.cfg", ErrUnusable, root)
	}
	return nil
}

// grubPath is the grub.cfg inside the PXE root.
func grubPath(root string) string { return filepath.Join(root, "grub.cfg") }

// currentDefault returns the value of `set default=` in the text ("" if none).
func currentDefault(text string) string {
	m := reDefault.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	for _, g := range m[1:] {
		if g != "" {
			return g
		}
	}
	return ""
}

// ListEntries parses the PXE root's grub.cfg into its menu entries, marking the
// one the `set default=` line currently points at. "Boot local disk" entries
// are excluded — they are not installable images.
func ListEntries(root string) ([]Entry, error) {
	b, err := os.ReadFile(grubPath(root))
	if err != nil {
		return nil, err
	}
	text := string(b)
	def := currentDefault(text)
	var out []Entry
	for _, m := range reMenu.FindAllStringSubmatch(text, -1) {
		name := m[1]
		if strings.Contains(strings.ToLower(name), "local disk") {
			continue
		}
		out = append(out, Entry{Name: name, Default: name == def})
	}
	return out, nil
}

// CurrentDefault returns the grub.cfg's current default entry name.
func CurrentDefault(root string) (string, error) {
	b, err := os.ReadFile(grubPath(root))
	if err != nil {
		return "", err
	}
	return currentDefault(string(b)), nil
}

// SetDefault rewrites the `set default=` line to point at entry. It errors if
// entry is not a real menuentry (so we never point the default at nothing).
func SetDefault(root, entry string) error {
	path := grubPath(root)
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	text := string(b)
	found := false
	for _, m := range reMenu.FindAllStringSubmatch(text, -1) {
		if m[1] == entry {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("no menuentry %q in %s", entry, path)
	}
	if !reDefault.MatchString(text) {
		return fmt.Errorf("no 'set default=' line in %s", path)
	}
	out := reDefault.ReplaceAllString(text, "set default='"+entry+"'")
	return writeFileAtomic(path, []byte(out), 0o644)
}

// reTimeout captures the `set timeout=` line: group 1 is the prefix, group 2 the
// value.
var reTimeout = regexp.MustCompile(`(?m)^(\s*set\s+timeout=)(\S+)`)

// CurrentTimeout returns the grub.cfg's `set timeout=` value ("" if no line).
func CurrentTimeout(root string) (string, error) {
	b, err := os.ReadFile(grubPath(root))
	if err != nil {
		return "", err
	}
	m := reTimeout.FindStringSubmatch(string(b))
	if m == nil {
		return "", nil
	}
	return m[2], nil
}

// SetTimeout rewrites the `set timeout=` line to value. A driver-armed deploy
// forces "0" so the node auto-boots the armed default; an ambient timeout=-1
// (from another grub generator) would otherwise strand the node at the menu.
// No-op if grub.cfg has no timeout line.
func SetTimeout(root, value string) error {
	path := grubPath(root)
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	text := string(b)
	if !reTimeout.MatchString(text) {
		return nil
	}
	out := reTimeout.ReplaceAllString(text, "${1}"+value)
	return writeFileAtomic(path, []byte(out), 0o644)
}

// reEntryArgs captures the custom kernel-arg segment of a menuentry's linuxefi
// line — everything between "erst_disable" and the "pxe_via_nfs="/"pxe_net_busid="
// marker. The driver injects zero-touch arming (autoinstall driver_server=…)
// there for a deploy and strips it after.
var reEntryArgs = regexp.MustCompile(`(erst_disable)(.*?)( pxe_(?:via_nfs|net_busid)=)`)

// entryLine finds the index of the menuentry line for entry (its linuxefi line).
func entryLine(lines []string, entry string) int {
	for i, ln := range lines {
		if strings.Contains(ln, "'"+entry+"'") && strings.Contains(ln, "linuxefi") {
			return i
		}
	}
	return -1
}

// EntryArgs returns the custom kernel args currently set on entry ("" if none).
func EntryArgs(root, entry string) (string, error) {
	seg, err := entrySegment(root, entry)
	return strings.TrimSpace(seg), err
}

// entrySegment returns entry's kernel-arg segment as written, spaces included.
func entrySegment(root, entry string) (string, error) {
	b, err := os.ReadFile(grubPath(root))
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(b), "\n")
	i := entryLine(lines, entry)
	if i < 0 {
		return "", fmt.Errorf("no menuentry %q", entry)
	}
	m := reEntryArgs.FindStringSubmatch(lines[i])
	if m == nil {
		return "", nil
	}
	return m[2], nil
}

// SetEntryArgs rewrites entry's custom kernel-arg segment to args (empty clears
// it). It errors if entry is not a menuentry, so we never arm nothing.
func SetEntryArgs(root, entry, args string) error {
	if args != "" {
		args = " " + args
	}
	return setEntrySegment(root, entry, args)
}

// setEntrySegment writes seg as entry's kernel-arg segment, byte for byte.
func setEntrySegment(root, entry, seg string) error {
	path := grubPath(root)
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(string(b), "\n")
	i := entryLine(lines, entry)
	if i < 0 {
		return fmt.Errorf("no menuentry %q", entry)
	}
	loc := reEntryArgs.FindStringSubmatchIndex(lines[i])
	if loc == nil {
		return fmt.Errorf("menuentry %q has no erst_disable…pxe_ segment", entry)
	}
	lines[i] = lines[i][:loc[4]] + seg + lines[i][loc[5]:]
	return writeFileAtomic(path, []byte(strings.Join(lines, "\n")), 0o644)
}

// defaultLines returns every `set default=` match as written.
func defaultLines(root string) ([]string, error) {
	b, err := os.ReadFile(grubPath(root))
	if err != nil {
		return nil, err
	}
	return reDefault.FindAllString(string(b), -1), nil
}

// setDefaultLines puts raw back over the `set default=` matches, one for one.
// ok is false, and nothing is written, when their number has changed.
func setDefaultLines(root string, raw []string) (ok bool, err error) {
	path := grubPath(root)
	b, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	text := string(b)
	locs := reDefault.FindAllStringIndex(text, -1)
	if len(raw) == 0 || len(locs) != len(raw) {
		return false, nil
	}
	var out strings.Builder
	at := 0
	for i, loc := range locs {
		out.WriteString(text[at:loc[0]])
		out.WriteString(raw[i])
		at = loc[1]
	}
	out.WriteString(text[at:])
	return true, writeFileAtomic(path, []byte(out.String()), 0o644)
}

// writeFileAtomic writes via a temp file + rename in the same dir so a reader
// (or a crash) never sees a half-written grub.cfg.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".grub.cfg.*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	_ = f.Sync()
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	_ = os.Chmod(tmp, perm)
	return os.Rename(tmp, path)
}

// scanFirstLine returns the first line of a reader (holder identity in a lock).
func scanFirstLine(r *os.File) string {
	s := bufio.NewScanner(r)
	if s.Scan() {
		return strings.TrimSpace(s.Text())
	}
	return ""
}

// lockName is the advisory lockfile in the PXE root guarding the default entry.
const lockName = ".cube-default.lock"

// lockTTL bounds how long a lock is honored before another driver may steal it
// — so a crashed/hung holder (e.g. a node stuck in POST) can't wedge the shared
// default forever.
const lockTTL = 30 * time.Minute

// AcquireLock takes the advisory default-entry lock in the PXE root. holder
// identifies this driver (host:pid) and is recorded for diagnostics. It is a
// cooperative lock: only cube-cos-driver instances honor it. Returns a release
// func. now is injected for tests.
func AcquireLock(root, holder string, now func() time.Time) (release func(), err error) {
	path := filepath.Join(root, lockName)
	acquire := func() (*os.File, error) {
		return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	}
	f, err := acquire()
	if err != nil {
		if !os.IsExist(err) {
			return nil, err
		}
		// Held — steal only if stale (older than TTL).
		if fi, serr := os.Stat(path); serr == nil && now().Sub(fi.ModTime()) > lockTTL {
			_ = os.Remove(path)
			if f, err = acquire(); err != nil {
				return nil, fmt.Errorf("lock held and stale-steal failed: %w", err)
			}
		} else {
			existing := ""
			if ef, oerr := os.Open(path); oerr == nil {
				existing = scanFirstLine(ef)
				ef.Close()
			}
			return nil, fmt.Errorf("%w (held by %s) — another deploy is booting", ErrBusy, existing)
		}
	}
	fmt.Fprintf(f, "%s\t%s\n", holder, now().UTC().Format(time.RFC3339))
	f.Close()
	return func() { os.Remove(path) }, nil
}
