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
		{Name: "/dev/sdb", SizeBytes: gib(4)},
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
		"":            "no install disk is set",
		"/dev/nosuch": "is not in the inventory",
		"/dev/sdb":    "smaller than the 32 GiB minimum",
		// Listed, but not names the installer can use.
		"Virtual Disk 0": "is not a device name such as /dev/sda — run Inspect on the server",
		"unsized":        "is not a device name such as /dev/sda — run Inspect on the server",
	} {
		code, body := assignDisk(t, srv, m.ID, disk)
		if code != 400 || !strings.Contains(body, want) || !strings.Contains(body, "node cube-1") || !strings.Contains(body, "srv-1") {
			t.Fatalf("assign osDisk=%q = %d %s, want 400 %q naming node and server", disk, code, body, want)
		}
	}
	for _, disk := range []string{"sda", "/dev/sda", "nvme0n1", "/dev/nvme0n1"} {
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

// A file with no bad rows answers "errors": [], never null: the page reads its length.
func TestImportCleanFileHasEmptyErrorList(t *testing.T) {
	srv := newTestServerCfg(t, Config{Discoverer: fakeDiscoverer{inv: inventory.Inventory{Serial: "SN"}}})
	out := importCSV(t, srv)
	if !strings.Contains(out, `"errors":[]`) {
		t.Fatalf("import = %s, want \"errors\":[]", out)
	}
}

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

// planProblems returns the plan's problem text per node.
func planProblems(t *testing.T, url string) map[string]string {
	t.Helper()
	resp := do(t, "GET", url+"/api/v1/clusters/"+depClusterID+"/deploy/plan", nil)
	defer resp.Body.Close()
	var plan struct {
		Nodes []struct {
			Hostname string `json:"hostname"`
			Problem  string `json:"problem"`
		} `json:"nodes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&plan); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, n := range plan.Nodes {
		out[n.Hostname] = n.Problem
	}
	return out
}

// deployDataWithDisks is the deploy fixture with cube-2's disk list and
// install disk replaced. The record is rewritten on disk: SetInventory keeps
// a device-named list when the new one has BMC names.
func deployDataWithDisks(t *testing.T, disks []inventory.Disk, osDisk string) (dir, keyFile string) {
	t.Helper()
	dir, keyFile = deployData(t)
	box, _ := secret.Load("", keyFile)
	inv, _ := inventory.NewStore(filepath.Join(dir, "machines"), box)
	machines, _ := inv.List()
	for _, m := range machines {
		if m.Label != "cube-2" {
			continue
		}
		if _, err := inv.Assign(m.ID, depClusterID, "cube-2", osDisk); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "machines", m.ID+".json")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var rec map[string]any
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatal(err)
		}
		rec["inventory"].(map[string]any)["disks"] = disks
		raw, _ = json.Marshal(rec)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, keyFile
}

// checkinOSDisk is the install disk the installer's check-in is answered with.
func checkinOSDisk(t *testing.T, url, host string) string {
	t.Helper()
	macs := map[string]string{"cube-1": macFor(0), "cube-2": macFor(1), "cube-3": macFor(2)}
	resp := do(t, "POST", url+"/api/v1/agents/preflight/checkin", []byte(`{"macs":["`+macs[host]+`"],"serial":"S"}`))
	defer resp.Body.Close()
	var pc struct {
		Appointed bool   `json:"appointed"`
		Hostname  string `json:"hostname"`
		OSDisk    string `json:"osDisk"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&pc); err != nil {
		t.Fatal(err)
	}
	if !pc.Appointed || pc.Hostname != host {
		t.Fatalf("check-in for %s = %+v", host, pc)
	}
	return pc.OSDisk
}

// The plan reports what the start refuses, in the same words, and the refusal
// is logged once with cluster, node and reason.
func TestPlanAndStartAgreeOnInstallDisk(t *testing.T) {
	inspect := []inventory.Disk{{Name: "/dev/sda", SizeBytes: gib(447)}, {Name: "/dev/sdb", SizeBytes: gib(4)}}
	for osDisk, want := range map[string]string{
		"Solid State Disk 0:1:0": `install disk "Solid State Disk 0:1:0" of server cube-2 is not a device name such as /dev/sda — run Inspect on the server, then assign it again and pick the disk`,
		"/dev/sdz":               `install disk "/dev/sdz" is not in the inventory of server cube-2 — assign the server again`,
		"/dev/sdb":               `install disk "/dev/sdb" of server cube-2 is 4.0 GiB, smaller than the 32 GiB minimum — assign the server again`,
	} {
		dir, keyFile := deployDataWithDisks(t, inspect, osDisk)
		logs := captureStdLog(t)
		fake := orchestrator.NewFakeExecutor()
		srv := newTestServerCfg(t, Config{DataDir: dir, SecretKeyFile: keyFile, DeployExecutor: fake,
			DeployConfig: orchestrator.Config{PollInterval: time.Millisecond, StageTimeout: 2 * time.Second}})
		problems := planProblems(t, srv.URL)
		if problems["cube-2"] != want || problems["cube-1"] != "" || problems["cube-3"] != "" {
			t.Fatalf("osDisk %s: plan problems = %q, want only cube-2: %q", osDisk, problems, want)
		}
		code, body := startDeploy(t, srv.URL)
		if code != 400 || !strings.Contains(body, "deploy refused: node cube-2: ") || !strings.Contains(body, strings.ReplaceAll(want, `"`, `\"`)) {
			t.Fatalf("osDisk %s: start = %d %s, want 400 with the plan's problem", osDisk, code, body)
		}
		line := "deploy refused: cluster " + depClusterID + " node cube-2: " + want
		if n := strings.Count(logs.String(), line); n != 1 {
			t.Fatalf("osDisk %s: refusal logged %d time(s), want 1:\n%s", osDisk, n, logs.String())
		}
		if len(fake.BootCalls()) != 0 {
			t.Fatal("a BMC was touched")
		}
	}
}

// A device path against a disk list with BMC names only (Redfish, no Inspect)
// cannot be checked: plan shows no problem and the start is accepted.
func TestDeployAcceptsDevicePathOnBMCNamedInventory(t *testing.T) {
	bmc := []inventory.Disk{
		{Name: "Solid State Disk 0:1:0", SizeBytes: 480103981056},
		{Name: "Physical Disk 0:1:3", SizeBytes: 4000225165312},
	}
	dir, keyFile := deployDataWithDisks(t, bmc, "/dev/sda")
	srv := newTestServerCfg(t, Config{DataDir: dir, SecretKeyFile: keyFile, DeployExecutor: orchestrator.NewFakeExecutor(),
		DeployConfig: orchestrator.Config{PollInterval: time.Millisecond, StageTimeout: 2 * time.Second}})
	if p := planProblems(t, srv.URL); p["cube-2"] != "" {
		t.Fatalf("plan problem = %q, want none", p["cube-2"])
	}
	if code, body := startDeploy(t, srv.URL); code != 202 {
		t.Fatalf("start = %d %s, want 202", code, body)
	}
}

// A BMC disk name stored as the install disk (picked before the UI stopped
// offering it) is a plan problem and a refused start: the installer would
// ignore it and install on a disk of its own choosing.
func TestDeployRefusesBMCNamedInstallDisk(t *testing.T) {
	bmc := []inventory.Disk{
		{Name: "Solid State Disk 0:1:0", SizeBytes: 480103981056},
		{Name: "Physical Disk 0:1:3", SizeBytes: 4000225165312},
	}
	want := `install disk "Solid State Disk 0:1:0" of server cube-2 is not a device name such as /dev/sda — run Inspect on the server, then assign it again and pick the disk`
	dir, keyFile := deployDataWithDisks(t, bmc, "Solid State Disk 0:1:0")
	fake := orchestrator.NewFakeExecutor()
	srv := newTestServerCfg(t, Config{DataDir: dir, SecretKeyFile: keyFile, DeployExecutor: fake,
		DeployConfig: orchestrator.Config{PollInterval: time.Millisecond, StageTimeout: 2 * time.Second}})
	if p := planProblems(t, srv.URL); p["cube-2"] != want {
		t.Fatalf("plan problem = %q, want %q", p["cube-2"], want)
	}
	code, body := startDeploy(t, srv.URL)
	if code != 400 || !strings.Contains(body, "deploy refused: node cube-2: ") || !strings.Contains(body, strings.ReplaceAll(want, `"`, `\"`)) {
		t.Fatalf("start = %d %s, want 400 with the plan's problem", code, body)
	}
	if len(fake.BootCalls()) != 0 {
		t.Fatal("a BMC was touched")
	}
}

// The installer honours a block device path only: a bare name stored as the
// install disk reaches it with /dev/.
func TestPreflightCheckinGivesDevicePath(t *testing.T) {
	for stored, want := range map[string]string{"sda": "/dev/sda", "/dev/nvme0n1": "/dev/nvme0n1"} {
		bmc := []inventory.Disk{{Name: "Solid State Disk 0:1:0", SizeBytes: 480103981056}}
		dir, keyFile := deployDataWithDisks(t, bmc, stored)
		srv := newTestServerCfg(t, Config{DataDir: dir, SecretKeyFile: keyFile, DeployExecutor: orchestrator.NewFakeExecutor(),
			DeployConfig: orchestrator.Config{PollInterval: time.Millisecond, StageTimeout: 2 * time.Second}})
		if code, body := startDeploy(t, srv.URL); code != 202 {
			t.Fatalf("start = %d %s, want 202", code, body)
		}
		if got := checkinOSDisk(t, srv.URL, "cube-2"); got != want {
			t.Fatalf("stored %q: check-in osDisk = %q, want %q", stored, got, want)
		}
	}
}

// The assignment route follows the same rule.
func TestAssignAcceptsDevicePathOnBMCNamedInventory(t *testing.T) {
	srv := newTestServerCfg(t, Config{Discoverer: fakeDiscoverer{inv: inventory.Inventory{Serial: "SN", Source: "redfish", Disks: []inventory.Disk{
		{Name: "Solid State Disk 0:1:0", SizeBytes: 480103981056},
	}}}})
	resp := do(t, "POST", srv.URL+"/api/v1/machines", []byte(`{"label":"srv-1","bmc":{"address":"192.0.2.11","username":"admin","password":"pw"}}`))
	m := decodeMachine(t, resp.Body)
	resp.Body.Close()
	if code, body := assignDisk(t, srv, m.ID, "/dev/sda"); code != 200 {
		t.Fatalf("assign /dev/sda = %d %s, want 200", code, body)
	}
	if code, body := assignDisk(t, srv, m.ID, ""); code != 400 || !strings.Contains(body, "no install disk is set") {
		t.Fatalf("assign empty = %d %s, want 400", code, body)
	}
	// The BMC's own name for the disk is refused, naming node, server and value.
	code, body := assignDisk(t, srv, m.ID, "Solid State Disk 0:1:0")
	for _, want := range []string{"node cube-1", "server srv-1", `Solid State Disk 0:1:0`, "run Inspect on the server, then assign it again and pick the disk"} {
		if code != 400 || !strings.Contains(body, want) {
			t.Fatalf("assign a BMC name = %d %s, want 400 with %q", code, body, want)
		}
	}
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
