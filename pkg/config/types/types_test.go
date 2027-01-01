// Copyright 2019 fatedier, fatedier@gmail.com
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package types

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

type Wrap struct {
	B   BandwidthQuantity `json:"b"`
	Int int               `json:"int"`
}

func TestBandwidthQuantity(t *testing.T) {
	require := require.New(t)

	var w Wrap
	err := json.Unmarshal([]byte(`{"b":"1KB","int":5}`), &w)
	require.NoError(err)
	require.EqualValues(1*KB, w.B.Bytes())

	buf, err := json.Marshal(&w)
	require.NoError(err)
	require.Equal(`{"b":"1KB","int":5}`, string(buf))
}

func TestBandwidthQuantityJSONRoundTripByValue(t *testing.T) {
	limit, err := NewBandwidthQuantity("1.5MB")
	require.NoError(t, err)
	config := Wrap{B: limit, Int: 5}

	data, err := json.Marshal(config)
	require.NoError(t, err)
	require.JSONEq(t, `{"b":"1.5MB","int":5}`, string(data))

	var decoded Wrap
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Equal(t, config, decoded)
}

func TestBandwidthQuantity_MB(t *testing.T) {
	require := require.New(t)

	var w Wrap
	err := json.Unmarshal([]byte(`{"b":"2MB","int":1}`), &w)
	require.NoError(err)
	require.EqualValues(2*MB, w.B.Bytes())

	buf, err := json.Marshal(&w)
	require.NoError(err)
	require.Equal(`{"b":"2MB","int":1}`, string(buf))
}

func TestBandwidthQuantity_InvalidUnit(t *testing.T) {
	var w Wrap
	err := json.Unmarshal([]byte(`{"b":"1GB","int":1}`), &w)
	require.Error(t, err)
}

func TestBandwidthQuantity_InvalidNumber(t *testing.T) {
	var w Wrap
	err := json.Unmarshal([]byte(`{"b":"abcKB","int":1}`), &w)
	require.Error(t, err)
}

func TestBandwidthQuantityByteRange(t *testing.T) {
	for _, input := range []string{"NaNKB", "+InfMB", "-InfKB", "1e308KB", "8796093022208MB", "-8796093022209MB"} {
		t.Run(input, func(t *testing.T) {
			q, err := NewBandwidthQuantity("1.5KB")
			require.NoError(t, err)
			require.Error(t, q.UnmarshalString(input))
			require.Equal(t, "1.5KB", q.String())
			require.EqualValues(t, 1536, q.Bytes())
		})
	}

	// One KB below the exclusive upper bound of 2^63 bytes.
	q, err := NewBandwidthQuantity("9007199254740991KB")
	require.NoError(t, err)
	require.Equal(t, int64(1<<63-KB), q.Bytes())
}

func TestPortsRangeSlice2String(t *testing.T) {
	require := require.New(t)

	ports := []PortsRange{
		{
			Start: 1000,
			End:   2000,
		},
		{
			Single: 3000,
		},
	}
	str := PortsRangeSlice(ports).String()
	require.Equal("1000-2000,3000", str)
}

func TestNewPortsRangeSliceFromString(t *testing.T) {
	require := require.New(t)

	ports, err := NewPortsRangeSliceFromString("1000-2000,3000")
	require.NoError(err)
	require.Equal([]PortsRange{
		{
			Start: 1000,
			End:   2000,
		},
		{
			Single: 3000,
		},
	}, ports)
}
