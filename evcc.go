package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
)

// Rate is one tariff slot from GET /api/tariff/grid.
type Rate struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Value float64   `json:"value"`
}

// SiteState is the subset of GET /api/state this program uses.
type SiteState struct {
	GridPower  float64  // W, negative = export
	BatterySoc *float64 // nil if no battery is configured
}

type evccClient struct {
	base string
	http *http.Client
}

func newEvccClient(c Config) *evccClient {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if c.EvccInsecureTLS {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // opt-in via EVCC_INSECURE_TLS
	}
	return &evccClient{base: c.EvccURL, http: &http.Client{Timeout: c.EvccTimeout, Transport: tr}}
}

func (e *evccClient) get(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := e.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("GET %s: %s: %s", path, resp.Status, b)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// GridTariff returns the grid tariff slots overlapping [from, to). evcc has
// no query parameter to limit the range and returns all upcoming rates
// (often several days), so the filtering happens here.
func (e *evccClient) GridTariff(ctx context.Context, from, to time.Time) ([]Rate, error) {
	// Older evcc versions wrap responses in {"result": ...}.
	var body struct {
		Rates  []Rate `json:"rates"`
		Result *struct {
			Rates []Rate `json:"rates"`
		} `json:"result"`
	}
	if err := e.get(ctx, "/api/tariff/grid", &body); err != nil {
		return nil, err
	}
	if len(body.Rates) == 0 && body.Result != nil {
		body.Rates = body.Result.Rates
	}
	return slices.DeleteFunc(body.Rates, func(r Rate) bool {
		return !r.End.After(from) || !r.Start.Before(to)
	}), nil
}

func (e *evccClient) State(ctx context.Context) (SiteState, error) {
	var body struct {
		Grid *struct {
			Power float64 `json:"power"`
		} `json:"grid"`
		GridPower *float64 `json:"gridPower"` // evcc < 0.200
		Battery   *struct {
			Soc      *float64 `json:"soc"`
			Capacity float64  `json:"capacity"`
			Devices  []any    `json:"devices"`
		} `json:"battery"`
		BatterySoc *float64 `json:"batterySoc"` // older evcc
	}
	if err := e.get(ctx, "/api/state", &body); err != nil {
		return SiteState{}, err
	}
	var s SiteState
	switch {
	case body.Grid != nil:
		s.GridPower = body.Grid.Power
	case body.GridPower != nil:
		s.GridPower = *body.GridPower
	default:
		return s, fmt.Errorf("evcc state has no grid power")
	}
	switch {
	case body.Battery != nil && body.Battery.Soc != nil && (body.Battery.Capacity > 0 || len(body.Battery.Devices) > 0):
		s.BatterySoc = body.Battery.Soc
	case body.BatterySoc != nil:
		s.BatterySoc = body.BatterySoc
	}
	return s, nil
}
