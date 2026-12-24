package generator

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bigstack-oss/cube-cos-driver/internal/model"
)

func diff(want, got string) string {
	w := strings.Split(want, "\n")
	g := strings.Split(got, "\n")
	var b strings.Builder
	n := max(len(w), len(g))
	for i := 0; i < n; i++ {
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		if wl != gl {
			fmt.Fprintf(&b, "line %d:\n  want: %q\n  got:  %q\n", i+1, wl, gl)
		}
	}
	return b.String()
}

func mustUnmarshalFile(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
}

func TestRenderGolden(t *testing.T) {
	fixtures, err := filepath.Glob("testdata/fixtures/*.json")
	if err != nil || len(fixtures) == 0 {
		t.Fatalf("no fixtures: %v", err)
	}
	for _, f := range fixtures {
		var d model.ClusterDetail
		mustUnmarshalFile(t, f, &d)
		ctl := GetControlInfo(d.NodeData)
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		for _, n := range d.NodeData {
			dir := filepath.Join("testdata/golden", name, n.Hostname)
			check := func(file, got string) {
				t.Helper()
				want, err := os.ReadFile(filepath.Join(dir, file))
				if err != nil {
					t.Fatal(err)
				}
				if got != string(want) {
					t.Errorf("%s/%s/%s mismatch:\n%s", name, n.Hostname, file, diff(string(want), got))
				}
			}
			check("cubesys1_0.yml", RenderCubesys(n, d.ClusterConfig, ctl))
			check("network1_0.yml", RenderNetwork(n, d.ClusterConfig))
			check("time1_0.yml", RenderTime(d.ClusterConfig))
		}
	}
}

func TestGetControlInfo(t *testing.T) {
	var d model.ClusterDetail
	mustUnmarshalFile(t, "testdata/fixtures/mixed-roles.json", &d)
	ctl := GetControlInfo(d.NodeData)
	// control, moderator, edge-core have control function; compute/storage don't.
	if strings.Join(ctl.Hostnames, ",") != "ctrl-1,mod-1,edge-1" {
		t.Fatalf("hostnames = %v", ctl.Hostnames)
	}
	if ctl.IPs[0] != "10.10.0.1" {
		t.Fatalf("ips = %v", ctl.IPs)
	}
}

// An enabled interface with no address (bond member, bond or VLAN parent,
// provider NIC) is static with no address: no ipaddr, never a zero netmask.
func TestRenderNetworkNoAddressShipsNoZeroMask(t *testing.T) {
	n := model.NodeConfig{
		Hostname:       "n1",
		DefaultIF:      model.IFInfo{ID: "a"},
		DefaultGateway: "10.0.0.254",
		InitIFs: []model.IF{
			{ID: "a", Type: "init", Name: "IF.1", Enabled: true, IPAddr: "10.0.0.1", IPMask: "255.255.255.0"},
			{ID: "b", Type: "init", Name: "IF.2", Enabled: true},
			{ID: "c", Type: "init", Name: "IF.3", Enabled: true, Master: "d"},
			{ID: "e", Type: "init", Name: "IF.4", Enabled: true, IPAddr: " ", IPMask: " "},
		},
		BondIFs: []model.IF{{ID: "d", Type: "bond", Name: "bond0", Enabled: true, Slaves: []string{"c"}}},
	}
	if err := ValidateNodeNetwork(n); err != nil {
		t.Fatalf("an enabled interface with no address must stay valid: %v", err)
	}
	got := RenderNetwork(n, model.ClusterConfig{})
	if strings.Contains(got, "0.0.0.0") {
		t.Errorf("rendered a zero address or netmask:\n%s", got)
	}
	if c := strings.Count(got, "ipaddr:"); c != 1 {
		t.Errorf("ipaddr lines = %d, want 1 (IF.1 only):\n%s", c, got)
	}
	if c := strings.Count(got, "netmask:"); c != 1 {
		t.Errorf("netmask lines = %d, want 1 (IF.1 only):\n%s", c, got)
	}
	for _, want := range []string{"ipaddr: 10.0.0.1", "netmask: 255.255.255.0", "gateway: 10.0.0.254"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	// Still static: the node must not start DHCP on these ports.
	if c := strings.Count(got, "dhcp: false"); c != 5 {
		t.Errorf("static ipv4 stanzas = %d, want 5:\n%s", c, got)
	}
}
