package main

import (
	"bytes"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	goipmi "github.com/bougou/go-ipmi"
)

func gateRecord(stage byte) *goipmi.SEL {
	return &goipmi.SEL{OEMTimestamped: &goipmi.SELOEMTimestamped{
		Timestamp:      time.Now(),
		ManufacturerID: cubeManufacturerID,
		OEMDefined:     [6]byte{selGateGo[0], selGateGo[1], stage},
	}}
}

// A failed local SEL read still counts as "gate not there yet", but is logged.
func TestSELGateReadErrorIsLogged(t *testing.T) {
	orig, out := readLocalSEL, log.Writer()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer func() { readLocalSEL = orig; log.SetOutput(out) }()

	readLocalSEL = func() ([]*goipmi.SEL, error) { return nil, errors.New("kcs busy") }
	if selGatePresent(gateStageRestore) {
		t.Fatal("a failed read must not open the gate")
	}
	if got := buf.String(); !strings.Contains(got, "kcs busy") || !strings.Contains(got, "not there yet") {
		t.Fatalf("failed gate read not logged: %q", got)
	}

	// A good read finds only its own stage, and logs nothing.
	buf.Reset()
	readLocalSEL = func() ([]*goipmi.SEL, error) {
		return []*goipmi.SEL{nil, {}, gateRecord(gateStageRestore)}, nil
	}
	if !selGatePresent(gateStageRestore) {
		t.Fatal("restore gate record not found")
	}
	if selGatePresent(gateStageRestore + 1) {
		t.Fatal("another stage's gate read as present")
	}
	if buf.Len() != 0 {
		t.Fatalf("a good read logged: %q", buf.String())
	}
}
