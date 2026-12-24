package orchestrator

import (
	"context"
	"encoding/hex"
	"fmt"
	"log"
	"strings"
	"time"

	goipmi "github.com/bougou/go-ipmi"
)

// BMCs allow only a few concurrent RMCP+ sessions; a stale/half-open session
// (or the driver's own connect churn) can momentarily use them all up, so
// Connect fails "Insufficient resources to create a session". They free as the
// stale sessions time out, so retry the session open with backoff rather than
// failing the whole deploy.
const (
	bmcConnectAttempts = 6
	bmcConnectBackoff  = 10 * time.Second
)

// isSessionExhausted reports whether err is a transient BMC session shortage.
func isSessionExhausted(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "insufficient resource")
}

// IPMIExecutor drives real hardware: power/bootdev over IPMI lanplus, and
// install-stage observation via an injected Observer (pxeserver logs). Never
// used in CI — see FakeExecutor.
type IPMIExecutor struct {
	// Observer reports install progress by watching the pxeserver for a
	// node's MACs; nil disables observation (stays at netbooting).
	Observer Observer
}

// Observer reports the furthest install stage seen for a node's MACs.
type Observer interface {
	Stage(ctx context.Context, macs []string) (Stage, error)
}

// dial opens an IPMI lanplus session, retrying with backoff when the BMC is
// transiently out of session slots. When the node pins a cipher suite only that
// suite is tried -- on an exhausted BMC go-ipmi otherwise falls back through
// every suite, multiplying the failed open-session attempts and prolonging the
// shortage. A non-exhaustion error (auth, unreachable) returns immediately.
func dial(ctx context.Context, n Node) (*goipmi.Client, error) {
	host, port := splitHostPort(n.BMCAddress)
	var lastErr error
	for attempt := 1; attempt <= bmcConnectAttempts; attempt++ {
		client, err := goipmi.NewClient(host, port, n.BMCUser, n.BMCPass)
		if err != nil {
			return nil, err
		}
		client = client.WithInterface(goipmi.InterfaceLanplus)
		if n.BMCCipher > 0 {
			client = client.WithCipherSuiteID(goipmi.CipherSuiteID(n.BMCCipher))
		}
		if err = client.Connect(ctx); err == nil {
			return client, nil
		}
		lastErr = err
		_ = client.Close(ctx) // best-effort: don't leak a half-open session
		if !isSessionExhausted(err) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(bmcConnectBackoff):
		}
	}
	return nil, fmt.Errorf("bmc %s session unavailable after %d attempts: %w", n.BMCAddress, bmcConnectAttempts, lastErr)
}

func splitHostPort(addr string) (string, int) {
	port := 623
	host := addr
	for i := len(addr) - 1; i >= 0; i-- {
		if addr[i] == ':' {
			p := 0
			if _, err := fmt.Sscanf(addr[i+1:], "%d", &p); err == nil && p > 0 {
				host = addr[:i]
				port = p
			}
			break
		}
	}
	return host, port
}

func (e IPMIExecutor) Preflight(ctx context.Context, n Node) error {
	client, err := dial(ctx, n)
	if err != nil {
		return fmt.Errorf("bmc unreachable: %w", err)
	}
	defer client.Close(ctx)
	if _, err := client.GetChassisStatus(ctx); err != nil {
		return fmt.Errorf("chassis status: %w", err)
	}
	return nil
}

// bootValidKeep is boot option parameter 3, "BMC boot flag valid bit
// clearing": all five don't-clear bits (PEF, 60 s timeout, watchdog, reset
// button, power button). Without bit 3 a flag not followed by a restart within
// 60 s loses its valid bit and the next POST ignores it.
const bootValidKeep = 0x1f

// bootOptionSetter sends one Set System Boot Options parameter.
type bootOptionSetter func(param byte, data ...byte) error

// writeBootFlags tells the BMC to keep the valid bit (parameter 3), then sets
// the boot flags (parameter 5): valid + persistent + EFI + the device selector
// (0x04 PXE, 0x08 disk). A BMC that refuses parameter 3 still gets the flags;
// that error comes back as keepErr.
func writeBootFlags(set bootOptionSetter, dev byte) (keepErr, err error) {
	keepErr = set(0x03, bootValidKeep)
	return keepErr, set(0x05, 0xE0, dev, 0x00, 0x00, 0x00)
}

// setBootFlags sends the boot flags as raw IPMI commands. The high-level
// go-ipmi SetBootDevice sets flags MegaRAC firmware (sky SKY-7221) silently
// ignores — the node then boots its disk instead of PXE. This raw form is what
// those boards honor, and every other BMC (iDRAC, iLO, …) accepts it too, so
// it's used for all hardware.
func (e IPMIExecutor) setBootFlags(ctx context.Context, n Node, dev byte) error {
	client, err := dial(ctx, n)
	if err != nil {
		return err
	}
	defer client.Close(ctx)
	set := func(param byte, data ...byte) error {
		_, err := client.RawCommand(ctx, goipmi.NetFnChassisRequest, 0x08,
			append([]byte{param}, data...), "set-boot-options")
		return err
	}
	keepErr, err := writeBootFlags(set, dev)
	if keepErr != nil {
		log.Printf("ipmi: %s: boot flag valid bit clearing not set, the flag may expire after 60 s: %s",
			logSafe(n.Hostname), logSafe(keepErr.Error()))
	}
	return err
}

// SetBootPXE forces the next boot to EFI PXE (the install boot). Set fresh right
// before PowerCycle so the valid bit hasn't expired.
func (e IPMIExecutor) SetBootPXE(ctx context.Context, n Node) error {
	return e.setBootFlags(ctx, n, 0x04)
}

// SetBootDisk forces the boot device to the local disk. Set on restore-done so
// the post-install reboot lands on the installed OS — the install boot arms a
// *persistent* Force-PXE (what MegaRAC needs), so it must be overridden or the
// node re-PXEs and reinstalls forever.
func (e IPMIExecutor) SetBootDisk(ctx context.Context, n Node) error {
	return e.setBootFlags(ctx, n, 0x08)
}

// ReadBootFlags reads Get System Boot Options, param 5 (boot flags).
func (e IPMIExecutor) ReadBootFlags(ctx context.Context, n Node) (BootFlags, error) {
	client, err := dial(ctx, n)
	if err != nil {
		return BootFlags{}, err
	}
	defer client.Close(ctx)
	resp, err := client.RawCommand(ctx, goipmi.NetFnChassisRequest, 0x09,
		[]byte{0x05, 0x00, 0x00}, "get-boot-options")
	if err != nil {
		return BootFlags{}, err
	}
	return parseBootFlags(resp.Response)
}

// parseBootFlags decodes a param-5 response: version, selector, 5 data bytes.
func parseBootFlags(b []byte) (BootFlags, error) {
	if len(b) < 4 || b[1]&0x7f != 0x05 {
		return BootFlags{}, fmt.Errorf("unexpected boot options response %x", b)
	}
	data := b[2:]
	f := BootFlags{Valid: data[0]&0x80 != 0, Raw: hex.EncodeToString(data)}
	switch sel := (data[1] >> 2) & 0x0f; sel {
	case 0:
		f.Device = "none"
	case 1:
		f.Device = "pxe"
	case 2:
		f.Device = "disk"
	default:
		f.Device = fmt.Sprintf("selector 0x%x", sel)
	}
	return f, nil
}

// drivePower brings the chassis to the target power state, RE-ISSUING the
// control command until the chassis actually reports it (bounded). MegaRAC
// firmware silently drops the occasional power on/off, so a single command
// isn't enough — issuing once and moving on leaves a node stuck on (never
// reboots to PXE) or stuck off (never comes back). Already at target = no-op.
func drivePower(ctx context.Context, client *goipmi.Client, on bool) error {
	ctrl := goipmi.ChassisControlPowerDown
	if on {
		ctrl = goipmi.ChassisControlPowerUp
	}
	for attempt := 0; attempt < 6; attempt++ {
		if s, e := client.GetChassisStatus(ctx); e == nil && s.PowerIsOn == on {
			return nil
		}
		if _, err := client.ChassisControl(ctx, ctrl); err != nil {
			return err
		}
		for i := 0; i < 5; i++ { // poll ~10s before re-issuing
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
			if s, e := client.GetChassisStatus(ctx); e == nil && s.PowerIsOn == on {
				return nil
			}
		}
	}
	if on {
		return fmt.Errorf("chassis did not power on after retries")
	}
	return fmt.Errorf("chassis did not power off after retries")
}

// PowerCycle cold-cycles the node: force it off (verified), then on (verified).
// A warm ChassisControlPowerCycle is a no-op on MegaRAC, and a single off/on
// can be silently dropped, so we drive each transition to completion — reliable
// on every BMC, never worse.
func (e IPMIExecutor) PowerCycle(ctx context.Context, n Node) error {
	client, err := dial(ctx, n)
	if err != nil {
		return err
	}
	defer client.Close(ctx)
	if err := drivePower(ctx, client, false); err != nil {
		return err
	}
	return drivePower(ctx, client, true)
}

func (e IPMIExecutor) Observe(ctx context.Context, n Node) (Stage, error) {
	if e.Observer == nil {
		return StageNone, nil
	}
	return e.Observer.Stage(ctx, n.MACs)
}
