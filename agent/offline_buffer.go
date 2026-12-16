package agent

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/henrygd/beszel/agent/utils"
	"github.com/henrygd/beszel/internal/entities/system"
)

const (
	// offlineBufferInterval matches the hub's polling interval.
	offlineBufferInterval = time.Minute
	// offlineBufferIdle is how long the hub must be silent before the agent starts buffering.
	offlineBufferIdle = 90 * time.Second
	// offlineBufferBatch is the most samples sent in one response.
	offlineBufferBatch = 120
	// maxOfflineBufferAge caps OFFLINE_BUFFER.
	maxOfflineBufferAge = 7 * 24 * time.Hour
)

// offlineBuffer keeps 1m samples collected while the hub is not polling the agent,
// so the hub can fill the gap in its history once it can reach the agent again.
// Samples are kept in memory and are lost if the agent restarts.
type offlineBuffer struct {
	mu      sync.Mutex
	maxAge  time.Duration
	samples []bufferedSample
}

type bufferedSample struct {
	time int64           // unix milliseconds
	data cbor.RawMessage // encoded system.BufferedSample
}

// newOfflineBuffer returns a buffer if OFFLINE_BUFFER is set to a duration, such as 24h.
func newOfflineBuffer() *offlineBuffer {
	value, exists := utils.GetEnv("OFFLINE_BUFFER")
	if !exists {
		return nil
	}
	maxAge, err := time.ParseDuration(value)
	if err != nil || maxAge <= 0 {
		slog.Warn("Invalid OFFLINE_BUFFER", "value", value, "err", err)
		return nil
	}
	maxAge = min(maxAge, maxOfflineBufferAge)
	slog.Info("OFFLINE_BUFFER", "duration", maxAge)
	return &offlineBuffer{maxAge: maxAge}
}

// add stores an encoded sample taken at t.
func (b *offlineBuffer) add(t time.Time, data []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.prune(t)
	b.samples = append(b.samples, bufferedSample{time: t.UnixMilli(), data: data})
}

// len returns the number of buffered samples. A nil buffer is empty.
func (b *offlineBuffer) len() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.samples)
}

// next drops the samples the hub has stored (taken at or before ack) and
// returns up to limit of the oldest remaining samples.
func (b *offlineBuffer) next(ack int64, limit int) []cbor.RawMessage {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.prune(time.Now())
	stored := 0
	for stored < len(b.samples) && b.samples[stored].time <= ack {
		stored++
	}
	b.samples = slices.Delete(b.samples, 0, stored)
	batch := make([]cbor.RawMessage, min(limit, len(b.samples)))
	for i := range batch {
		batch[i] = b.samples[i].data
	}
	return batch
}

// prune drops samples older than maxAge. The caller must hold mu.
func (b *offlineBuffer) prune(now time.Time) {
	cutoff := now.Add(-b.maxAge).UnixMilli()
	old := 0
	for old < len(b.samples) && b.samples[old].time < cutoff {
		old++
	}
	b.samples = slices.Delete(b.samples, 0, old)
}

// runOfflineBuffer collects a sample every minute while the hub is not polling the agent.
func (a *Agent) runOfflineBuffer(ctx context.Context) {
	ticker := time.NewTicker(offlineBufferInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if a.hubIdleFor(offlineBufferIdle) {
				a.bufferSample(now)
			}
		}
	}
}

// bufferSample collects system and container stats the way a hub request
// would and stores them encoded, so later collections can't change them.
func (a *Agent) bufferSample(now time.Time) {
	a.Lock()
	sample := system.BufferedSample{
		Time:  now.UnixMilli(),
		Stats: a.getSystemStats(defaultDataCacheTimeMs),
	}
	if a.dockerManager != nil {
		if containers, err := a.dockerManager.getDockerStats(defaultDataCacheTimeMs); err == nil {
			sample.Containers = containers
		}
	}
	sample.Stats.ExtraFs = make(map[string]*system.FsStats)
	for name, stats := range a.fsStats {
		if stats.Root || stats.DiskTotal == 0 {
			continue
		}
		if stats.Name != "" {
			name = stats.Name
		}
		sample.Stats.ExtraFs[name] = stats
	}
	data, err := cbor.Marshal(sample)
	a.Unlock()
	if err != nil {
		slog.Warn("Error encoding buffered sample", "err", err)
		return
	}
	a.offlineBuffer.add(now, data)
	slog.Debug("Buffered sample", "count", a.offlineBuffer.len())
}
