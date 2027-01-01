package main

import (
	"fmt"
)

// Luxtronik 2.1 smart home interface (SHI) registers, firmware >= 3.92.0.
// Source: python-bouni/luxtronik/definitions/{holdings,inputs}.py.
// Holdings and inputs both use an offset of 10000.
const (
	regInOperationMode = 10002 // 0 heating, 1 hot water, 2 pool, 3 evu, 4 defrost, 5 no request, ...
	regInDhwStatus     = 10004 // 0 off, 1 no demand, 2 demand, 3 active
	regInDhwTemp       = 10120 // INT16, °C/10
	regInDhwTarget     = 10121 // UINT16, °C/10
	regInVersion       = 10400 // 3 registers, e.g. 3.92.1

	// regHoldLockHotWater blocks DHW preparation: 0 = normal operation
	// (the controller's own DHW mode, normally "Automatic", applies),
	// 1 = locked. SHI holdings are volatile: a controller restart resets
	// them to 0.
	regHoldLockHotWater = 10051
)

const (
	dhwStatusRequested = 2
	dhwStatusActive    = 3
	operationModeDHW   = 1
	lockValueAutomatic = 0
	lockValueLocked    = 1
)

// HeatPumpState is one snapshot of the values the controller needs.
type HeatPumpState struct {
	OperationMode uint16  `json:"operationMode"`
	DhwStatus     uint16  `json:"dhwStatus"`
	DhwTemp       float64 `json:"dhwTemp"`
	DhwTarget     float64 `json:"dhwTarget"`
	Locked        bool    `json:"locked"`
}

// DhwRunning reports whether the compressor is currently heating water.
func (s HeatPumpState) DhwRunning() bool {
	return s.DhwStatus == dhwStatusActive || s.OperationMode == operationModeDHW
}

// DhwInProgress reports whether a DHW charge is running or still pending:
// status "requested" (2) covers interruptions of a charge (defrost, EVU block,
// compressor minimum off-time, heating served first). DHW is only switched
// off once the controller reports "no demand" (1) or "off" (0).
func (s HeatPumpState) DhwInProgress() bool {
	return s.DhwRunning() || s.DhwStatus == dhwStatusRequested
}

type heatPump struct {
	mb *modbusClient
}

func (h *heatPump) Version() (string, error) {
	v, err := h.mb.ReadInput(regInVersion, 3)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]), nil
}

func (h *heatPump) Read() (HeatPumpState, error) {
	var s HeatPumpState
	st, err := h.mb.ReadInput(regInOperationMode, 3) // 10002..10004
	if err != nil {
		return s, err
	}
	s.OperationMode, s.DhwStatus = st[0], st[2]

	t, err := h.mb.ReadInput(regInDhwTemp, 2) // 10120..10121
	if err != nil {
		return s, err
	}
	s.DhwTemp = float64(int16(t[0])) / 10
	s.DhwTarget = float64(t[1]) / 10

	l, err := h.mb.ReadHolding(regHoldLockHotWater, 1)
	if err != nil {
		return s, err
	}
	s.Locked = l[0] != lockValueAutomatic
	return s, nil
}

func (h *heatPump) SetLocked(locked bool) error {
	v := uint16(lockValueAutomatic)
	if locked {
		v = lockValueLocked
	}
	return h.mb.WriteHolding(regHoldLockHotWater, v)
}
