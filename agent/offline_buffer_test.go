//go:build testing

package agent

import (
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/henrygd/beszel/internal/common"
	"github.com/henrygd/beszel/internal/entities/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewOfflineBuffer(t *testing.T) {
	t.Setenv("OFFLINE_BUFFER", "")
	assert.Nil(t, newOfflineBuffer(), "empty value")

	t.Setenv("OFFLINE_BUFFER", "1d")
	assert.Nil(t, newOfflineBuffer(), "invalid duration")

	t.Setenv("OFFLINE_BUFFER", "24h")
	if b := newOfflineBuffer(); assert.NotNil(t, b) {
		assert.Equal(t, 24*time.Hour, b.maxAge)
	}

	t.Setenv("OFFLINE_BUFFER", "1000h")
	if b := newOfflineBuffer(); assert.NotNil(t, b) {
		assert.Equal(t, maxOfflineBufferAge, b.maxAge, "capped")
	}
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
	agent.offlineBuffer.add(time.Now(), []byte{0})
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
	assert.EqualValues(t, 1, response.Info.Buffered)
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
