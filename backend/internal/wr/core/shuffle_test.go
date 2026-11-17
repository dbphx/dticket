package core

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"
	"testing/quick"

	"github.com/stretchr/testify/require"
)

func seedOf(n byte) []byte { return bytes.Repeat([]byte{n}, 32) }

func TestShuffleSameSeedSamePermutation(t *testing.T) {
	items := make([]int, 50)
	for i := range items {
		items[i] = i
	}
	a, err := SeededShuffle(items, seedOf(1))
	require.NoError(t, err)
	b, _ := SeededShuffle(items, seedOf(1))
	c, _ := SeededShuffle(items, seedOf(2))
	require.Equal(t, a, b)
	require.NotEqual(t, a, c)
}

func TestShuffleIsPermutationAndDoesNotMutate(t *testing.T) {
	f := func(arr []int, s uint8) bool {
		orig := slices.Clone(arr)
		out, err := SeededShuffle(arr, seedOf(s))
		if err != nil || !slices.Equal(arr, orig) {
			return false
		}
		a, b := slices.Clone(out), slices.Clone(arr)
		slices.Sort(a)
		slices.Sort(b)
		return slices.Equal(a, b)
	}
	require.NoError(t, quick.Check(f, nil))
}

func TestShuffleRejectsBadSeed(t *testing.T) {
	_, err := SeededShuffle([]int{1, 2}, make([]byte, 8))
	require.Error(t, err)
}

func TestShuffleChiSquareUniform(t *testing.T) {
	const runs = 20000
	counts := map[[5]int]int{}
	for i := 0; i < runs; i++ {
		s := make([]byte, 32)
		binary.BigEndian.PutUint32(s, uint32(i))
		out, err := SeededShuffle([]int{0, 1, 2, 3, 4}, s)
		require.NoError(t, err)
		counts[[5]int(out)]++
	}
	require.Len(t, counts, 120)
	expected := float64(runs) / 120
	chi := 0.0
	for _, c := range counts {
		d := float64(c) - expected
		chi += d * d / expected
	}
	require.Less(t, chi, 157.8)
}
