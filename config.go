package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime settings. Every field is set from an environment
// variable, see loadConfig and README.md.
type Config struct {
	EvccURL         string
	EvccInsecureTLS bool
	EvccTimeout     time.Duration

	LuxHost    string
	LuxPort    int
	LuxUnitID  byte
	LuxTimeout time.Duration

	PollInterval    time.Duration
	TariffRefresh   time.Duration
	WindowDuration  time.Duration
	PlanHorizon     time.Duration
	MinWindowGap    time.Duration
	PreferredHour   float64
	PriceTieEpsilon float64

	SurplusMinPower    float64
	SurplusMinDuration time.Duration
	SurplusOffDelay    time.Duration
	SurplusMinSoc      float64

	DhwMinTemp           float64
	DhwMinTempHysteresis float64

	EvccFailsafeAfter time.Duration

	StatusAddr string
	DryRun     bool
	Debug      bool
}

func loadConfig() (Config, error) {
	var errs []error
	e := envReader{errs: &errs}

	c := Config{
		EvccURL:         strings.TrimRight(e.str("EVCC_URL", "http://evcc:7070"), "/"),
		EvccInsecureTLS: e.bool("EVCC_INSECURE_TLS", false),
		EvccTimeout:     e.dur("EVCC_TIMEOUT", 10*time.Second),

		LuxHost:    e.str("LUX_HOST", ""),
		LuxPort:    e.int("LUX_PORT", 502),
		LuxUnitID:  byte(e.int("LUX_UNIT_ID", 1)),
		LuxTimeout: e.dur("LUX_TIMEOUT", 5*time.Second),

		PollInterval:    e.dur("POLL_INTERVAL", 30*time.Second),
		TariffRefresh:   e.dur("TARIFF_REFRESH", 15*time.Minute),
		WindowDuration:  e.dur("WINDOW_DURATION", 4*time.Hour),
		PlanHorizon:     e.dur("PLAN_HORIZON", 24*time.Hour),
		MinWindowGap:    e.dur("MIN_WINDOW_GAP", 12*time.Hour),
		PreferredHour:   e.float("PREFERRED_HOUR", 14),
		PriceTieEpsilon: e.float("PRICE_TIE_EPSILON", 0.002),

		SurplusMinPower:    e.float("SURPLUS_MIN_POWER", 1500),
		SurplusMinDuration: e.dur("SURPLUS_MIN_DURATION", 30*time.Minute),
		SurplusOffDelay:    e.dur("SURPLUS_OFF_DELAY", 5*time.Minute),
		SurplusMinSoc:      e.float("SURPLUS_MIN_SOC", 20),

		DhwMinTemp:           e.float("DHW_MIN_TEMP", 35),
		DhwMinTempHysteresis: e.float("DHW_MIN_TEMP_HYSTERESIS", 5),

		EvccFailsafeAfter: e.dur("EVCC_FAILSAFE_AFTER", 15*time.Minute),

		StatusAddr: e.str("STATUS_ADDR", ":8080"),
		DryRun:     e.bool("DRY_RUN", true),
		Debug:      e.bool("DEBUG", false),
	}

	if c.LuxHost == "" {
		errs = append(errs, errors.New("LUX_HOST is required"))
	}
	if c.WindowDuration <= 0 || c.WindowDuration > c.PlanHorizon {
		errs = append(errs, errors.New("WINDOW_DURATION must be > 0 and <= PLAN_HORIZON"))
	}
	if c.PollInterval < time.Second {
		errs = append(errs, errors.New("POLL_INTERVAL must be >= 1s"))
	}
	if c.PreferredHour < 0 || c.PreferredHour >= 24 {
		errs = append(errs, errors.New("PREFERRED_HOUR must be in [0,24)"))
	}
	return c, errors.Join(errs...)
}

type envReader struct{ errs *[]error }

func (e envReader) raw(key string) (string, bool) {
	v, ok := os.LookupEnv(key)
	v = strings.TrimSpace(v)
	return v, ok && v != ""
}

func (e envReader) fail(key, v string, err error) {
	*e.errs = append(*e.errs, fmt.Errorf("%s=%q: %w", key, v, err))
}

func (e envReader) str(key, def string) string {
	if v, ok := e.raw(key); ok {
		return v
	}
	return def
}

func (e envReader) bool(key string, def bool) bool {
	v, ok := e.raw(key)
	if !ok {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		e.fail(key, v, err)
		return def
	}
	return b
}

func (e envReader) int(key string, def int) int {
	v, ok := e.raw(key)
	if !ok {
		return def
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		e.fail(key, v, err)
		return def
	}
	return i
}

func (e envReader) float(key string, def float64) float64 {
	v, ok := e.raw(key)
	if !ok {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		e.fail(key, v, err)
		return def
	}
	return f
}

func (e envReader) dur(key string, def time.Duration) time.Duration {
	v, ok := e.raw(key)
	if !ok {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		e.fail(key, v, err)
		return def
	}
	return d
}
