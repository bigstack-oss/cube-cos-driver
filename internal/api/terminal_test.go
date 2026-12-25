package api

import (
	"encoding/json"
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
