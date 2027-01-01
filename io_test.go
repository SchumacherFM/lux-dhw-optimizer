package main

import (
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeLux is a tiny Modbus TCP server holding input and holding registers.
type fakeLux struct {
	mu       sync.Mutex
	inputs   map[uint16]uint16
	holdings map[uint16]uint16
	writes   int
}

func startFakeLux(t *testing.T) (*fakeLux, string, int) {
	t.Helper()
	f := &fakeLux{inputs: map[uint16]uint16{}, holdings: map[uint16]uint16{}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(port)
	return f, host, p
}

func (f *fakeLux) serve(c net.Conn) {
	defer c.Close()
	for {
		hdr := make([]byte, 7)
		if _, err := io.ReadFull(c, hdr); err != nil {
			return
		}
		pdu := make([]byte, binary.BigEndian.Uint16(hdr[4:])-1)
		if _, err := io.ReadFull(c, pdu); err != nil {
			return
		}
		addr, n := binary.BigEndian.Uint16(pdu[1:]), binary.BigEndian.Uint16(pdu[3:])
		f.mu.Lock()
		var resp []byte
		switch pdu[0] {
		case fcReadInputRegisters, fcReadHoldingRegisters:
			m := f.inputs
			if pdu[0] == fcReadHoldingRegisters {
				m = f.holdings
			}
			resp = []byte{pdu[0], byte(n * 2)}
			for i := range n {
				v, ok := m[addr+i]
				if !ok {
					resp = []byte{pdu[0] | 0x80, 2}
					break
				}
				resp = binary.BigEndian.AppendUint16(resp, v)
			}
		case fcWriteSingleRegister:
			f.holdings[addr] = n
			f.writes++
			resp = pdu
		}
		f.mu.Unlock()
		out := append([]byte{}, hdr[:4]...)
		out = binary.BigEndian.AppendUint16(out, uint16(len(resp)+1))
		out = append(out, hdr[6])
		out = append(out, resp...)
		if _, err := c.Write(out); err != nil {
			return
		}
	}
}

func TestHeatPumpReadWrite(t *testing.T) {
	f, host, port := startFakeLux(t)
	f.inputs[10002], f.inputs[10003], f.inputs[10004] = 1, 1, 3
	f.inputs[10120], f.inputs[10121] = uint16(0xFFFF-19), 480 // -2.0 °C (signed), 48.0
	f.inputs[10400], f.inputs[10401], f.inputs[10402] = 3, 92, 1
	f.holdings[10051] = 1

	hp := &heatPump{mb: newModbusClient(host, port, 1, time.Second)}
	v, err := hp.Version()
	if err != nil || v != "3.92.1" {
		t.Fatalf("version %q %v", v, err)
	}
	s, err := hp.Read()
	if err != nil {
		t.Fatal(err)
	}
	if !s.DhwRunning() || !s.Locked || s.DhwTemp != -2.0 || s.DhwTarget != 48 {
		t.Fatalf("state %+v", s)
	}
	if err := hp.SetLocked(false); err != nil {
		t.Fatal(err)
	}
	if f.hold(10051) != 0 {
		t.Fatal("write not applied")
	}
	if _, err := hp.mb.ReadInput(9999, 1); err == nil {
		t.Fatal("expected modbus exception")
	}
}

func TestEvccClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tariff/grid":
			io.WriteString(w, `{"rates":[
				{"start":"2027-01-01T15:45:00+01:00","end":"2027-01-01T16:00:00+01:00","value":0.10},
				{"start":"2027-01-01T16:00:00+01:00","end":"2027-01-01T16:15:00+01:00","value":0.29},
				{"start":"2027-01-02T15:45:00+01:00","end":"2027-01-02T16:00:00+01:00","value":0.31},
				{"start":"2027-01-02T16:00:00+01:00","end":"2027-01-02T16:15:00+01:00","value":0.32},
				{"start":"2027-01-05T12:00:00+01:00","end":"2027-01-05T12:15:00+01:00","value":0.33}]}`)
		case "/api/state":
			io.WriteString(w, `{"grid":{"power":-1834.5},"battery":{"soc":64,"capacity":24,"devices":[{}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	e := newEvccClient(Config{EvccURL: srv.URL, EvccTimeout: time.Second})
	// 16:05: the slot ending at 16:00 is past, the one starting 24h later is out of range.
	now := time.Date(2027, 1, 1, 16, 5, 0, 0, zurich)
	rates, err := e.GridTariff(t.Context(), now, now.Add(24*time.Hour))
	if err != nil || len(rates) != 3 || rates[0].Value != 0.29 || rates[1].Value != 0.31 || rates[2].Value != 0.32 ||
		rates[0].End.Sub(rates[0].Start) != 15*time.Minute {
		t.Fatalf("rates %+v %v", rates, err)
	}
	s, err := e.State(t.Context())
	if err != nil || s.GridPower != -1834.5 || s.BatterySoc == nil || *s.BatterySoc != 64 {
		t.Fatalf("state %+v %v", s, err)
	}
}

func TestAppTickEndToEnd(t *testing.T) {
	f, host, port := startFakeLux(t)
	f.inputs[10002], f.inputs[10003], f.inputs[10004] = 5, 1, 1
	f.inputs[10120], f.inputs[10121] = 500, 500
	f.holdings[10051] = 0

	now := time.Now().Truncate(15 * time.Minute)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tariff/grid":
			// cheap window starts in 8h
			rs := `{"rates":[`
			for i := range 96 {
				s := now.Add(time.Duration(i) * 15 * time.Minute)
				p := "0.30"
				if i >= 32 && i < 48 {
					p = "0.10"
				}
				if i > 0 {
					rs += ","
				}
				rs += `{"start":"` + s.Format(time.RFC3339) + `","end":"` + s.Add(15*time.Minute).Format(time.RFC3339) + `","value":` + p + `}`
			}
			io.WriteString(w, rs+`]}`)
		case "/api/state":
			io.WriteString(w, `{"grid":{"power":400},"battery":{"soc":50,"capacity":10}}`)
		}
	}))
	defer srv.Close()

	cfg := Config{
		EvccURL: srv.URL, EvccTimeout: time.Second, LuxHost: host, LuxPort: port, LuxUnitID: 1, LuxTimeout: time.Second,
		PollInterval: 30 * time.Second, TariffRefresh: 15 * time.Minute, WindowDuration: 4 * time.Hour,
		PlanHorizon: 24 * time.Hour, MinWindowGap: 12 * time.Hour, PreferredHour: 14, PriceTieEpsilon: 0.002,
		SurplusMinPower: 1500, SurplusMinDuration: 30 * time.Minute, SurplusOffDelay: 5 * time.Minute, SurplusMinSoc: 20,
		DhwMinTemp: 40, DhwMinTempHysteresis: 5, EvccFailsafeAfter: 15 * time.Minute,
	}
	a := newApp(cfg, discardLogger())
	a.tick(t.Context(), now)
	if f.hold(10051) != 1 {
		t.Fatal("outside cheap window DHW should be locked")
	}
	a.tick(t.Context(), now.Add(8*time.Hour+time.Minute))
	if f.hold(10051) != 0 {
		t.Fatalf("inside cheap window DHW should be automatic; status %+v", a.status)
	}
	// Window over, DHW running -> stay automatic; after it stops -> lock.
	f.setIn(10004, 3)
	a.tick(t.Context(), now.Add(12*time.Hour+time.Minute))
	if f.hold(10051) != 0 {
		t.Fatal("must not lock while DHW running")
	}
	f.setIn(10004, 1)
	a.tick(t.Context(), now.Add(12*time.Hour+2*time.Minute))
	if f.hold(10051) != 1 {
		t.Fatal("should lock after DHW finished")
	}
	a.restoreAutomatic()
	if f.hold(10051) != 0 {
		t.Fatal("shutdown must restore automatic")
	}
}

func (f *fakeLux) hold(addr uint16) uint16 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.holdings[addr]
}

func (f *fakeLux) setIn(addr, v uint16) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inputs[addr] = v
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestAppTickDryRun(t *testing.T) {
	f, host, port := startFakeLux(t)
	f.inputs[10002], f.inputs[10003], f.inputs[10004] = 5, 1, 1
	f.inputs[10120], f.inputs[10121] = 500, 500
	f.holdings[10051] = 0

	now := time.Now().Truncate(15 * time.Minute)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tariff/grid": // flat, window planned at 12:00-16:00 local
			rs := `{"rates":[`
			for i := range 96 * 2 {
				s := now.Add(time.Duration(i) * 15 * time.Minute)
				if i > 0 {
					rs += ","
				}
				rs += `{"start":"` + s.Format(time.RFC3339) + `","end":"` + s.Add(15*time.Minute).Format(time.RFC3339) + `","value":0.29}`
			}
			io.WriteString(w, rs+`]}`)
		case "/api/state":
			io.WriteString(w, `{"grid":{"power":400}}`)
		}
	}))
	defer srv.Close()

	var logs strings.Builder
	var mu sync.Mutex
	cfg := Config{
		EvccURL: srv.URL, EvccTimeout: time.Second, LuxHost: host, LuxPort: port, LuxUnitID: 1, LuxTimeout: time.Second,
		PollInterval: 30 * time.Second, TariffRefresh: 15 * time.Minute, WindowDuration: 4 * time.Hour,
		PlanHorizon: 24 * time.Hour, MinWindowGap: 12 * time.Hour, PreferredHour: 14, PriceTieEpsilon: 0.002,
		SurplusMinPower: 1500, SurplusMinDuration: 30 * time.Minute, SurplusOffDelay: 5 * time.Minute, SurplusMinSoc: 20,
		EvccFailsafeAfter: 15 * time.Minute, DryRun: true,
	}
	a := newApp(cfg, slog.New(slog.NewTextHandler(lockedWriter{&mu, &logs}, nil)))
	a.tick(t.Context(), now)
	start := a.plan.plan.Start
	for i := 1; i <= 5; i++ { // repeated ticks outside the window
		a.tick(t.Context(), now.Add(time.Duration(i)*30*time.Second))
	}
	a.tick(t.Context(), start.Add(time.Minute)) // inside window
	a.tick(t.Context(), start.Add(2*time.Minute))
	a.restoreAutomatic()

	f.mu.Lock()
	writes := f.writes
	f.mu.Unlock()
	if f.hold(10051) != 0 || writes != 0 {
		t.Fatalf("dry run must not write: value=%d writes=%d", f.hold(10051), writes)
	}
	mu.Lock()
	out := logs.String()
	mu.Unlock()
	if n := strings.Count(out, `msg="dry run: would set DHW mode" mode="off (locked)"`); n != 1 {
		t.Fatalf("want exactly one simulated lock, got %d:\n%s", n, out)
	}
	if n := strings.Count(out, `msg="dry run: would set DHW mode" mode=automatic`); n != 1 {
		t.Fatalf("want exactly one simulated unlock, got %d:\n%s", n, out)
	}
	if !strings.Contains(out, "would set DHW mode on shutdown") {
		t.Fatal("shutdown not logged")
	}
	if a.status.RealLocked == nil || *a.status.RealLocked || !a.status.DryRun {
		t.Fatalf("status %+v", a.status)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *strings.Builder
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}
