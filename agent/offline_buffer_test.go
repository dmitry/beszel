//go:build testing

package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/henrygd/beszel/internal/common"
	"github.com/henrygd/beszel/internal/entities/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewOfflineBuffer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("OFFLINE_BUFFER", "")
	assert.Nil(t, newOfflineBuffer(dir), "empty value")

	t.Setenv("OFFLINE_BUFFER", "1d")
	assert.Nil(t, newOfflineBuffer(dir), "invalid duration")

	t.Setenv("OFFLINE_BUFFER", "24h")
	if b := newOfflineBuffer(dir); assert.NotNil(t, b) {
		assert.Equal(t, 24*time.Hour, b.maxAge)
		assert.Equal(t, defaultOfflineBufferSave, b.saveEvery)
		assert.Equal(t, filepath.Join(dir, offlineBufferFile), b.path)
	}

	t.Setenv("OFFLINE_BUFFER", "1000h")
	if b := newOfflineBuffer(dir); assert.NotNil(t, b) {
		assert.Equal(t, maxOfflineBufferAge, b.maxAge, "capped")
	}

	t.Setenv("OFFLINE_BUFFER_SAVE", "10m")
	if b := newOfflineBuffer(dir); assert.NotNil(t, b) {
		assert.Equal(t, 10*time.Minute, b.saveEvery)
	}

	t.Setenv("OFFLINE_BUFFER_SAVE", "0")
	if b := newOfflineBuffer(dir); assert.NotNil(t, b) {
		assert.Empty(t, b.path, "kept only in memory")
	}

	t.Setenv("OFFLINE_BUFFER_SAVE", "")
	if b := newOfflineBuffer(""); assert.NotNil(t, b) {
		assert.Empty(t, b.path, "no data directory")
	}
}

func TestSampleDue(t *testing.T) {
	now := time.Now()
	never := time.Time{}
	assert.False(t, sampleDue(now, never, 70*time.Second), "hub poll may still be on its way")
	assert.True(t, sampleDue(now, never, 75*time.Second), "hub missed a poll")
	assert.False(t, sampleDue(now, now.Add(-50*time.Second), 5*time.Minute), "sample taken recently")
	assert.True(t, sampleDue(now, now.Add(-58*time.Second), 5*time.Minute), "about a minute since the last sample")
}

func TestOfflineBufferLastSampleTime(t *testing.T) {
	b := &offlineBuffer{maxAge: time.Hour}
	now := time.Now()
	assert.Equal(t, now, b.lastSampleTime(now), "no samples")
	taken := now.Add(-20 * time.Second).Truncate(time.Millisecond)
	b.add(taken, []byte{0})
	assert.True(t, taken.Equal(b.lastSampleTime(now)))
}

func TestOfflineBufferHubPollCoversRecentSamples(t *testing.T) {
	b := &offlineBuffer{maxAge: time.Hour}
	now := time.Now()
	b.add(now.Add(-2*time.Minute), []byte{0})
	b.add(now.Add(-time.Minute), []byte{1})
	b.add(now.Add(-10*time.Second), []byte{2})
	// a late poll arrives: the record it makes covers the sample taken 10s before,
	// but not the one taken a minute before
	b.hubPolled(now)
	assert.Equal(t, []cbor.RawMessage{{0}, {1}}, b.next(0, offlineBufferBatch))
	assert.Equal(t, 2, b.unsaved)
}

func newTestFileBuffer(t *testing.T, path string) *offlineBuffer {
	t.Helper()
	b := &offlineBuffer{maxAge: time.Hour, saveEvery: time.Minute, path: path}
	b.load(time.Now())
	return b
}

func TestOfflineBufferSavesAndLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), offlineBufferFile)
	now := time.Now()
	b := newTestFileBuffer(t, path)
	b.add(now.Add(-3*time.Minute), []byte{0})
	b.add(now.Add(-2*time.Minute), []byte{1})
	b.save()
	size := fileSize(t, path)

	// new samples are appended
	b.add(now.Add(-time.Minute), []byte{2})
	b.save()
	assert.Greater(t, fileSize(t, path), size)
	assert.Equal(t, 3, b.inFile)
	assert.Equal(t, 0, b.unsaved)

	// nothing new, nothing written
	modified := fileModTime(t, path)
	b.save()
	assert.Equal(t, modified, fileModTime(t, path))

	// samples come back after a restart
	restarted := newTestFileBuffer(t, path)
	assert.Equal(t, []cbor.RawMessage{{0}, {1}, {2}}, restarted.next(0, offlineBufferBatch))

	// the file is removed once the hub has all samples
	restarted.next(now.UnixMilli(), offlineBufferBatch)
	assert.NoFileExists(t, path)
}

func TestOfflineBufferRewritesMostlyStaleFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), offlineBufferFile)
	now := time.Now()
	b := newTestFileBuffer(t, path)
	for i := range 4 {
		b.add(now.Add(time.Duration(i-5)*time.Minute), []byte{byte(i)})
	}
	b.save()
	assert.Equal(t, 4, b.inFile)

	// the hub stores three of four samples, so the file is rewritten without them
	b.next(now.Add(-3*time.Minute).UnixMilli(), 1)
	b.save()
	assert.Equal(t, 1, b.inFile)
	assert.Equal(t, []cbor.RawMessage{{3}}, newTestFileBuffer(t, path).next(0, offlineBufferBatch))
}

func TestOfflineBufferLoadsDamagedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), offlineBufferFile)
	now := time.Now()
	b := newTestFileBuffer(t, path)
	b.add(now.Add(-2*time.Minute), []byte{0})
	b.add(now.Add(-time.Minute), []byte{1})
	b.save()
	// cut the last sample short, as a crash during a write would
	require.NoError(t, os.Truncate(path, fileSize(t, path)-1))

	restarted := newTestFileBuffer(t, path)
	assert.Equal(t, 1, restarted.len())
	// the next save rewrites the file, so samples added later aren't hidden behind the damage
	restarted.add(now, []byte{2})
	restarted.save()
	assert.Equal(t, []cbor.RawMessage{{0}, {2}}, newTestFileBuffer(t, path).next(0, offlineBufferBatch))
}

func TestRunOfflineBufferSavesOnStop(t *testing.T) {
	path := filepath.Join(t.TempDir(), offlineBufferFile)
	agent := &Agent{offlineBuffer: newTestFileBuffer(t, path)}
	agent.markHubRequest()
	agent.offlineBuffer.add(time.Now(), []byte{0})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		agent.runOfflineBuffer(ctx)
		close(done)
	}()
	cancel()
	<-done
	assert.Equal(t, 1, newTestFileBuffer(t, path).len())
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Size()
}

func fileModTime(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.ModTime()
}

func TestOfflineBufferNilIsEmpty(t *testing.T) {
	var b *offlineBuffer
	assert.Equal(t, 0, b.len())
	assert.Empty(t, b.next(0, offlineBufferBatch))
}

func TestOfflineBufferBatchesAndAcks(t *testing.T) {
	b := &offlineBuffer{maxAge: time.Hour}
	now := time.Now()
	times := []time.Time{now.Add(-3 * time.Minute), now.Add(-2 * time.Minute), now.Add(-time.Minute)}
	for i, at := range times {
		b.add(at, []byte{byte(i)})
	}
	require.Equal(t, 3, b.len())

	// without an ack the oldest samples come first and nothing is dropped
	assert.Equal(t, []cbor.RawMessage{{0}, {1}}, b.next(0, 2))
	assert.Equal(t, 3, b.len())

	// acking the second sample drops the first two
	assert.Equal(t, []cbor.RawMessage{{2}}, b.next(times[1].UnixMilli(), 2))
	assert.Equal(t, 1, b.len())

	// acking the last sample empties the buffer
	assert.Empty(t, b.next(times[2].UnixMilli(), 2))
	assert.Equal(t, 0, b.len())
}

func TestOfflineBufferDropsOldSamples(t *testing.T) {
	b := &offlineBuffer{maxAge: 10 * time.Minute}
	now := time.Now()
	b.add(now.Add(-20*time.Minute), []byte{0})
	b.add(now.Add(-5*time.Minute), []byte{1})
	b.add(now, []byte{2})
	assert.Equal(t, 2, b.len())
	assert.Equal(t, []cbor.RawMessage{{1}, {2}}, b.next(0, offlineBufferBatch))
}

func TestGetDataHandlerReportsBufferedCount(t *testing.T) {
	cache := NewSystemDataCache()
	cache.Set(&system.CombinedData{}, defaultDataCacheTimeMs)
	agent := &Agent{cache: cache, offlineBuffer: &offlineBuffer{maxAge: time.Hour}}
	agent.offlineBuffer.add(time.Now().Add(-2*time.Minute), []byte{0})
	agent.offlineBuffer.add(time.Now().Add(-5*time.Second), []byte{1})
	options, err := cbor.Marshal(common.DataRequestOptions{CacheTimeMs: defaultDataCacheTimeMs})
	require.NoError(t, err)

	var response *system.CombinedData
	ctx := &HandlerContext{
		Agent:   agent,
		Request: &common.HubRequest[cbor.RawMessage]{Action: common.GetData, Data: options},
		SendResponse: func(data any, _ *uint32) error {
			response = data.(*system.CombinedData)
			return nil
		},
	}
	require.NoError(t, (&GetDataHandler{}).Handle(ctx))
	assert.EqualValues(t, 1, response.Info.Buffered, "the poll covers the sample taken 5s before")
	assert.False(t, agent.hubIdleFor(time.Minute), "a stats request resets the idle timer")
}

func TestGetBufferedDataHandlerRoundTrip(t *testing.T) {
	agent := &Agent{offlineBuffer: &offlineBuffer{maxAge: time.Hour}}
	taken := time.Now().Add(-time.Minute)
	sample, err := cbor.Marshal(system.BufferedSample{Time: taken.UnixMilli(), Stats: system.Stats{Cpu: 42}})
	require.NoError(t, err)
	agent.offlineBuffer.add(taken, sample)

	request := func(ack int64) []system.BufferedSample {
		data, err := cbor.Marshal(common.BufferedDataRequest{Ack: ack})
		require.NoError(t, err)
		var samples []system.BufferedSample
		ctx := &HandlerContext{
			Agent:   agent,
			Request: &common.HubRequest[cbor.RawMessage]{Action: common.GetBufferedData, Data: data},
			SendResponse: func(data any, id *uint32) error {
				// decode the way the hub does, from the generic response payload
				response := newAgentResponse(data, id)
				return cbor.Unmarshal(response.Data, &samples)
			},
		}
		require.NoError(t, (&GetBufferedDataHandler{}).Handle(ctx))
		return samples
	}

	samples := request(0)
	require.Len(t, samples, 1)
	assert.Equal(t, taken.UnixMilli(), samples[0].Time)
	assert.Equal(t, 42.0, samples[0].Stats.Cpu)

	assert.Empty(t, request(samples[0].Time))
	assert.Equal(t, 0, agent.offlineBuffer.len())
}
