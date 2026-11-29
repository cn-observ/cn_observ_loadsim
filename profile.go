package main

import (
	"math"
	"math/rand/v2"
	"time"
)

var hourly = [24]float64{
	0.15, 0.10, 0.08, 0.07, 0.07, 0.10, // 00-05
	0.20, 0.45, 0.75, 0.95, 1.00, 0.95, // 06-11
	0.85, 0.90, 0.95, 0.95, 0.90, 0.80, // 12-17
	0.65, 0.55, 0.50, 0.40, 0.30, 0.20, // 18-23
}

func dailyFactor(t time.Time) float64 {
	hour := float64(t.Hour()) + float64(t.Minute())/60 + float64(t.Second())/3600
	i := int(hour)
	frac := hour - float64(i)
	return hourly[i]*(1-frac) + hourly[(i+1)%24]*frac
}

func weekFactor(t time.Time) float64 {
	switch t.Weekday() {
	case time.Saturday:
		return 0.6
	case time.Sunday:
		return 0.5
	default:
		return 1
	}
}

// Ornstein-Uhlenbeck process in log space, so the rate drifts for a while
// like real traffic but is always pulled back to the daily profile.
type noise struct {
	x    float64
	last time.Time
}

const (
	noiseStddev = 0.1
	noiseTau    = 30 * time.Minute
)

func (n *noise) next(now time.Time) float64 {
	dt := now.Sub(n.last)
	n.last = now
	decay := math.Exp(-dt.Seconds() / noiseTau.Seconds())
	n.x = n.x*decay + noiseStddev*math.Sqrt(1-decay*decay)*rand.NormFloat64()
	return math.Exp(n.x)
}
