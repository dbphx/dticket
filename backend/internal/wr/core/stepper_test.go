package core

import (
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"
)

var baseStep = StepInput{Rate: 70, BrakeFactor: 1, RedeemRatio: 0.5, Backlog: 0, Active: 0, MaxActive: 21000, Issued: 1e6, Serving: 0}

func with(f func(*StepInput)) StepInput { i := baseStep; f(&i); return i }

func TestStepZeroWhenBacklogOver(t *testing.T) {
	// GO-API-124 F2: DoorSeconds (5 s) of admissions at the door, was 10 s
	require.Equal(t, 0, ComputeStep(with(func(i *StepInput) { i.Backlog = 351 })))
	require.Equal(t, 140, ComputeStep(with(func(i *StepInput) { i.Backlog = 350 })))
}

func TestStepZeroWhenActiveHigh(t *testing.T) {
	require.Equal(t, 0, ComputeStep(with(func(i *StepInput) { i.Active = 18900 })))
	require.Equal(t, 140, ComputeStep(with(func(i *StepInput) { i.Active = 18899 })))
}

func TestStepZeroWhenEffRateZero(t *testing.T) {
	require.Equal(t, 0, ComputeStep(with(func(i *StepInput) { i.BrakeFactor = 0 })))
	require.Equal(t, 0, ComputeStep(with(func(i *StepInput) { i.Rate = 0 })))
}

func TestStepNeverPastIssued(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for n := 0; n < 20000; n++ {
		issued := r.Intn(2_000_001)
		in := StepInput{
			Rate: float64(r.Intn(501)), BrakeFactor: r.Float64(), RedeemRatio: 0.2 + 0.8*r.Float64(),
			Backlog: float64(r.Intn(100001)), Active: float64(r.Intn(30001)), MaxActive: float64(1 + r.Intn(30000)),
			Issued: float64(issued), Serving: float64(r.Intn(issued + 1)),
		}
		s := ComputeStep(in)
		require.GreaterOrEqual(t, s, 0)
		require.LessOrEqual(t, in.Serving+float64(s), in.Issued)
	}
}

func TestStepCeilCase(t *testing.T) {
	require.Equal(t, 140, ComputeStep(baseStep))
	require.Equal(t, 34, ComputeStep(with(func(i *StepInput) { i.Rate = 10; i.RedeemRatio = 0.3 })))
}

func TestStepCappedByIssuedMinusServing(t *testing.T) {
	require.Equal(t, 10, ComputeStep(with(func(i *StepInput) { i.Issued = 100; i.Serving = 90 })))
	require.Equal(t, 0, ComputeStep(with(func(i *StepInput) { i.Issued = 100; i.Serving = 100 })))
}

func TestRedeemRatioDefault(t *testing.T) {
	require.Equal(t, 0.8, ComputeRedeemRatio(1, 100, 59))
	require.Equal(t, 0.8, ComputeRedeemRatio(0, 0, 600))
}

func TestRedeemRatioClamps(t *testing.T) {
	require.Equal(t, 0.2, ComputeRedeemRatio(5, 100, 100))
	require.Equal(t, 1.0, ComputeRedeemRatio(150, 100, 100))
	require.Equal(t, 0.6, ComputeRedeemRatio(60, 100, 60))
}

func TestBacklog(t *testing.T) {
	require.InDelta(t, 50, ComputeBacklog(100, 30, 0.8), 1e-9)
	require.Equal(t, 0.0, ComputeBacklog(100, 90, 0.8))
}
