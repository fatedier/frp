package util

import (
	"errors"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRandId(t *testing.T) {
	require := require.New(t)
	id, err := RandID()
	require.NoError(err)
	t.Log(id)
	require.Equal(16, len(id))
}

func TestRandIDWithLen(t *testing.T) {
	for _, size := range []int{-1, 0, 1, 8, 15, 16, 17} {
		id, err := RandIDWithLen(size)
		require.NoError(t, err)
		require.Len(t, id, max(size, 0))
		require.Regexp(t, "^[0-9a-f]*$", id)
	}
}

func BenchmarkRandIDWithLen(b *testing.B) {
	for _, size := range []int{0, 8, 15, 16} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			for b.Loop() {
				if _, err := RandIDWithLen(size); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestGetAuthKey(t *testing.T) {
	require := require.New(t)
	key := GetAuthKey("1234", 1488720000)
	require.Equal("6df41a43725f0c770fd56379e12acf8c", key)
}

func TestParseRangeNumbers(t *testing.T) {
	require := require.New(t)
	numbers, err := ParseRangeNumbers("2-5")
	require.NoError(err)
	require.Equal([]int64{2, 3, 4, 5}, numbers)

	numbers, err = ParseRangeNumbers("1")
	require.NoError(err)
	require.Equal([]int64{1}, numbers)

	numbers, err = ParseRangeNumbers("3-5,8")
	require.NoError(err)
	require.Equal([]int64{3, 4, 5, 8}, numbers)

	numbers, err = ParseRangeNumbers(" 3-5,8, 10-12 ")
	require.NoError(err)
	require.Equal([]int64{3, 4, 5, 8, 10, 11, 12}, numbers)

	_, err = ParseRangeNumbers("3-a")
	require.Error(err)
}

func TestClonePtr(t *testing.T) {
	require := require.New(t)

	var nilInt *int
	require.Nil(ClonePtr(nilInt))

	v := 42
	cloned := ClonePtr(&v)
	require.NotNil(cloned)
	require.Equal(v, *cloned)
	require.NotSame(&v, cloned)
}

func TestGenerateResponseErrorString(t *testing.T) {
	require := require.New(t)

	require.Equal("fallback", GenerateResponseErrorString("fallback", nil, true))
	require.Equal("fallback", GenerateResponseErrorString("fallback", nil, false))
	err := errors.New("boom")
	require.Equal("boom", GenerateResponseErrorString("fallback", err, true))
	require.Equal("fallback", GenerateResponseErrorString("fallback", err, false))
}
