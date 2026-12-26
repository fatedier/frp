// Copyright 2026 The frp Authors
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

package vnet

import (
	"io"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.zx2c4.com/wireguard/tun"
)

type stubTunDevice struct {
	tun.Device
	name       string
	nameErr    error
	closeCount atomic.Int32
}

func (d *stubTunDevice) Name() (string, error) {
	if d.nameErr != nil {
		return "", d.nameErr
	}
	return d.name, nil
}

func (d *stubTunDevice) Close() error {
	d.closeCount.Add(1)
	return nil
}

type batchDevice struct {
	tun.Device
	batches [][]int
	reads   int
}

func (d *batchDevice) Read(bufs [][]byte, sizes []int, off int) (int, error) {
	batch := d.batches[d.reads%len(d.batches)]
	d.reads++
	for i, size := range batch {
		sizes[i] = size
		bufs[i][off] = byte(10*d.reads + i)
	}
	return len(batch), nil
}

func newBatchReader(dev *batchDevice) *tunDeviceWrapper {
	size := 0
	for _, batch := range dev.batches {
		size = max(size, len(batch))
	}
	d := &tunDeviceWrapper{dev: dev, sizeBuffer: make([]int, size), readBuffers: make([][]byte, size)}
	for i := range d.readBuffers {
		d.readBuffers[i] = make([]byte, offset+maxPacketSize)
	}
	return d
}

func TestTunReadBatchCursor(t *testing.T) {
	dev := &batchDevice{batches: [][]int{
		{1, 0, -1, 2},
		{0, -1, 0},
		{3, 1},
		{-1, 0},
		nil,
	}}
	d := newBatchReader(dev)
	buf := make([]byte, maxPacketSize)
	for _, want := range []struct {
		size  int
		first byte
		reads int
	}{
		{1, 10, 1}, {2, 13, 1}, {3, 30, 3}, {1, 31, 3},
	} {
		n, err := d.Read(buf)
		require.NoError(t, err)
		require.Equal(t, want.size, n)
		require.Equal(t, want.first, buf[0])
		require.Equal(t, want.reads, dev.reads)
	}
	n, err := d.Read(buf)
	require.ErrorIs(t, err, io.EOF)
	require.Zero(t, n)
	require.Equal(t, 5, dev.reads)
}

func BenchmarkTunReadBatch(b *testing.B) {
	batch := make([]int, 32)
	for i := range batch {
		batch[i] = maxPacketSize
	}
	d := newBatchReader(&batchDevice{batches: [][]int{batch}})
	buf := make([]byte, maxPacketSize)
	b.SetBytes(maxPacketSize)
	b.ReportAllocs()
	for b.Loop() {
		if n, err := d.Read(buf); n != maxPacketSize || err != nil {
			b.Fatalf("Read returned %d, %v", n, err)
		}
	}
}
