package main

import (
	"testing"
	"time"
)

var zurich, _ = time.LoadLocation("Europe/Zurich")

// mkRates builds 15-min slots starting at start with the given prices.
func mkRates(start time.Time, prices ...float64) []Rate {
	rs := make([]Rate, len(prices))
	for i, p := range prices {
		s := start.Add(time.Duration(i) * 15 * time.Minute)
		rs[i] = Rate{Start: s, End: s.Add(15 * time.Minute), Value: p}
	}
	return rs
}

func flat(n int, p float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = p
	}
	return out
}

func TestFindCheapestWindowPicksLowestAverage(t *testing.T) {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, zurich)
	prices := flat(96, 0.30)
	for i := 40; i < 56; i++ { // 10:00-14:00 cheap
		prices[i] = 0.10
	}
	prices[20] = 0.0 // single very cheap slot must not win on its own
	w, ok := findCheapestWindow(mkRates(start, prices...), start, start.Add(24*time.Hour), 4*time.Hour, 3, 0.0001, zurich)
	if !ok {
		t.Fatal("no window")
	}
	if want := start.Add(10 * time.Hour); !w.Start.Equal(want) || !w.End.Equal(want.Add(4*time.Hour)) {
		t.Fatalf("window %v-%v, want start %v", w.Start, w.End, want)
	}
	if w.AvgPrice < 0.0999 || w.AvgPrice > 0.1001 {
		t.Fatalf("avg %v", w.AvgPrice)
	}
}

func TestFindCheapestWindowFlatPrefersHour(t *testing.T) {
	start := time.Date(2027, 1, 1, 17, 0, 0, 0, zurich)
	w, ok := findCheapestWindow(mkRates(start, flat(96, 0.29)...), start, start.Add(24*time.Hour), 4*time.Hour, 14, 0.002, zurich)
	if !ok {
		t.Fatal("no window")
	}
	// Midpoint 14:00 -> 12:00-16:00 next day.
	if want := time.Date(2027, 1, 2, 12, 0, 0, 0, zurich); !w.Start.Equal(want) {
		t.Fatalf("start %v want %v", w.Start, want)
	}
}

func TestFindCheapestWindowRespectsGapsAndBounds(t *testing.T) {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, zurich)
	rs := mkRates(start, flat(16, 0.1)...)
	rs = append(rs[:5], rs[6:]...) // hole at 01:15
	if _, ok := findCheapestWindow(rs, start, start.Add(24*time.Hour), 4*time.Hour, 14, 0, zurich); ok {
		t.Fatal("window across a gap must be rejected")
	}
	if _, ok := findCheapestWindow(mkRates(start, flat(15, 0.1)...), start, start.Add(24*time.Hour), 4*time.Hour, 14, 0, zurich); ok {
		t.Fatal("3h45 of data cannot hold a 4h window")
	}
}

func TestFindCheapestWindowIncludesCurrentSlot(t *testing.T) {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, zurich)
	prices := flat(48, 0.3)
	for i := range 16 {
		prices[i] = 0.1
	}
	now := start.Add(7 * time.Minute)
	w, ok := findCheapestWindow(mkRates(start, prices...), now, now.Add(12*time.Hour), 4*time.Hour, 14, 0, zurich)
	if !ok || !w.Start.Equal(start) || !w.Contains(now) {
		t.Fatalf("got %+v ok=%v", w, ok)
	}
}

func TestPlannerCommitsAndRespectsGap(t *testing.T) {
	cfg := Config{WindowDuration: 4 * time.Hour, PlanHorizon: 24 * time.Hour, MinWindowGap: 12 * time.Hour, PreferredHour: 14, PriceTieEpsilon: 0.002}
	p := newPlanner(cfg, zurich)
	day := time.Date(2027, 1, 1, 0, 0, 0, 0, zurich)
	prices := flat(96*3, 0.30)
	for i := 8; i < 24; i++ { // day 1 02:00-06:00 cheap
		prices[i] = 0.1
	}
	rates := mkRates(day, prices...)

	if !p.Update(day, rates) || !p.plan.Start.Equal(day.Add(2*time.Hour)) {
		t.Fatalf("first plan %+v", p.plan)
	}
	inWin := day.Add(3 * time.Hour)
	if !p.Active(inWin) {
		t.Fatal("should be active")
	}
	// Cheaper prices appear elsewhere while running: plan stays.
	cheaper := append([]Rate(nil), rates...)
	for i := 40; i < 56; i++ {
		cheaper[i].Value = 0.01
	}
	if p.Update(inWin, cheaper) || !p.plan.Start.Equal(day.Add(2*time.Hour)) {
		t.Fatal("running window must not move")
	}
	// After end: next window no earlier than 06:00+12h = 18:00, flat -> 12:00-16:00 next day.
	after := day.Add(6 * time.Hour)
	p.Update(after, rates)
	if p.Active(after) || p.plan == nil || p.plan.Start.Before(day.Add(18*time.Hour)) {
		t.Fatalf("next plan %+v", p.plan)
	}
	if want := day.Add(36 * time.Hour); !p.plan.Start.Equal(want) {
		t.Fatalf("next plan start %v want %v", p.plan.Start, want)
	}
}
