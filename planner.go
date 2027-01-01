package main

import (
	"math"
	"slices"
	"time"
)

// Window is a planned cheap DHW period.
type Window struct {
	Start    time.Time `json:"start"`
	End      time.Time `json:"end"`
	AvgPrice float64   `json:"avgPrice"`
}

func (w Window) Contains(t time.Time) bool { return !t.Before(w.Start) && t.Before(w.End) }

// findCheapestWindow returns the window of length dur with the lowest
// time-weighted average price. Candidate windows start at a slot boundary,
// begin in or after the slot containing earliest, and end no later than
// latestEnd. Windows with gaps in the tariff data are skipped.
//
// Prices within eps of the minimum count as equal. Among those, the window
// whose midpoint is closest to preferredHour (local time of loc) wins:
// with flat or near-flat tariffs this puts DHW heating at the warmest time
// of day, where the heat pump's COP is best.
func findCheapestWindow(rates []Rate, earliest, latestEnd time.Time, dur time.Duration,
	preferredHour, eps float64, loc *time.Location,
) (Window, bool) {
	rs := make([]Rate, 0, len(rates))
	for _, r := range rates {
		if r.End.After(r.Start) {
			rs = append(rs, r)
		}
	}
	slices.SortFunc(rs, func(a, b Rate) int { return a.Start.Compare(b.Start) })

	var cands []Window
	for i := range rs {
		if !rs[i].End.After(earliest) {
			continue
		}
		start := rs[i].Start
		end := start.Add(dur)
		if end.After(latestEnd) {
			break
		}
		if avg, ok := averagePrice(rs[i:], start, end); ok {
			cands = append(cands, Window{Start: start, End: end, AvgPrice: avg})
		}
	}
	if len(cands) == 0 {
		return Window{}, false
	}

	minPrice := math.Inf(1)
	for _, c := range cands {
		minPrice = min(minPrice, c.AvgPrice)
	}
	best, bestDist := Window{}, math.Inf(1)
	for _, c := range cands {
		if c.AvgPrice > minPrice+eps {
			continue
		}
		mid := c.Start.Add(dur / 2).In(loc)
		h := float64(mid.Hour()) + float64(mid.Minute())/60
		d := math.Abs(h - preferredHour)
		d = min(d, 24-d)
		if d < bestDist-1e-9 { // strict: earliest wins on equal distance
			best, bestDist = c, d
		}
	}
	return best, true
}

// averagePrice computes the time-weighted mean over [start,end) from sorted
// rates beginning at start. It fails if the rates do not cover the range
// without gaps.
func averagePrice(rs []Rate, start, end time.Time) (float64, bool) {
	cursor := start
	var sum float64
	for _, r := range rs {
		if !cursor.Before(end) {
			break
		}
		if r.Start.After(cursor) {
			return 0, false // gap
		}
		if !r.End.After(cursor) {
			continue // overlapping/duplicate slot already covered
		}
		segEnd := r.End
		if segEnd.After(end) {
			segEnd = end
		}
		sum += r.Value * segEnd.Sub(cursor).Seconds()
		cursor = segEnd
	}
	if cursor.Before(end) {
		return 0, false
	}
	return sum / end.Sub(start).Seconds(), true
}

// planner keeps one cheap window. Until the window starts it is re-planned
// whenever new tariffs arrive (evcc publishes next-day prices in the
// afternoon). Once started it is fixed until it ends. The next window may
// not start earlier than MinWindowGap after the previous one ended, which
// gives about one DHW charge per day.
type planner struct {
	dur, horizon, gap time.Duration
	preferredHour     float64
	eps               float64
	loc               *time.Location

	plan    *Window
	lastEnd time.Time
}

func newPlanner(c Config, loc *time.Location) *planner {
	return &planner{
		dur: c.WindowDuration, horizon: c.PlanHorizon, gap: c.MinWindowGap,
		preferredHour: c.PreferredHour, eps: c.PriceTieEpsilon, loc: loc,
	}
}

// Update advances the plan. It returns true if the plan changed.
func (p *planner) Update(now time.Time, rates []Rate) bool {
	if p.plan != nil && !now.Before(p.plan.End) {
		p.lastEnd = p.plan.End
		p.plan = nil
	}
	if p.plan != nil && !now.Before(p.plan.Start) {
		return false // running window is committed
	}
	if len(rates) == 0 {
		return false // keep whatever we had
	}

	earliest := now
	if next := p.lastEnd.Add(p.gap); !p.lastEnd.IsZero() && next.After(earliest) {
		earliest = next
	}
	w, ok := findCheapestWindow(rates, earliest, earliest.Add(p.horizon), p.dur, p.preferredHour, p.eps, p.loc)
	if !ok {
		return false
	}
	if p.plan != nil && p.plan.Start.Equal(w.Start) && p.plan.AvgPrice == w.AvgPrice {
		return false
	}
	p.plan = &w
	return true
}

func (p *planner) Active(now time.Time) bool { return p.plan != nil && p.plan.Contains(now) }
