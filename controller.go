package main

import (
	"time"
)

// Reasons for allowing DHW (lock_hot_water = 0).
const (
	reasonCheapWindow   = "cheap-window"
	reasonSurplus       = "solar-surplus"
	reasonDhwInProgress = "dhw-in-progress"
	reasonMinTemp       = "dhw-below-min-temp"
	reasonFailsafe      = "failsafe-evcc-unavailable"
)

// decisionInput is everything one control step looks at.
type decisionInput struct {
	Now          time.Time
	HP           HeatPumpState
	Site         *SiteState // nil if /api/state failed this tick
	WindowActive bool
	TariffOK     time.Time // last successful tariff fetch
	StateOK      time.Time // last successful state fetch
}

// controller turns measurements into "lock DHW or not". It holds only the
// small amount of state needed for the surplus timer and the low-temperature
// hysteresis.
type controller struct {
	cfg Config

	surplusSince    time.Time // start of the current uninterrupted surplus
	surplusLastSeen time.Time
	surplusActive   bool
	lowTempActive   bool
}

// Decide returns whether DHW should be locked and, if not, why.
func (c *controller) Decide(in decisionInput) (lock bool, reasons []string) {
	c.updateSurplus(in)
	c.updateLowTemp(in.HP)

	if in.WindowActive {
		reasons = append(reasons, reasonCheapWindow)
	}
	if c.surplusActive {
		reasons = append(reasons, reasonSurplus)
	}
	if c.lowTempActive {
		reasons = append(reasons, reasonMinTemp)
	}
	if c.cfg.EvccFailsafeAfter > 0 &&
		(in.Now.Sub(in.TariffOK) >= c.cfg.EvccFailsafeAfter || in.Now.Sub(in.StateOK) >= c.cfg.EvccFailsafeAfter) {
		reasons = append(reasons, reasonFailsafe)
	}
	// Never interrupt a DHW charge, running or pending (status "requested",
	// e.g. during defrost or an EVU block): lock only once the controller
	// reports no demand.
	if !in.HP.Locked && in.HP.DhwInProgress() {
		reasons = append(reasons, reasonDhwInProgress)
	}
	return len(reasons) == 0, reasons
}

func (c *controller) updateSurplus(in decisionInput) {
	now := in.Now
	cond := false
	if s := in.Site; s != nil {
		socOK := s.BatterySoc == nil || *s.BatterySoc >= c.cfg.SurplusMinSoc
		cond = -s.GridPower >= c.cfg.SurplusMinPower && socOK
	}
	if cond {
		if c.surplusSince.IsZero() {
			c.surplusSince = now
		}
		c.surplusLastSeen = now
		if now.Sub(c.surplusSince) >= c.cfg.SurplusMinDuration {
			c.surplusActive = true
		}
		return
	}
	c.surplusSince = time.Time{}
	if c.surplusActive && now.Sub(c.surplusLastSeen) >= c.cfg.SurplusOffDelay {
		c.surplusActive = false
	}
}

func (c *controller) updateLowTemp(hp HeatPumpState) {
	if c.cfg.DhwMinTemp <= 0 {
		c.lowTempActive = false
		return
	}
	if hp.DhwTemp < c.cfg.DhwMinTemp {
		c.lowTempActive = true
	} else if c.lowTempActive && hp.DhwTemp >= c.cfg.DhwMinTemp+c.cfg.DhwMinTempHysteresis && !hp.DhwInProgress() {
		c.lowTempActive = false
	}
}
