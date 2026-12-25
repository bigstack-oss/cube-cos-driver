package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigstack-oss/cube-cos-driver/internal/inventory"
	"github.com/bigstack-oss/cube-cos-driver/internal/orchestrator"
	"github.com/bigstack-oss/cube-cos-driver/internal/secret"
)

// syncBuf is a log sink that is safe to read while goroutines still log.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// captureStdLog collects the process log for the rest of the test.
func captureStdLog(t *testing.T) *syncBuf {
	t.Helper()
	buf := &syncBuf{}
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return buf
}

func bodyOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func gib(n int64) int64 { return n << 30 }

// diskServer has one server whose inventory lists a small, a large, a /dev/
// and a RAID virtual disk.
func diskServer(t *testing.T) (*httptest.Server, inventory.Machine) {
	t.Helper()
	srv := newTestServerCfg(t, Config{Discoverer: fakeDiscoverer{inv: inventory.Inventory{Serial: "SN", Disks: []inventory.Disk{
		{Name: "dom", SizeBytes: gib(4)},
		{Name: "sda", SizeBytes: gib(480)},
		{Name: "/dev/nvme0n1", SizeBytes: gib(960)},
		{Name: "Virtual Disk 0", Model: "RAID virtual disk RAID1", SizeBytes: gib(446)},
		{Name: "unsized"},
	}}}})
	resp := do(t, "POST", srv.URL+"/api/v1/machines", []byte(`{"label":"srv-1","bmc":{"address":"192.0.2.11","username":"admin","password":"pw"}}`))
	m := decodeMachine(t, resp.Body)
	resp.Body.Close()
	return srv, m
}

func assignDisk(t *testing.T, srv *httptest.Server, id, disk string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"clusterId": "cl1", "hostname": "cube-1", "osDisk": disk})
	resp := do(t, "PUT", srv.URL+"/api/v1/machines/"+id+"/assignment", body)
	return resp.StatusCode, bodyOf(t, resp)
}

func TestAssignRefusesBadInstallDisk(t *testing.T) {
	srv, m := diskServer(t)
	for disk, want := range map[string]string{
		"":             "no install disk is set",
		"/dev/nosuch":  "is not in the inventory",
		"dom":          "smaller than the 32 GiB minimum",
		"Virtual Disk": "is not in the inventory",
	} {
		code, body := assignDisk(t, srv, m.ID, disk)
		if code != 400 || !strings.Contains(body, want) || !strings.Contains(body, "node cube-1") || !strings.Contains(body, "srv-1") {
			t.Fatalf("assign osDisk=%q = %d %s, want 400 %q naming node and server", disk, code, body, want)
		}
	}
	for _, disk := range []string{"sda", "/dev/sda", "nvme0n1", "/dev/nvme0n1", "Virtual Disk 0", "unsized"} {
		if code, body := assignDisk(t, srv, m.ID, disk); code != 200 {
			t.Fatalf("assign osDisk=%q = %d %s, want 200", disk, code, body)
		}
	}
}

// importCSV posts a two-row CSV and returns the response body.
func importCSV(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "machines.csv")
	fw.Write([]byte("label,bmc_address,bmc_username,bmc_password\nimp-1,192.0.2.21,admin,pw1\nimp-2,192.0.2.22,admin,pw2\n"))
	mw.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/api/v1/machines/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return bodyOf(t, resp)
}

func listMachines(t *testing.T, srv *httptest.Server) []inventory.Machine {
	t.Helper()
	resp := do(t, "GET", srv.URL+"/api/v1/machines", nil)
	defer resp.Body.Close()
	var list []inventory.Machine
	json.NewDecoder(resp.Body).Decode(&list)
	return list
}

// An import reads each new server's hardware in the background.
func TestImportFetchesInventory(t *testing.T) {
	srv := newTestServerCfg(t, Config{Discoverer: fakeDiscoverer{inv: inventory.Inventory{Serial: "SN", Disks: []inventory.Disk{{Name: "sda"}}}}})
	if out := importCSV(t, srv); !strings.Contains(out, `"created":2`) || !strings.Contains(out, `"fetching":2`) {
		t.Fatalf("import = %s", out)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		ok := 0
		for _, m := range listMachines(t, srv) {
			if m.FetchState == inventory.FetchOK && m.Inventory != nil {
				ok++
			}
		}
		if ok == 2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("imported servers have no inventory: %+v", listMachines(t, srv))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// An imported server whose fetch failed has no inventory: it shows the error
// and cannot be assigned.
func TestAssignRefusedWithoutInventory(t *testing.T) {
	srv := newTestServerCfg(t, Config{Discoverer: fakeDiscoverer{err: errDiscovery}})
	importCSV(t, srv)
	var list []inventory.Machine
	deadline := time.Now().Add(3 * time.Second)
	for {
		list = listMachines(t, srv)
		if len(list) == 2 && list[0].FetchState == inventory.FetchError && list[1].FetchState == inventory.FetchError {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fetch state never settled: %+v", list)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if list[0].FetchError == "" {
		t.Fatal("failed fetch carries no reason")
	}
	code, body := assignDisk(t, srv, list[0].ID, "sda")
	if code != 400 || !strings.Contains(body, "no hardware inventory") || !strings.Contains(body, "imp-1") {
		t.Fatalf("assign without inventory = %d %s", code, body)
	}
}

// Deploy start re-checks the install disk: an assignment stored before the
// check existed, or an inventory that changed since, is refused.
func TestDeployStartRefusesBadInstallDisk(t *testing.T) {
	dir, keyFile := deployData(t)
	box, _ := secret.Load("", keyFile)
	inv, _ := inventory.NewStore(filepath.Join(dir, "machines"), box)
	machines, _ := inv.List()
	var victim inventory.Machine
	for _, m := range machines {
		if m.Label == "cube-2" {
			victim = m
		}
	}
	if _, err := inv.Assign(victim.ID, depClusterID, "cube-2", "/dev/nosuch"); err != nil {
		t.Fatal(err)
	}
	fake := orchestrator.NewFakeExecutor()
	srv := newTestServerCfg(t, Config{DataDir: dir, SecretKeyFile: keyFile, DeployExecutor: fake,
		DeployConfig: orchestrator.Config{PollInterval: time.Millisecond, StageTimeout: 2 * time.Second}})
	code, body := startDeploy(t, srv.URL)
	if code != 400 || !strings.Contains(body, "node cube-2") || !strings.Contains(body, "/dev/nosuch") {
		t.Fatalf("deploy with a bad install disk = %d %s", code, body)
	}
	noDeployRecord(t, srv.URL)
	if len(fake.BootCalls()) != 0 {
		t.Fatal("a BMC was touched")
	}
	// The other nodes alone are fine.
	resp := do(t, "POST", srv.URL+"/api/v1/clusters/"+depClusterID+"/deploy", []byte(`{"confirm":true,"hostnames":["cube-1","cube-3"]}`))
	if resp.StatusCode != 202 {
		t.Fatalf("subset deploy = %d %s", resp.StatusCode, bodyOf(t, resp))
	}
	resp.Body.Close()
}

// A subset that leaves the master out is accepted and its nodes are not held.
func TestSubsetDeployWithoutMasterIsNotHeld(t *testing.T) {
	srv, _ := deployFixture(t, orchestrator.NewFakeExecutor())
	resp := do(t, "POST", srv.URL+"/api/v1/clusters/"+depClusterID+"/deploy", []byte(`{"confirm":true,"hostnames":["cube-2"]}`))
	if resp.StatusCode != 202 {
		t.Fatalf("deploy = %d %s", resp.StatusCode, bodyOf(t, resp))
	}
	resp.Body.Close()
	waitNode(t, srv, "cube-2", "imaged")
	out := bodyOf(t, do(t, "POST", srv.URL+"/api/v1/agents/checkin", []byte(`{"macs":["`+macFor(1)+`"]}`)))
	if !strings.Contains(out, `"appointed":true`) || strings.Contains(out, `"hold":true`) {
		t.Fatalf("checkin = %s, want appointed and not held", out)
	}
	do(t, "POST", srv.URL+"/api/v1/agents/applied", []byte(`{"macs":["`+macFor(1)+`"]}`)).Body.Close()
	st := bodyOf(t, do(t, "GET", srv.URL+"/api/v1/clusters/"+depClusterID+"/deploy", nil))
	if !strings.Contains(st, `"status":"done"`) {
		t.Fatalf("status = %s", st)
	}
}

// keyLossServer is the deploy fixture with passwords stored, started again
// after prep changed the key.
func keyLossServer(t *testing.T, prep func(dir, keyFile string) Config) (*httptest.Server, string, *syncBuf) {
	t.Helper()
	dir, keyFile := deployData(t)
	box, _ := secret.Load("", keyFile)
	inv, _ := inventory.NewStore(filepath.Join(dir, "machines"), box)
	machines, _ := inv.List()
	pw := "hunter2"
	for _, m := range machines {
		if _, err := inv.Update(m.ID, inventory.Input{Label: m.Label, Address: m.BMC.Address, Username: "admin", Password: &pw}); err != nil {
			t.Fatal(err)
		}
	}
	cfg := prep(dir, keyFile)
	cfg.DataDir = dir
	cfg.DeployExecutor = orchestrator.NewFakeExecutor()
	cfg.Discoverer = fakeDiscoverer{inv: inventory.Inventory{Serial: "SN"}}
	logs := captureStdLog(t)
	return newTestServerCfg(t, cfg), keyFile, logs
}

func TestLostKeyFileStartsDegraded(t *testing.T) {
	srv, keyFile, logs := keyLossServer(t, func(dir, keyFile string) Config {
		os.Rename(keyFile, keyFile+".lost")
		return Config{SecretKeyFile: keyFile}
	})
	if _, err := os.Stat(keyFile); !os.IsNotExist(err) {
		t.Fatalf("a new key file was written over stored passwords (%v)", err)
	}
	line := logs.String()
	for _, want := range []string{"ERROR secret key", "3 server(s)", "cube-1", "is missing", "re-enter the BMC password"} {
		if !strings.Contains(line, want) {
			t.Fatalf("start-up log lacks %q:\n%s", want, line)
		}
	}
	if strings.Count(line, "ERROR secret key") != 1 || strings.Contains(line, "hunter2") {
		t.Fatalf("start-up log:\n%s", line)
	}
	var first inventory.Machine
	for _, m := range listMachines(t, srv) {
		if !m.PasswordUnreadable || !m.HasPassword {
			t.Fatalf("%s: passwordUnreadable=%v", m.Label, m.PasswordUnreadable)
		}
		if m.Label == "cube-1" {
			first = m
		}
	}
	for name, resp := range map[string]*http.Response{
		"plan":    do(t, "GET", srv.URL+"/api/v1/clusters/"+depClusterID+"/deploy/plan", nil),
		"deploy":  do(t, "POST", srv.URL+"/api/v1/clusters/"+depClusterID+"/deploy", []byte(`{"confirm":true}`)),
		"fetch":   do(t, "POST", srv.URL+"/api/v1/machines/"+first.ID+"/fetch", nil),
		"inspect": do(t, "POST", srv.URL+"/api/v1/machines/inspect", []byte(`{"ids":["`+first.ID+`"]}`)),
		"edit":    do(t, "PUT", srv.URL+"/api/v1/machines/"+first.ID, []byte(`{"label":"cube-1","bmc":{"address":"192.0.2.1","username":"admin"}}`)),
	} {
		code, body := resp.StatusCode, bodyOf(t, resp)
		if code != 409 || !strings.Contains(body, "re-enter the BMC password for server cube-") {
			t.Fatalf("%s = %d %s, want 409 asking for the password", name, code, body)
		}
	}
	// Entering the password again clears the flag and writes the new key.
	resp := do(t, "PUT", srv.URL+"/api/v1/machines/"+first.ID, []byte(`{"label":"cube-1","bmc":{"address":"192.0.2.1","username":"admin","password":"new"}}`))
	if m := decodeMachine(t, resp.Body); resp.StatusCode != 200 || m.PasswordUnreadable {
		t.Fatalf("re-entered password: %d unreadable=%v", resp.StatusCode, m.PasswordUnreadable)
	}
	resp.Body.Close()
	if fi, err := os.Stat(keyFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file after re-entry: %v", err)
	}
	if code := do(t, "POST", srv.URL+"/api/v1/machines/"+first.ID+"/fetch", nil).StatusCode; code != 202 {
		t.Fatalf("fetch after re-entry = %d", code)
	}
}

func TestChangedEnvKeyIsReported(t *testing.T) {
	srv, _, logs := keyLossServer(t, func(dir, keyFile string) Config {
		return Config{SecretKeyFile: keyFile, SecretKey: strings.Repeat("ab", 32)}
	})
	if line := logs.String(); !strings.Contains(line, "SNAPSHOT_SECRET_KEY is not the key") {
		t.Fatalf("start-up log:\n%s", line)
	}
	resp := do(t, "GET", srv.URL+"/api/v1/clusters/"+depClusterID+"/deploy/plan", nil)
	if code, body := resp.StatusCode, bodyOf(t, resp); code != 409 || strings.Contains(body, "cipher") {
		t.Fatalf("plan = %d %s", code, body)
	}
}

// With the right key nothing is logged or flagged, and a fresh data dir still
// gets its key file.
func TestKeyCheckQuietWhenReadable(t *testing.T) {
	srv, _, logs := keyLossServer(t, func(dir, keyFile string) Config { return Config{SecretKeyFile: keyFile} })
	if strings.Contains(logs.String(), "secret key") {
		t.Fatalf("log:\n%s", logs.String())
	}
	for _, m := range listMachines(t, srv) {
		if m.PasswordUnreadable {
			t.Fatalf("%s flagged", m.Label)
		}
	}
	fresh := t.TempDir()
	newTestServerCfg(t, Config{DataDir: fresh})
	if _, err := os.Stat(filepath.Join(fresh, ".secret-key")); err != nil {
		t.Fatalf("fresh data dir has no key file: %v", err)
	}
}
