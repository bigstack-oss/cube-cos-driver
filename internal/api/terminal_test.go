package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bigstack-oss/cube-cos-driver/internal/orchestrator"
)

// After a cancel the installer's own requests are answered so that it holds:
// stop on its report, no green light, no new appointment, and the deploy
// status stays cancelled.
func TestCancelledDeployAnswersInstallerToHold(t *testing.T) {
	srv, _ := deployFixture(t, orchestrator.NewFakeExecutor())
	base := srv.URL + "/api/v1"
	do(t, "POST", base+"/clusters/"+depClusterID+"/deploy", []byte(`{"confirm":true,"manual":true}`)).Body.Close()

	post := func(path string, body []byte, out any) {
		t.Helper()
		r := do(t, "POST", base+path, body)
		defer r.Body.Close()
		if out != nil {
			if err := json.NewDecoder(r.Body).Decode(out); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
		}
	}
	report := func(host string) (stop bool) {
		body, _ := json.Marshal(agentPfReport{ClusterID: depClusterID, Hostname: host, CarrierOK: true, ClockSkewSec: 0.1, Passed: true})
		var ans struct {
			Stop bool `json:"stop"`
		}
		post("/agents/preflight/report", body, &ans)
		return ans.Stop
	}
	checkin := func(path string) (appointed bool) {
		var ans struct {
			Appointed bool `json:"appointed"`
		}
		post(path, []byte(`{"macs":["`+macFor(0)+`"],"serial":"S"}`), &ans)
		return ans.Appointed
	}

	if !checkin("/agents/preflight/checkin") {
		t.Fatal("no appointment in a running deploy")
	}
	for _, h := range []string{"cube-1", "cube-2", "cube-3"} {
		if report(h) {
			t.Fatalf("%s told to stop in a running deploy", h)
		}
	}
	waitNode(t, srv, "cube-1", "preflight-ok")

	post("/clusters/"+depClusterID+"/deploy/cancel", nil, nil)

	for round := 0; round < 3; round++ {
		if !report("cube-1") {
			t.Fatal("a cancelled node's report was not answered with stop")
		}
		var g struct {
			Clear bool `json:"clear"`
		}
		post("/agents/preflight/greenlight", []byte(`{"clusterId":"`+depClusterID+`","hostname":"cube-1"}`), &g)
		if g.Clear {
			t.Fatal("green light 1 after a cancel")
		}
	}
	if checkin("/agents/preflight/checkin") || checkin("/agents/checkin") {
		t.Fatal("a cancelled node was appointed again")
	}
	if r := do(t, "POST", base+"/clusters/"+depClusterID+"/deploy/step/next", nil); r.StatusCode != 409 {
		t.Fatalf("Next on a cancelled deploy = %d, want 409", r.StatusCode)
	}

	var st struct {
		CanAdvance bool `json:"canAdvance"`
		Nodes      map[string]struct {
			State   string `json:"state"`
			ErrCode string `json:"errCode"`
			Light1  string `json:"light1"`
		} `json:"nodes"`
	}
	r := do(t, "GET", base+"/clusters/"+depClusterID+"/deploy", nil)
	json.NewDecoder(r.Body).Decode(&st)
	r.Body.Close()
	if st.CanAdvance {
		t.Fatal("a cancelled deploy offers Next")
	}
	for h, n := range st.Nodes {
		if n.State != "error" || n.ErrCode != "CANCELLED" || n.Light1 == "green" {
			t.Fatalf("%s = %+v, want error/CANCELLED", h, n)
		}
	}
}

// A cancel that reaches a node after its restore began says so in the deploy
// document, and the installer's restore-done is recorded without reviving it.
func TestCancelAtRestoringIsShownAsNotStopped(t *testing.T) {
	srv, _ := deployFixture(t, orchestrator.NewFakeExecutor())
	base := srv.URL + "/api/v1"
	do(t, "POST", base+"/clusters/"+depClusterID+"/deploy", []byte(`{"confirm":true}`)).Body.Close()
	post := func(path, body string, out any) {
		t.Helper()
		r := do(t, "POST", base+path, []byte(body))
		defer r.Body.Close()
		if out != nil {
			if err := json.NewDecoder(r.Body).Decode(out); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
		}
	}
	type node struct {
		State            string `json:"state"`
		ErrCode          string `json:"errCode"`
		Message          string `json:"message"`
		StoppedIn        string `json:"stoppedIn"`
		RestoreAfterStop string `json:"restoreAfterStop"`
		Progress         []struct{ Name, Status string }
	}
	get := func() (st struct {
		Status       string          `json:"status"`
		StatusReason string          `json:"statusReason"`
		Nodes        map[string]node `json:"nodes"`
	}) {
		t.Helper()
		r := do(t, "GET", base+"/clusters/"+depClusterID+"/deploy", nil)
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	for _, h := range []string{"cube-1", "cube-2", "cube-3"} {
		waitNode(t, srv, h, "imaged")
		body, _ := json.Marshal(agentPfReport{ClusterID: depClusterID, Hostname: h, CarrierOK: true, Passed: true})
		post("/agents/preflight/report", string(body), nil)
	}
	post("/agents/preflight/greenlight", `{"clusterId":"`+depClusterID+`","hostname":"cube-1"}`, nil)
	waitNode(t, srv, "cube-1", "restoring")

	post("/clusters/"+depClusterID+"/deploy/cancel", "", nil)
	st := get()
	n1 := st.Nodes["cube-1"]
	if n1.State != "error" || n1.ErrCode != "CANCELLED_TOO_LATE" || n1.StoppedIn != "restoring" || n1.RestoreAfterStop != "running" {
		t.Fatalf("cube-1 = %+v", n1)
	}
	if !strings.Contains(n1.Message, "disks are being overwritten") || !strings.Contains(n1.Message, "treat the server as wiped") {
		t.Fatalf("cube-1 message = %q", n1.Message)
	}
	if n1.Progress[0].Status != "done" || n1.Progress[1].Status != "active" {
		t.Fatalf("cube-1 progress = %+v", n1.Progress)
	}
	if n2 := st.Nodes["cube-2"]; n2.ErrCode != "CANCELLED" || n2.Message != "deploy cancelled by operator" || n2.RestoreAfterStop != "" || n2.Progress[0].Status != "error" {
		t.Fatalf("cube-2 = %+v", n2)
	}
	if st.Status != "cancelled" || st.StatusReason != "cancelled by the operator — restore not stopped, still running on cube-1" {
		t.Fatalf("status = %q %q", st.Status, st.StatusReason)
	}

	var ans struct {
		OK      bool `json:"ok"`
		Proceed bool `json:"proceed"`
	}
	post("/agents/restore-done", `{"macs":["`+macFor(0)+`"],"serial":"S"}`, &ans)
	if !ans.OK || ans.Proceed {
		t.Fatalf("restore-done answer = %+v, want ok without proceed", ans)
	}
	st = get()
	n1 = st.Nodes["cube-1"]
	if n1.State != "error" || n1.ErrCode != "CANCELLED_TOO_LATE" || n1.RestoreAfterStop != "done" {
		t.Fatalf("cube-1 after restore-done = %+v", n1)
	}
	if !strings.Contains(n1.Message, "installer is now waiting and will not boot the new system") {
		t.Fatalf("cube-1 message after restore-done = %q", n1.Message)
	}
	if n1.Progress[0].Status != "done" || n1.Progress[1].Status != "done" || n1.Progress[2].Status != "pending" {
		t.Fatalf("cube-1 progress after restore-done = %+v", n1.Progress)
	}
	if st.Status != "cancelled" || st.StatusReason != "cancelled by the operator — disks already overwritten on cube-1" {
		t.Fatalf("status after restore-done = %q %q", st.Status, st.StatusReason)
	}
	var g struct {
		Clear bool `json:"clear"`
	}
	post("/agents/preflight/greenlight", `{"clusterId":"`+depClusterID+`","hostname":"cube-1"}`, &g)
	if g.Clear {
		t.Fatal("green light 1 after a cancel")
	}
}
