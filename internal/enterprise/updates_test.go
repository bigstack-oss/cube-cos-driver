package enterprise

import (
	"os/exec"
	"strings"
	"testing"
)

func TestResolveUpdateStoreDefaultsToALabSizedStore(t *testing.T) {
	got := ResolveUpdateStore(nil)
	want := UpdateStore{Enabled: true, Storage: "100Gi", QuotaGiB: 80}
	if got != want {
		t.Fatalf("ResolveUpdateStore(nil) = %+v, want %+v", got, want)
	}
	if err := ValidateUpdateStore(got); err != nil {
		t.Fatalf("the default store does not validate: %v", err)
	}
}

func TestResolveUpdateStoreDerivesTheQuotaFromTheSize(t *testing.T) {
	got := ResolveUpdateStore(&UpdateStore{Enabled: true, Storage: "1Ti"})
	if got.QuotaGiB != 819 {
		t.Errorf("quota for 1Ti = %d, want 819 (80%%)", got.QuotaGiB)
	}
	if off := ResolveUpdateStore(&UpdateStore{}); off.Enabled || off.Storage != "" {
		t.Errorf("a disabled store gained defaults: %+v", off)
	}
}

func TestValidateUpdateStore(t *testing.T) {
	ok := UpdateStore{Enabled: true, Storage: "100Gi", QuotaGiB: 80}
	for name, tc := range map[string]struct {
		mut     func(*UpdateStore)
		wantErr string
	}{
		"default":            {func(*UpdateStore) {}, ""},
		"disabled ignores":   {func(u *UpdateStore) { *u = UpdateStore{Storage: "junk", QuotaGiB: 999} }, ""},
		"class":              {func(u *UpdateStore) { u.StorageClass = "csi-rbd-sc" }, ""},
		"host path":          {func(u *UpdateStore) { u.HostPath = "/var/lib/advisor/updates" }, ""},
		"Ti":                 {func(u *UpdateStore) { u.Storage = "2Ti"; u.QuotaGiB = 2000 }, ""},
		"quota equal":        {func(u *UpdateStore) { u.QuotaGiB = 100 }, "less than storage"},
		"quota over":         {func(u *UpdateStore) { u.QuotaGiB = 200 }, "less than storage"},
		"quota zero":         {func(u *UpdateStore) { u.QuotaGiB = 0 }, "positive"},
		"size unit":          {func(u *UpdateStore) { u.Storage = "100G" }, "Gi or Ti"},
		"size garbage":       {func(u *UpdateStore) { u.Storage = "lots" }, "Gi or Ti"},
		"class invalid":      {func(u *UpdateStore) { u.StorageClass = "Bad Class" }, "storage class"},
		"relative host path": {func(u *UpdateStore) { u.HostPath = "srv/updates" }, "absolute"},
		"root host path":     {func(u *UpdateStore) { u.HostPath = "/" }, "below /"},
		"dotdot host path":   {func(u *UpdateStore) { u.HostPath = "/srv/../etc" }, "clean"},
		"comma host path":    {func(u *UpdateStore) { u.HostPath = "/srv/a,b" }, "commas"},
	} {
		u := ok
		tc.mut(&u)
		err := ValidateUpdateStore(u)
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error %v", name, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: error = %v, want one containing %q", name, err, tc.wantErr)
		}
	}
}

func installAdvisorCmd(t *testing.T, p InstallParams) string {
	t.Helper()
	for _, s := range BuildPlan(ModuleAdvisor, p, false, "/data", nil) {
		if s.Name == "install_advisor" {
			return s.Cmd
		}
	}
	t.Fatal("no install_advisor step")
	return ""
}

// Arguments 10-14 follow the provider model; each keeps its slot when empty.
func TestAdvisorInstallPassesThePackageStore(t *testing.T) {
	base := InstallParams{Project: "appfw", Framework: "appfw",
		AdvisorFile: "cube-advisor-1.2.3.pigz", AdvisorLBIP: "10.32.1.102"}

	if cmd := installAdvisorCmd(t, base); !strings.HasSuffix(cmd, " 'advisor' '' '' '' 'true' '100Gi' '' '' '80'") {
		t.Errorf("default store not passed: %q", cmd)
	}

	p := base
	p.AdvisorUpdates = &UpdateStore{Enabled: true, Storage: "500Gi", StorageClass: "fast", HostPath: "/srv/upd", QuotaGiB: 400}
	if cmd := installAdvisorCmd(t, p); !strings.HasSuffix(cmd, " 'true' '500Gi' 'fast' '/srv/upd' '400'") {
		t.Errorf("explicit store not passed: %q", cmd)
	}

	p.AdvisorUpdates = &UpdateStore{}
	if cmd := installAdvisorCmd(t, p); !strings.HasSuffix(cmd, " 'false' '' '' '' ''") {
		t.Errorf("disabled store not passed: %q", cmd)
	}
}

// runUpdateStore runs the script's package-store block with kubectl stubbed.
func runUpdateStore(t *testing.T, vars, kstub string) string {
	t.Helper()
	s := installAdvisorScript
	a := strings.Index(s, "# --- the package store ---")
	b := strings.Index(s, "helm upgrade --install cube-advisor ")
	if a < 0 || b < a {
		t.Fatal("cannot locate the package store block in install-advisor.sh")
	}
	script := `set -uo pipefail
fail() { echo "ERROR: $*"; exit 1; }
NS=cube-advisor; FRAMEWORK=appfw
` + vars + `
kstub() { ` + kstub + ` }; K=kstub
` + s[a:b] + `
printf 'ARG=%s\n' "${UPD_ARGS[@]}"
`
	o, _ := exec.Command("bash", "-c", script).CombinedOutput()
	return string(o)
}

func TestAdvisorInstallSetsThePackageStoreValues(t *testing.T) {
	out := runUpdateStore(t,
		`UPD_ENABLED=true UPD_STORAGE=100Gi UPD_CLASS= UPD_HOSTPATH= UPD_QUOTA=80`,
		`return 1;`)
	for _, want := range []string{
		"ARG=updates.enabled=true", "ARG=updates.storage=100Gi",
		"ARG=updates.storageClassName=", "ARG=updates.hostPath=", "ARG=updates.quotaGiB=80",
		"package store: PVC 100Gi, quota 80 GiB.",
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestAdvisorInstallRefusesAMissingStorageClass(t *testing.T) {
	out := runUpdateStore(t,
		`UPD_ENABLED=true UPD_STORAGE=100Gi UPD_CLASS=nope UPD_HOSTPATH= UPD_QUOTA=80`,
		`return 1;`)
	if !strings.Contains(out, "ERROR: storage class nope does not exist") {
		t.Errorf("a missing class was not refused:\n%s", out)
	}
}

func TestAdvisorInstallWarnsThatThePVCKeepsItsSize(t *testing.T) {
	out := runUpdateStore(t,
		`UPD_ENABLED=true UPD_STORAGE=200Gi UPD_CLASS= UPD_HOSTPATH= UPD_QUOTA=150`,
		`case "$*" in *"get pvc"*) printf 100Gi ;; *) return 1 ;; esac;`)
	if !strings.Contains(out, "keeps its size 100Gi (asked for 200Gi)") {
		t.Errorf("no resize warning:\n%s", out)
	}
}

func TestAdvisorInstallTurnsThePackageStoreOff(t *testing.T) {
	out := runUpdateStore(t, `UPD_ENABLED=false UPD_STORAGE= UPD_CLASS= UPD_HOSTPATH= UPD_QUOTA=`, `return 1;`)
	if !strings.Contains(out, "ARG=updates.enabled=false\n") || strings.Contains(out, "updates.storage") {
		t.Errorf("disabled store args wrong:\n%s", out)
	}
	if out := runUpdateStore(t, `UPD_ENABLED= UPD_STORAGE= UPD_CLASS= UPD_HOSTPATH= UPD_QUOTA=`, `return 1;`); strings.Contains(out, "updates.") {
		t.Errorf("no setting must leave the chart's values:\n%s", out)
	}
}

func TestAdvisorInstallPassesTheStoreToHelm(t *testing.T) {
	if !strings.Contains(installAdvisorScript, `"${UPD_ARGS[@]}" \`) {
		t.Error("UPD_ARGS never reach helm upgrade")
	}
}
