package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bigstack-oss/cube-cos-driver/internal/orchestrator"
	"github.com/bigstack-oss/cube-cos-driver/internal/pxe"
)

func TestHealthz(t *testing.T) {
	handler, err := New(Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("got %d", resp.StatusCode)
	}
}

const restartGrub = `set default='stable (UEFI)'
set timeout=5
menuentry 'Boot local disk (UEFI)' { exit }
menuentry 'stable (UEFI)' { linuxefi /stable/bzImage rw quiet erst_disable pxe_via_nfs=192.0.2.1:/vol/stable ; initrdefi /stable/initrd.cgz }
menuentry 'picked (UEFI)' { linuxefi /picked/bzImage rw quiet erst_disable pxe_via_nfs=192.0.2.1:/vol/picked ; initrdefi /picked/initrd.cgz }
`

// A driver that starts on the data and PXE folders of a process killed during
// netboot fails the deploy it finds and puts grub.cfg back.
func TestStartRecoversDeployInterruptedByRestart(t *testing.T) {
	data, root := t.TempDir(), t.TempDir()
	grub := filepath.Join(root, "grub.cfg")
	if err := os.WriteFile(grub, []byte(restartGrub), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{DataDir: data, PXERoot: root, DeployExecutor: orchestrator.NewFakeExecutor(), Discoverer: fakeDiscoverer{}}

	// First process: creates the driver identity, then dies mid-netboot.
	if _, _, err := newHandler(cfg); err != nil {
		t.Fatal(err)
	}
	owner, err := pxe.OwnerID(filepath.Join(data, ".driver-id"))
	if err != nil {
		t.Fatal(err)
	}
	dead := &pxe.Flipper{Root: root, Holder: "dead:1", Owner: owner}
	if _, err := dead.Flip("picked (UEFI)", "autoinstall driver_server=http://192.0.2.9:3001"); err != nil {
		t.Fatal(err)
	}
	store, err := orchestrator.NewStore(filepath.Join(data, "deploys"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&orchestrator.Deploy{ClusterID: "c1", Nodes: map[string]*orchestrator.NodeDeploy{
		"n1": {Hostname: "n1", State: orchestrator.StateNetbooting},
	}}); err != nil {
		t.Fatal(err)
	}

	// Second process.
	srv := newTestServerCfg(t, cfg)
	if b, _ := os.ReadFile(grub); string(b) != restartGrub {
		t.Fatalf("grub.cfg not restored at start:\n%s", b)
	}
	if left, _ := filepath.Glob(filepath.Join(root, ".cube-default.*")); len(left) != 0 {
		t.Fatalf("PXE lock or flip record left: %v", left)
	}
	resp, err := http.Get(srv.URL + "/api/v1/clusters/c1/deploy")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var d orchestrator.Deploy
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatalf("deploy status: %v: %s", err, body)
	}
	nd := d.Nodes["n1"]
	if nd == nil || nd.State != orchestrator.StateError || nd.ErrCode != orchestrator.ErrInterrupted || !strings.Contains(nd.Message, "driver restart") {
		t.Fatalf("node after restart = %+v, want failed by the driver restart", nd)
	}
}
