package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bigstack-oss/cube-cos-driver/internal/inventory"
	"github.com/bigstack-oss/cube-cos-driver/internal/orchestrator"
	"github.com/bigstack-oss/cube-cos-driver/internal/secret"
	"github.com/bigstack-oss/cube-cos-driver/internal/storage"
)

const refusalGrub = `set default='img-a (UEFI)'
set timeout=5

menuentry  'img-a (UEFI)' { linuxefi /img-a/bzImage rw quiet erst_disable pxe_via_nfs=192.0.2.1:/vol/img-a ; initrdefi /img-a/initrd.cgz }
`

func pxeServer(t *testing.T, pxeRoot string) *httptest.Server {
	t.Helper()
	dir, keyFile := deployData(t)
	return newTestServerCfg(t, Config{
		DataDir:        dir,
		SecretKeyFile:  keyFile,
		PXERoot:        pxeRoot,
		DeployExecutor: orchestrator.NewFakeExecutor(),
		DeployConfig:   orchestrator.Config{PollInterval: time.Millisecond, StageTimeout: 2 * time.Second},
	})
}

func startDeploy(t *testing.T, url string) (int, string) {
	t.Helper()
	resp := do(t, "POST", url+"/api/v1/clusters/"+depClusterID+"/deploy", []byte(`{"confirm":true}`))
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func noDeployRecord(t *testing.T, url string) {
	t.Helper()
	resp := do(t, "GET", url+"/api/v1/clusters/"+depClusterID+"/deploy", nil)
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("deploy record after a refused start = %d, want 404", resp.StatusCode)
	}
}

// A real-hardware driver with no PXE root cannot arm the boot entry.
func TestDeployStartRefusedWithoutPXERoot(t *testing.T) {
	dir, keyFile := deployData(t)
	box, err := secret.Load("", keyFile)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := inventory.NewStore(filepath.Join(dir, "machines"), box)
	if err != nil {
		t.Fatal(err)
	}
	ds, err := orchestrator.NewStore(filepath.Join(dir, "deploys"))
	if err != nil {
		t.Fatal(err)
	}
	// Fake executor: the test never drives a BMC, whatever the handler does.
	mgr := orchestrator.NewManager(ds, orchestrator.NewFakeExecutor(),
		orchestrator.Config{PollInterval: time.Millisecond, StageTimeout: 2 * time.Second})
	t.Cleanup(mgr.StopAll)
	mux := http.NewServeMux()
	(&deployHandlers{clusters: &storage.Store{DataDir: dir}, machines: inv, mgr: mgr, realHW: true}).register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	code, body := startDeploy(t, srv.URL)
	if code != 409 {
		t.Fatalf("deploy with no PXE root = %d %s, want 409", code, body)
	}
	if !strings.Contains(body, "PXE_ROOT") {
		t.Fatalf("refusal does not name PXE_ROOT: %s", body)
	}
	noDeployRecord(t, srv.URL)
}

func TestDeployStartRefusedWhenGrubCfgMissing(t *testing.T) {
	srv := pxeServer(t, t.TempDir())
	code, body := startDeploy(t, srv.URL)
	if code != 409 {
		t.Fatalf("deploy with no grub.cfg = %d %s, want 409", code, body)
	}
	if !strings.Contains(body, "PXE_ROOT") || !strings.Contains(body, "grub.cfg") {
		t.Fatalf("refusal does not name PXE_ROOT and grub.cfg: %s", body)
	}
	if strings.Contains(body, "no such file") {
		t.Fatalf("refusal leaks the raw file error: %s", body)
	}
	noDeployRecord(t, srv.URL)
}

func TestDeployStartPXEBusyIs409(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "grub.cfg"), []byte(refusalGrub), 0o644); err != nil {
		t.Fatal(err)
	}
	// Another driver holds the default-entry lock.
	if err := os.WriteFile(filepath.Join(root, ".cube-default.lock"), []byte("other:1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := pxeServer(t, root)
	code, body := startDeploy(t, srv.URL)
	if code != 409 {
		t.Fatalf("deploy while the PXE default is busy = %d %s, want 409", code, body)
	}
	if !strings.Contains(body, "PXE default is busy") {
		t.Fatalf("refusal does not say busy: %s", body)
	}
	noDeployRecord(t, srv.URL)
}

func TestStartupLogsUnusablePXERoot(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	root := t.TempDir()
	newTestServerCfg(t, Config{PXERoot: root, DeployExecutor: orchestrator.NewFakeExecutor()})
	if out := buf.String(); !strings.Contains(out, "PXE_ROOT") || !strings.Contains(out, root) || !strings.Contains(out, "grub.cfg") {
		t.Fatalf("start-up log does not report the PXE root: %q", out)
	}
}

func TestSaveRefusesMissingNetmaskWith400(t *testing.T) {
	srv := newTestServer(t)
	raw, _ := os.ReadFile("../model/testdata/ha3.json")
	d := mustClusterDetail(t, raw)
	d.NodeData[0].InitIFs[0].IPMask = ""
	body, _ := json.Marshal(d)
	resp := do(t, "PUT", srv.URL+"/api/v1/clusters/"+ha3ID, body)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 400 {
		t.Fatalf("save with no netmask = %d %s, want 400", resp.StatusCode, b)
	}
	if !strings.Contains(string(b), "netmask") || !strings.Contains(string(b), d.NodeData[0].Hostname) {
		t.Fatalf("refusal does not name the node and netmask: %s", b)
	}
}
