package main

import (
	"slices"
	"testing"
	"time"
)

func testCfg() Config {
	return Config{
		SurplusMinPower: 1500, SurplusMinDuration: 30 * time.Minute, SurplusOffDelay: 5 * time.Minute,
		SurplusMinSoc: 20, DhwMinTemp: 40, DhwMinTempHysteresis: 5, EvccFailsafeAfter: 15 * time.Minute,
	}
}

func ptr[T any](v T) *T { return &v }

func TestDecideLocksOutsideWindow(t *testing.T) {
	c := &controller{cfg: testCfg()}
	now := time.Now()
	lock, r := c.Decide(decisionInput{Now: now, HP: HeatPumpState{DhwTemp: 50}, Site: &SiteState{GridPower: 300}, TariffOK: now, StateOK: now})
	if !lock || len(r) != 0 {
		t.Fatalf("lock=%v reasons=%v", lock, r)
	}
	lock, r = c.Decide(decisionInput{Now: now, HP: HeatPumpState{DhwTemp: 50, Locked: true}, WindowActive: true, Site: &SiteState{}, TariffOK: now, StateOK: now})
	if lock || !slices.Contains(r, reasonCheapWindow) {
		t.Fatalf("lock=%v reasons=%v", lock, r)
	}
}

func TestDecideWaitsForDHWInProgress(t *testing.T) {
	tests := []struct {
		name     string
		opMode   uint16
		status   uint16
		locked   bool
		wantLock bool
	}{
		{name: "running", opMode: operationModeDHW, status: dhwStatusActive},
		{name: "status active, other op mode", opMode: 5, status: dhwStatusActive},
		{name: "requested, waiting for compressor", opMode: 5, status: dhwStatusRequested},
		{name: "requested during defrost", opMode: 4, status: dhwStatusRequested},
		{name: "requested during EVU block", opMode: 3, status: dhwStatusRequested},
		{name: "requested while heating served first", opMode: 0, status: dhwStatusRequested},
		{name: "no demand", opMode: 5, status: 1, wantLock: true},
		{name: "off", opMode: 5, status: 0, wantLock: true},
		{name: "already locked and requested stays locked", opMode: 5, status: dhwStatusRequested, locked: true, wantLock: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &controller{cfg: testCfg()}
			now := time.Now()
			hp := HeatPumpState{DhwTemp: 48, OperationMode: tt.opMode, DhwStatus: tt.status, Locked: tt.locked}
			lock, r := c.Decide(decisionInput{Now: now, HP: hp, Site: &SiteState{}, TariffOK: now, StateOK: now})
			if lock != tt.wantLock {
				t.Fatalf("lock=%v want %v, reasons %v", lock, tt.wantLock, r)
			}
			if !tt.wantLock && !slices.Equal(r, []string{reasonDhwInProgress}) {
				t.Fatalf("reasons %v", r)
			}
		})
	}
}

func TestDecideSurplus(t *testing.T) {
	c := &controller{cfg: testCfg()}
	t0 := time.Now()
	step := func(d time.Duration, grid float64, soc *float64) (bool, []string) {
		n := t0.Add(d)
		return c.Decide(decisionInput{Now: n, HP: HeatPumpState{DhwTemp: 50, Locked: true}, Site: &SiteState{GridPower: grid, BatterySoc: soc}, TariffOK: n, StateOK: n})
	}
	if lock, _ := step(0, -2000, ptr(50.0)); !lock {
		t.Fatal("surplus needs 30 min")
	}
	if lock, _ := step(29*time.Minute, -2000, ptr(50.0)); !lock {
		t.Fatal("not yet")
	}
	if lock, r := step(30*time.Minute, -2000, ptr(50.0)); lock || !slices.Contains(r, reasonSurplus) {
		t.Fatalf("surplus should unlock: %v", r)
	}
	// A short dip keeps it on (off delay), a long one ends it.
	if lock, _ := step(33*time.Minute, 200, ptr(50.0)); lock {
		t.Fatal("off delay")
	}
	if lock, _ := step(36*time.Minute, 200, ptr(50.0)); !lock {
		t.Fatal("surplus should have ended")
	}

	// Low SOC blocks surplus; interruption resets the timer.
	c = &controller{cfg: testCfg()}
	step(0, -3000, ptr(10.0))
	if lock, _ := step(40*time.Minute, -3000, ptr(10.0)); !lock {
		t.Fatal("SOC below minimum must block surplus")
	}
	c = &controller{cfg: testCfg()}
	step(0, -3000, nil)
	step(20*time.Minute, -1000, nil) // below threshold -> reset
	if lock, _ := step(40*time.Minute, -3000, nil); !lock {
		t.Fatal("timer must restart after interruption")
	}
	if lock, _ := step(70*time.Minute, -3000, nil); lock {
		t.Fatal("no battery -> SOC check skipped, 30 min elapsed")
	}
}

func TestDecideMinTempHysteresis(t *testing.T) {
	c := &controller{cfg: testCfg()}
	now := time.Now()
	in := func(temp float64, running bool) decisionInput {
		hp := HeatPumpState{DhwTemp: temp, Locked: true}
		if running {
			hp.DhwStatus = dhwStatusActive
		}
		return decisionInput{Now: now, HP: hp, Site: &SiteState{}, TariffOK: now, StateOK: now}
	}
	if lock, r := c.Decide(in(39, false)); lock || !slices.Contains(r, reasonMinTemp) {
		t.Fatal("below min must unlock")
	}
	if lock, _ := c.Decide(in(43, true)); lock {
		t.Fatal("hysteresis")
	}
	if lock, _ := c.Decide(in(46, true)); lock {
		t.Fatal("still running")
	}
	if lock, _ := c.Decide(in(46, false)); !lock {
		t.Fatal("recovered, should lock")
	}
}

func TestDecideFailsafe(t *testing.T) {
	c := &controller{cfg: testCfg()}
	now := time.Now()
	lock, r := c.Decide(decisionInput{Now: now, HP: HeatPumpState{DhwTemp: 50, Locked: true}, TariffOK: now.Add(-16 * time.Minute), StateOK: now})
	if lock || !slices.Contains(r, reasonFailsafe) {
		t.Fatalf("failsafe expected: %v", r)
	}
}
