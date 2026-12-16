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

	t.Setenv("OFFLINE_BUFFER", "a day")
	assert.Nil(t, newOfflineBuffer(dir), "invalid duration")

	t.Setenv("OFFLINE_BUFFER", "2d")
	if b := newOfflineBuffer(dir); assert.NotNil(t, b) {
		assert.Equal(t, 48*time.Hour, b.maxAge, "days")
	}

	t.Setenv("OFFLINE_BUFFER", "1w")
	if b := newOfflineBuffer(dir); assert.NotNil(t, b) {
		assert.Equal(t, 7*24*time.Hour, b.maxAge, "weeks")
	}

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

// at is a clock reading without a boot clock, as on systems other than Linux.
func at(t time.Time) clockReading {
	return clockReading{wall: t}
}

// seqs returns the sequence numbers of entries.
func seqs(entries []bufferedEntry) []uint64 {
	out := make([]uint64, len(entries))
	for i, e := range entries {
		out[i] = e.Seq
	}
	return out
}

// data returns the sample payloads of entries.
func data(entries []bufferedEntry) []cbor.RawMessage {
	out := make([]cbor.RawMessage, len(entries))
	for i, e := range entries {
		out[i] = e.Sample
	}
	return out
}

func TestSampleDue(t *testing.T) {
	now := time.Now()
	never := time.Time{}
	assert.False(t, sampleDue(now, never, 70*time.Second), "hub poll may still be on its way")
	assert.True(t, sampleDue(now, never, 75*time.Second), "hub missed a poll")
	assert.False(t, sampleDue(now, now.Add(-50*time.Second), 5*time.Minute), "sample taken recently")
	assert.True(t, sampleDue(now, now.Add(-58*time.Second), 5*time.Minute), "about a minute since the last sample")
	assert.True(t, sampleDue(now, never, -time.Hour), "wall clock was set back after the last hub request")
	assert.True(t, sampleDue(now, now.Add(time.Hour), 5*time.Minute), "wall clock was set back after the last sample")
}

func TestOfflineBufferAgeUsesBootClock(t *testing.T) {
	b := &offlineBuffer{maxAge: time.Hour, bootID: "boot-1"}
	start := time.Now()
	b.add(clockReading{wall: start, boot: 100 * time.Second}, []byte{0})

	// the wall clock jumps 3 hours ahead (say NTP fixed it) while the boot clock moves 2 minutes
	now := clockReading{wall: start.Add(3 * time.Hour), boot: 220 * time.Second}
	entries := b.next(0, offlineBufferBatch, now)
	require.Len(t, entries, 1)
	assert.Equal(t, (2 * time.Minute).Milliseconds(), entries[0].Age, "age by the boot clock")
	assert.Equal(t, 1, b.len(), "not dropped as older than maxAge")

	// after a reboot the boot clock starts over, so the wall clock is used
	b.bootID = "boot-2"
	entries = b.next(0, offlineBufferBatch, clockReading{wall: start.Add(10 * time.Minute), boot: 5 * time.Second})
	require.Len(t, entries, 1)
	assert.Equal(t, (10 * time.Minute).Milliseconds(), entries[0].Age)
}

func TestOfflineBufferLastSampleTime(t *testing.T) {
	b := &offlineBuffer{maxAge: time.Hour}
	now := time.Now()
	assert.Equal(t, now, b.lastSampleTime(at(now)), "no samples")
	taken := now.Add(-20 * time.Second).Truncate(time.Millisecond)
	b.add(at(taken), []byte{0})
	assert.True(t, taken.Equal(b.lastSampleTime(at(now))))
}

func TestOfflineBufferHubPollCoversRecentSamples(t *testing.T) {
	b := &offlineBuffer{maxAge: time.Hour}
	now := time.Now()
	b.add(at(now.Add(-2*time.Minute)), []byte{0})
	b.add(at(now.Add(-time.Minute)), []byte{1})
	b.add(at(now.Add(-10*time.Second)), []byte{2})
	// a late poll arrives: the record it makes covers the sample taken 10s before,
	// but not the one taken a minute before
	b.hubPolled(at(now))
	assert.Equal(t, []cbor.RawMessage{{0}, {1}}, data(b.next(0, offlineBufferBatch, at(now))))
	assert.Equal(t, 2, b.unsaved)
}

func newTestFileBuffer(t *testing.T, path string) *offlineBuffer {
	t.Helper()
	b := &offlineBuffer{maxAge: time.Hour, saveEvery: time.Minute, path: path}
	b.load(readClock())
	return b
}

func TestOfflineBufferSavesAndLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), offlineBufferFile)
	now := time.Now()
	b := newTestFileBuffer(t, path)
	b.add(at(now.Add(-3*time.Minute)), []byte{0})
	b.add(at(now.Add(-2*time.Minute)), []byte{1})
	b.save()
	size := fileSize(t, path)

	// new samples are appended
	b.add(at(now.Add(-time.Minute)), []byte{2})
	b.save()
	assert.Greater(t, fileSize(t, path), size)
	assert.Equal(t, 3, b.inFile)
	assert.Equal(t, 0, b.unsaved)

	// nothing new, nothing written
	modified := fileModTime(t, path)
	b.save()
	assert.Equal(t, modified, fileModTime(t, path))

	// samples come back after a restart, and new ones are numbered after them
	restarted := newTestFileBuffer(t, path)
	entries := restarted.next(0, offlineBufferBatch, at(now))
	assert.Equal(t, []cbor.RawMessage{{0}, {1}, {2}}, data(entries))
	assert.Equal(t, []uint64{1, 2, 3}, seqs(entries))
	assert.Equal(t, (3 * time.Minute).Milliseconds(), entries[0].Age)
	restarted.add(at(now), []byte{3})
	assert.Equal(t, []uint64{4}, seqs(restarted.next(3, offlineBufferBatch, at(now))))

	// the file is removed once the hub has all samples
	restarted.next(4, offlineBufferBatch, at(now))
	assert.NoFileExists(t, path)
}

func TestOfflineBufferRewritesMostlyStaleFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), offlineBufferFile)
	now := time.Now()
	b := newTestFileBuffer(t, path)
	for i := range 4 {
		b.add(at(now.Add(time.Duration(i-5)*time.Minute)), []byte{byte(i)})
	}
	b.save()
	assert.Equal(t, 4, b.inFile)

	// the hub stores three of four samples, so the file is rewritten without them
	b.next(3, 1, at(now))
	b.save()
	assert.Equal(t, 1, b.inFile)
	assert.Equal(t, []cbor.RawMessage{{3}}, data(newTestFileBuffer(t, path).next(0, offlineBufferBatch, at(now))))
}

func TestOfflineBufferLoadsDamagedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), offlineBufferFile)
	now := time.Now()
	b := newTestFileBuffer(t, path)
	b.add(at(now.Add(-2*time.Minute)), []byte{0})
	b.add(at(now.Add(-time.Minute)), []byte{1})
	b.save()
	// cut the last sample short, as a crash during a write would
	require.NoError(t, os.Truncate(path, fileSize(t, path)-1))

	restarted := newTestFileBuffer(t, path)
	assert.Equal(t, 1, restarted.len())
	// the next save rewrites the file, so samples added later aren't hidden behind the damage
	restarted.add(at(now), []byte{2})
	restarted.save()
	assert.Equal(t, []cbor.RawMessage{{0}, {2}}, data(newTestFileBuffer(t, path).next(0, offlineBufferBatch, at(now))))
}

func TestRunOfflineBufferSavesOnStop(t *testing.T) {
	path := filepath.Join(t.TempDir(), offlineBufferFile)
	agent := &Agent{offlineBuffer: newTestFileBuffer(t, path)}
	agent.markHubRequest()
	agent.offlineBuffer.add(readClock(), []byte{0})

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
	assert.Empty(t, b.next(0, offlineBufferBatch, readClock()))
}

func TestOfflineBufferBatchesAndAcks(t *testing.T) {
	b := &offlineBuffer{maxAge: time.Hour}
	now := time.Now()
	for i := range 3 {
		b.add(at(now.Add(time.Duration(i-3)*time.Minute)), []byte{byte(i)})
	}
	require.Equal(t, 3, b.len())

	// without an ack the oldest samples come first and nothing is dropped
	assert.Equal(t, []cbor.RawMessage{{0}, {1}}, data(b.next(0, 2, at(now))))
	assert.Equal(t, 3, b.len())

	// acking the second sample drops the first two
	assert.Equal(t, []cbor.RawMessage{{2}}, data(b.next(2, 2, at(now))))
	assert.Equal(t, 1, b.len())

	// acking the last sample empties the buffer
	assert.Empty(t, b.next(3, 2, at(now)))
	assert.Equal(t, 0, b.len())
}

func TestOfflineBufferDropsOldSamples(t *testing.T) {
	b := &offlineBuffer{maxAge: 10 * time.Minute}
	now := time.Now()
	b.add(at(now.Add(-20*time.Minute)), []byte{0})
	b.add(at(now.Add(-5*time.Minute)), []byte{1})
	b.add(at(now), []byte{2})
	assert.Equal(t, 2, b.len())
	assert.Equal(t, []cbor.RawMessage{{1}, {2}}, data(b.next(0, offlineBufferBatch, at(now))))
}

func TestGetDataHandlerReportsBufferedCount(t *testing.T) {
	cache := NewSystemDataCache()
	cache.Set(&system.CombinedData{}, defaultDataCacheTimeMs)
	agent := &Agent{cache: cache, offlineBuffer: &offlineBuffer{maxAge: time.Hour}}
	agent.offlineBuffer.add(at(time.Now().Add(-2*time.Minute)), []byte{0})
	agent.offlineBuffer.add(at(time.Now().Add(-5*time.Second)), []byte{1})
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
	agent := &Agent{offlineBuffer: &offlineBuffer{maxAge: time.Hour, bootID: currentBootID()}}
	now := readClock()
	// the wall clock says the sample is from 2020, but it was taken a minute ago
	taken := clockReading{wall: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), boot: now.boot - time.Minute}
	if now.boot == 0 {
		taken.wall = now.wall.Add(-time.Minute)
	}
	sample, err := cbor.Marshal(system.BufferedSample{Time: taken.wall.UnixMilli(), Stats: system.Stats{Cpu: 42}})
	require.NoError(t, err)
	agent.offlineBuffer.add(taken, sample)

	request := func(ack uint64) []system.BufferedEntry {
		data, err := cbor.Marshal(common.BufferedDataRequest{Ack: ack})
		require.NoError(t, err)
		var entries []system.BufferedEntry
		ctx := &HandlerContext{
			Agent:   agent,
			Request: &common.HubRequest[cbor.RawMessage]{Action: common.GetBufferedData, Data: data},
			SendResponse: func(data any, id *uint32) error {
				// decode the way the hub does, from the generic response payload
				response := newAgentResponse(data, id)
				return cbor.Unmarshal(response.Data, &entries)
			},
		}
		require.NoError(t, (&GetBufferedDataHandler{}).Handle(ctx))
		return entries
	}

	entries := request(0)
	require.Len(t, entries, 1)
	assert.EqualValues(t, 1, entries[0].Seq)
	assert.InDelta(t, time.Minute.Milliseconds(), entries[0].Age, 1000, "age doesn't depend on the wall clock")
	assert.Equal(t, 42.0, entries[0].Sample.Stats.Cpu)

	assert.Empty(t, request(entries[0].Seq))
	assert.Equal(t, 0, agent.offlineBuffer.len())
}
