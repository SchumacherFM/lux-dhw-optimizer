// Command lux-dhw-optimizer shifts domestic hot water (DHW) preparation of a
// Luxtronik 2.1 heat pump into the cheapest window of a dynamic grid tariff
// provided by evcc, and into periods of solar surplus.
//
// It controls DHW through the smart home interface (Modbus TCP) holding
// register lock_hot_water: unlocked = the controller's normal "Automatic" DHW
// mode, locked = DHW off. On SIGTERM/SIGINT it unlocks before exiting.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // TZ works in scratch/distroless images
)

func main() {
	dryRun := flag.Bool("dry-run", false, "read everything, only log what would be written (same as DRY_RUN=true)")
	flag.Parse()
	if flag.Arg(0) == "healthcheck" {
		os.Exit(healthcheck())
	}
	cfg, err := loadConfig()
	cfg.DryRun = cfg.DryRun || *dryRun
	level := slog.LevelInfo
	if cfg.Debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	if err != nil {
		log.Error("invalid configuration", "err", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	app := newApp(cfg, log)
	app.serveStatus()
	if cfg.DryRun {
		log.Warn("DRY RUN: nothing is written to the heat pump, DHW mode changes are only logged")
	}

	if v, err := app.hp.Version(); err != nil {
		log.Warn("cannot read heat pump firmware version", "err", err)
	} else {
		log.Info("heat pump connected", "firmware", v, "note", "lock_hot_water needs firmware >= 3.92.0")
	}
	log.Info("started", "evcc", cfg.EvccURL, "lux", app.hp.mb.addr, "window", cfg.WindowDuration.String(),
		"surplusW", cfg.SurplusMinPower, "surplusFor", cfg.SurplusMinDuration.String(), "minSoc", cfg.SurplusMinSoc,
		"dhwMinTemp", cfg.DhwMinTemp, "dryRun", cfg.DryRun)

	app.run(ctx)
	app.restoreAutomatic()
}

type app struct {
	cfg  Config
	log  *slog.Logger
	evcc *evccClient
	hp   *heatPump
	plan *planner
	ctrl *controller

	rates         []Rate
	tariffOK      time.Time
	tariffAttempt time.Time
	tariffErr     error
	stateOK       time.Time
	lastReasons   string
	// simLocked is the DHW lock state as it would be without DRY_RUN.
	// It is seeded from the heat pump on the first read.
	simLocked *bool

	mu     sync.Mutex
	status statusDoc
}

type statusDoc struct {
	Time        time.Time      `json:"time,omitzero"`
	Plan        *Window        `json:"plan,omitempty"`
	WindowOn    bool           `json:"windowActive"`
	HeatPump    *HeatPumpState `json:"heatPump,omitempty"`
	HeatPumpErr string         `json:"heatPumpError,omitempty"`
	GridPower   *float64       `json:"gridPower,omitempty"`
	BatterySoc  *float64       `json:"batterySoc,omitempty"`
	EvccErr     string         `json:"evccError,omitempty"`
	WantLocked  bool           `json:"wantLocked"`
	Reasons     []string       `json:"reasons"`
	SurplusFrom *time.Time     `json:"surplusSince,omitempty"`
	LastHPOK    time.Time      `json:"lastHeatPumpOK,omitzero"`
	DryRun      bool           `json:"dryRun"`
	// RealLocked is the heat pump's actual lock state in dry-run mode, where
	// heatPump.locked shows the simulated one.
	RealLocked *bool `json:"realLocked,omitempty"`
}

func newApp(cfg Config, log *slog.Logger) *app {
	now := time.Now()
	return &app{
		cfg:  cfg,
		log:  log,
		evcc: newEvccClient(cfg),
		hp:   &heatPump{mb: newModbusClient(cfg.LuxHost, cfg.LuxPort, cfg.LuxUnitID, cfg.LuxTimeout)},
		plan: newPlanner(cfg, time.Local),
		ctrl: &controller{cfg: cfg},
		// Grace period: the failsafe only triggers after EVCC_FAILSAFE_AFTER
		// of evcc being unreachable, also right after start.
		tariffOK: now,
		stateOK:  now,
	}
}

func (a *app) run(ctx context.Context) {
	t := time.NewTicker(a.cfg.PollInterval)
	defer t.Stop()
	for {
		a.tick(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *app) tick(ctx context.Context, now time.Time) {
	st := statusDoc{Time: now, DryRun: a.cfg.DryRun}
	var evccErrs []string

	// Tariffs: refresh periodically, retry every minute after a failure.
	if now.Sub(a.tariffAttempt) >= a.cfg.TariffRefresh ||
		(a.tariffErr != nil && now.Sub(a.tariffAttempt) >= time.Minute) {
		a.tariffAttempt = now
		rates, err := a.evcc.GridTariff(ctx, now, now.Add(a.cfg.PlanHorizon))
		a.tariffErr = err
		switch {
		case err != nil:
			a.log.Warn("fetching grid tariff failed", "err", err)
		case len(rates) == 0:
			a.tariffErr = errors.New("empty tariff")
			a.log.Warn("evcc returned no grid tariff rates")
		default:
			a.rates, a.tariffOK = rates, now
			a.log.Debug("tariff updated", "slots", len(rates), "from", logTime(rates[0].Start), "to", logTime(rates[len(rates)-1].End))
		}
	}
	if a.tariffErr != nil {
		evccErrs = append(evccErrs, "tariff: "+a.tariffErr.Error())
	}

	if a.plan.Update(now, a.rates) {
		p := a.plan.plan
		a.log.Info("planned cheapest DHW window", "start", logTime(p.Start), "end", logTime(p.End),
			"avgPrice", p.AvgPrice)
	}
	st.Plan = a.plan.plan
	st.WindowOn = a.plan.Active(now)

	var site *SiteState
	if s, err := a.evcc.State(ctx); err != nil {
		a.log.Warn("fetching evcc state failed", "err", err)
		evccErrs = append(evccErrs, "state: "+err.Error())
	} else {
		site, a.stateOK = &s, now
		st.GridPower, st.BatterySoc = &s.GridPower, s.BatterySoc
	}
	st.EvccErr = strings.Join(evccErrs, "; ")
	if ctx.Err() != nil {
		return // shutting down; restoreAutomatic takes over
	}

	hp, err := a.hp.Read()
	if err != nil {
		// Without the heat pump's state we cannot decide safely, and we
		// could not write either. Try again next tick.
		a.log.Warn("reading heat pump failed", "err", err)
		st.HeatPumpErr = err.Error()
		a.publish(st, false)
		return
	}
	if a.cfg.DryRun {
		actual := hp.Locked
		st.RealLocked = &actual
		if a.simLocked == nil {
			seed := actual
			a.simLocked = &seed
		}
		hp.Locked = *a.simLocked
	}
	st.HeatPump = &hp

	lock, reasons := a.ctrl.Decide(decisionInput{
		Now: now, HP: hp, Site: site, WindowActive: st.WindowOn,
		TariffOK: a.tariffOK, StateOK: a.stateOK,
	})
	st.WantLocked, st.Reasons = lock, reasons
	if !a.ctrl.surplusSince.IsZero() {
		s := a.ctrl.surplusSince
		st.SurplusFrom = &s
	}

	if r := strings.Join(reasons, ","); r != a.lastReasons {
		a.log.Info("decision changed", "lockDHW", lock, "reasons", r, "dhwTemp", hp.DhwTemp, "dhwStatus", hp.DhwStatus, "dhwInProgress", hp.DhwInProgress())
		a.lastReasons = r
	}

	// Comparing against the read-back value also re-asserts the lock if the
	// controller dropped it (restart, SHI timeout).
	if lock != hp.Locked {
		if a.cfg.DryRun {
			a.log.Info("dry run: would set DHW mode", "mode", modeName(lock), "lock_hot_water", lockValue(lock),
				"reasons", strings.Join(reasons, ","))
			*a.simLocked = lock
		} else if err := a.hp.SetLocked(lock); err != nil {
			a.log.Error("writing lock_hot_water failed", "locked", lock, "err", err)
		} else {
			a.log.Info("DHW mode set", "mode", modeName(lock), "reasons", strings.Join(reasons, ","))
		}
	}
	a.publish(st, true)
}

// logTime formats all timestamps in log attributes the same way: local
// time (TZ) as "2006-01-02 15:04:05".
func logTime(t time.Time) string {
	return t.In(time.Local).Format(time.DateTime)
}

func lockValue(locked bool) int {
	if locked {
		return lockValueLocked
	}
	return lockValueAutomatic
}

func modeName(locked bool) string {
	if locked {
		return "off (locked)"
	}
	return "automatic"
}

// restoreAutomatic unlocks DHW on shutdown. podman stop waits 10s before
// SIGKILL, so the retries stay well below that.
func (a *app) restoreAutomatic() {
	if a.cfg.DryRun {
		a.log.Info("dry run: would set DHW mode on shutdown", "mode", modeName(false), "lock_hot_water", lockValueAutomatic)
		return
	}
	deadline := time.Now().Add(7 * time.Second)
	for attempt := 1; ; attempt++ {
		err := a.hp.SetLocked(false)
		if err == nil {
			a.log.Info("shutdown: DHW mode restored to automatic")
			return
		}
		a.log.Error("shutdown: restoring DHW automatic failed", "attempt", attempt, "err", err)
		if time.Now().Add(time.Second).After(deadline) {
			return
		}
		time.Sleep(time.Second)
	}
}

func (a *app) publish(st statusDoc, hpOK bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st.LastHPOK = a.status.LastHPOK
	if hpOK {
		st.LastHPOK = st.Time
	}
	a.status = st
}

func (a *app) serveStatus() {
	if a.cfg.StatusAddr == "" {
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		a.mu.Lock()
		st := a.status
		a.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(st)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		a.mu.Lock()
		last := a.status.LastHPOK
		a.mu.Unlock()
		if time.Since(last) > 3*a.cfg.PollInterval+a.cfg.LuxTimeout*3 {
			http.Error(w, "heat pump not reachable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	srv := &http.Server{Addr: a.cfg.StatusAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			a.log.Error("status server failed", "err", err)
		}
	}()
}

// healthcheck is used as container HEALTHCHECK (distroless has no curl).
func healthcheck() int {
	addr := os.Getenv("STATUS_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	c := http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + addr + "/healthz")
	if err != nil {
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
