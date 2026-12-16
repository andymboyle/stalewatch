package leak

import (
	"math"
	"testing"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// TestLeastSquaresHandComputed checks the fit against values worked out by hand:
//
//	x = 1 2 3 4, y = 2 4 5 4
//	mean x 2.5, mean y 3.75
//	Sxx = 2.25+0.25+0.25+2.25 = 5
//	Sxy = (-1.5)(-1.75)+(-0.5)(0.25)+(0.5)(1.25)+(1.5)(0.25) = 2.625-0.125+0.625+0.375 = 3.5
//	Syy = 3.0625+0.0625+1.5625+0.0625 = 4.75
//	slope = 3.5/5 = 0.7, intercept = 3.75-0.7*2.5 = 2.0, R² = 3.5²/(5*4.75) = 12.25/23.75
func TestLeastSquaresHandComputed(t *testing.T) {
	f := LeastSquares([]float64{1, 2, 3, 4}, []float64{2, 4, 5, 4})
	if !f.OK || f.N != 4 || !near(f.Slope, 0.7) || !near(f.Intercept, 2.0) || !near(f.R2, 12.25/23.75) {
		t.Fatalf("got %+v", f)
	}
}

func TestLeastSquaresPerfectAndFlat(t *testing.T) {
	// y = 3x + 1 exactly.
	f := LeastSquares([]float64{0, 1, 2, 5}, []float64{1, 4, 7, 16})
	if !f.OK || !near(f.Slope, 3) || !near(f.Intercept, 1) || !near(f.R2, 1) {
		t.Fatalf("perfect line: %+v", f)
	}
	// Constant y: slope 0, R² defined as 0.
	f = LeastSquares([]float64{1, 2, 3}, []float64{5, 5, 5})
	if !f.OK || !near(f.Slope, 0) || !near(f.Intercept, 5) || f.R2 != 0 {
		t.Fatalf("flat y: %+v", f)
	}
	// Negative relationship: y = 10 - 2x.
	f = LeastSquares([]float64{1, 2, 3}, []float64{8, 6, 4})
	if !f.OK || !near(f.Slope, -2) || !near(f.Intercept, 10) || !near(f.R2, 1) {
		t.Fatalf("negative: %+v", f)
	}
}

func TestLeastSquaresUndefined(t *testing.T) {
	if f := LeastSquares([]float64{1}, []float64{2}); f.OK || f.N != 1 {
		t.Fatalf("one point: %+v", f)
	}
	if f := LeastSquares([]float64{2, 2, 2}, []float64{1, 2, 3}); f.OK {
		t.Fatalf("identical x: %+v", f)
	}
	if f := LeastSquares([]float64{1, 2}, []float64{1}); f.OK {
		t.Fatalf("length mismatch: %+v", f)
	}
}

// TestMeanStdDev uses the textbook set 2 4 4 4 5 5 7 9: mean 5, squared
// deviations 9+1+1+1+0+0+4+16 = 32, population variance 32/8 = 4, so 2.
func TestMeanStdDev(t *testing.T) {
	v := []float64{2, 4, 4, 4, 5, 5, 7, 9}
	if !near(Mean(v), 5) || !near(StdDev(v), 2) {
		t.Fatalf("mean %v sd %v", Mean(v), StdDev(v))
	}
	if Mean(nil) != 0 || StdDev(nil) != 0 {
		t.Fatal("empty slice must give 0")
	}
}
