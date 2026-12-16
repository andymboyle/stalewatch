// stats.go is the plain statistics behind `stalewatch leak`: mean, population
// standard deviation and a simple least-squares line with its R². No library,
// no weighting, no outlier handling: every number can be checked by hand
// (stats_test.go does exactly that).
package leak

import "math"

// Fit is an ordinary least-squares line y = Intercept + Slope*x over N points.
// R2 is the share of y's variance the line explains (0..1; for one predictor
// with an intercept it equals the squared correlation). OK is false when the
// line is undefined: fewer than two points, or every x identical.
type Fit struct {
	N         int     `json:"n"`
	Slope     float64 `json:"slope"`
	Intercept float64 `json:"intercept"`
	R2        float64 `json:"r2"`
	OK        bool    `json:"ok"`
}

// Mean returns the arithmetic mean, 0 for an empty slice.
func Mean(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	var sum float64
	for _, x := range v {
		sum += x
	}
	return sum / float64(len(v))
}

// StdDev returns the population standard deviation (divide by n), 0 for an
// empty slice. It measures how much the predictor varies between intervals:
// a slope fitted to a predictor that barely varies says nothing.
func StdDev(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	m := Mean(v)
	var ss float64
	for _, x := range v {
		ss += (x - m) * (x - m)
	}
	return math.Sqrt(ss / float64(len(v)))
}

// LeastSquares fits y = a + b*x:
//
//	b  = Sxy / Sxx
//	a  = mean(y) - b*mean(x)
//	R² = Sxy² / (Sxx * Syy)   (0 when every y is identical)
//
// where Sxx, Sxy, Syy are the sums of products of deviations from the means.
func LeastSquares(x, y []float64) Fit {
	n := len(x)
	if n < 2 || n != len(y) {
		return Fit{N: n}
	}
	mx, my := Mean(x), Mean(y)
	var sxx, sxy, syy float64
	for i := range x {
		dx, dy := x[i]-mx, y[i]-my
		sxx += dx * dx
		sxy += dx * dy
		syy += dy * dy
	}
	if sxx == 0 {
		return Fit{N: n}
	}
	slope := sxy / sxx
	r2 := 0.0
	if syy > 0 {
		r2 = sxy * sxy / (sxx * syy)
	}
	return Fit{N: n, Slope: slope, Intercept: my - slope*mx, R2: r2, OK: true}
}
