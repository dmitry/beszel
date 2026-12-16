package agent

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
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
	// offlineBufferGrace is how late a hub poll may be before the agent takes the sample itself.
	offlineBufferGrace = 15 * time.Second
	// offlineBufferCovered is how close before a hub poll a sample may be taken and still
	// count as covered by the record the hub saves from that poll. With the grace above,
	// records stay at most 75s apart.
	offlineBufferCovered = 15 * time.Second
	// offlineBufferCheck is how often the agent checks whether a sample is due.
	offlineBufferCheck = 5 * time.Second
	// offlineBufferBatch is the most samples sent in one response.
	offlineBufferBatch = 120
	// maxOfflineBufferAge caps OFFLINE_BUFFER.
	maxOfflineBufferAge = 7 * 24 * time.Hour
	// defaultOfflineBufferSave is how often new samples are written to disk by default.
	defaultOfflineBufferSave = 5 * time.Minute
	// offlineBufferFile is the file in the agent's data directory that keeps samples across restarts.
	offlineBufferFile = "offline-buffer.cbor"
)

// offlineBuffer keeps 1m samples collected while the hub is not polling the agent,
// so the hub can fill the gap in its history once it can reach the agent again.
//
// When the agent has a data directory, new samples are appended to a file there
// every saveEvery, and on shutdown, so they survive a restart. The file is only
// rewritten when most of it holds samples the hub already has, and is removed
// once the hub has all of them.
type offlineBuffer struct {
	mu        sync.Mutex
	maxAge    time.Duration
	saveEvery time.Duration // 0 keeps samples only in memory
	path      string        // file for samples, empty if they are kept only in memory
	samples   []bufferedSample
	unsaved   int // newest samples not yet in the file
	inFile    int // samples in the file, including ones no longer buffered
}

type bufferedSample struct {
	Time int64           `cbor:"0,keyasint"` // unix milliseconds
	Data cbor.RawMessage `cbor:"1,keyasint"` // encoded system.BufferedSample
}

// newOfflineBuffer returns a buffer if OFFLINE_BUFFER is set to a duration, such as 24h.
// Samples are saved in dataDir unless OFFLINE_BUFFER_SAVE is 0.
func newOfflineBuffer(dataDir string) *offlineBuffer {
	value, exists := utils.GetEnv("OFFLINE_BUFFER")
	if !exists {
		return nil
	}
	maxAge, err := time.ParseDuration(value)
	if err != nil || maxAge <= 0 {
		slog.Warn("Invalid OFFLINE_BUFFER", "value", value, "err", err)
		return nil
	}
	b := &offlineBuffer{maxAge: min(maxAge, maxOfflineBufferAge), saveEvery: defaultOfflineBufferSave}
	if value, exists := utils.GetEnv("OFFLINE_BUFFER_SAVE"); exists {
		if saveEvery, err := time.ParseDuration(value); err == nil && saveEvery >= 0 {
			b.saveEvery = saveEvery
		} else {
			slog.Warn("Invalid OFFLINE_BUFFER_SAVE", "value", value, "err", err)
		}
	}
	if b.saveEvery > 0 {
		if dataDir != "" {
			b.path = filepath.Join(dataDir, offlineBufferFile)
			b.load(time.Now())
		} else {
			slog.Warn("No data directory, buffered samples are kept only in memory")
		}
	}
	slog.Info("OFFLINE_BUFFER", "duration", b.maxAge, "save", b.saveEvery, "file", b.path, "loaded", len(b.samples))
	return b
}

// add stores an encoded sample taken at t.
func (b *offlineBuffer) add(t time.Time, data []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.prune(t)
	b.samples = append(b.samples, bufferedSample{Time: t.UnixMilli(), Data: data})
	b.unsaved++
}

// lastSampleTime returns when the newest buffered sample was taken, or now if there is none.
// After a restart this keeps samples a minute apart from the ones taken before it.
func (b *offlineBuffer) lastSampleTime(now time.Time) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.samples) == 0 {
		return now
	}
	return time.UnixMilli(b.samples[len(b.samples)-1].Time)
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

// hubPolled drops samples taken shortly before a hub poll at now: the record the
// hub saves from that poll covers them. This happens when a poll is only late.
func (b *offlineBuffer) hubPolled(now time.Time) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	cutoff := now.Add(-offlineBufferCovered).UnixMilli()
	keep := len(b.samples)
	for keep > 0 && b.samples[keep-1].Time > cutoff {
		keep--
	}
	b.unsaved = max(0, b.unsaved-(len(b.samples)-keep))
	b.samples = b.samples[:keep]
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
	for stored < len(b.samples) && b.samples[stored].Time <= ack {
		stored++
	}
	b.dropOldest(stored)
	// the hub has everything, so the file is no longer needed
	if len(b.samples) == 0 && b.inFile > 0 {
		b.removeFile()
	}
	batch := make([]cbor.RawMessage, min(limit, len(b.samples)))
	for i := range batch {
		batch[i] = b.samples[i].Data
	}
	return batch
}

// prune drops samples older than maxAge. The caller must hold mu.
func (b *offlineBuffer) prune(now time.Time) {
	cutoff := now.Add(-b.maxAge).UnixMilli()
	old := 0
	for old < len(b.samples) && b.samples[old].Time < cutoff {
		old++
	}
	b.dropOldest(old)
}

// dropOldest removes the n oldest samples. The caller must hold mu.
func (b *offlineBuffer) dropOldest(n int) {
	b.samples = slices.Delete(b.samples, 0, n)
	b.unsaved = min(b.unsaved, len(b.samples))
}

// save writes new samples to the file. The caller must not hold mu.
func (b *offlineBuffer) save() {
	if b == nil || b.path == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.samples) == 0 {
		if b.inFile > 0 {
			b.removeFile()
		}
		return
	}
	stale := b.inFile - (len(b.samples) - b.unsaved)
	var err error
	switch {
	case b.inFile == 0 || stale > len(b.samples):
		err = b.rewriteFile()
	case b.unsaved > 0:
		err = b.appendFile()
	}
	if err != nil {
		slog.Warn("Error saving buffered samples", "path", b.path, "err", err)
	}
}

// appendFile adds the unsaved samples to the end of the file. The caller must hold mu.
func (b *offlineBuffer) appendFile() error {
	f, err := os.OpenFile(b.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if err := writeSamples(f, b.samples[len(b.samples)-b.unsaved:]); err != nil {
		f.Close()
		// a partly written sample would hide the ones after it, so start over next time
		b.inFile = 0
		return err
	}
	if err := f.Close(); err != nil {
		b.inFile = 0
		return err
	}
	b.inFile += b.unsaved
	b.unsaved = 0
	return nil
}

// rewriteFile replaces the file with the buffered samples. The caller must hold mu.
func (b *offlineBuffer) rewriteFile() error {
	tmp := b.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	err = writeSamples(f, b.samples)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, b.path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	b.inFile = len(b.samples)
	b.unsaved = 0
	return nil
}

// removeFile deletes the file. The caller must hold mu.
func (b *offlineBuffer) removeFile() {
	if err := os.Remove(b.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("Error removing buffered samples", "path", b.path, "err", err)
		return
	}
	b.inFile = 0
	b.unsaved = len(b.samples)
}

func writeSamples(w io.Writer, samples []bufferedSample) error {
	bw := bufio.NewWriter(w)
	enc := cbor.NewEncoder(bw)
	for _, sample := range samples {
		if err := enc.Encode(sample); err != nil {
			return err
		}
	}
	return bw.Flush()
}

// load reads samples saved before a restart. Samples the hub may already have
// are kept: the hub skips samples it has a record for. It runs before the buffer
// is shared, so it doesn't lock.
func (b *offlineBuffer) load(now time.Time) {
	f, err := os.Open(b.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("Error reading buffered samples", "path", b.path, "err", err)
		}
		return
	}
	defer f.Close()
	dec := cbor.NewDecoder(bufio.NewReader(f))
	for {
		var sample bufferedSample
		err := dec.Decode(&sample)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// likely the end of a write cut short; keep what was read and rewrite the file
			slog.Warn("Buffered samples file is damaged", "path", b.path, "read", len(b.samples), "err", err)
			b.inFile = 0
			b.unsaved = len(b.samples)
			break
		}
		b.samples = append(b.samples, sample)
		b.inFile++
	}
	slices.SortStableFunc(b.samples, func(x, y bufferedSample) int { return cmp.Compare(x.Time, y.Time) })
	b.prune(now)
}

// sampleDue reports whether the agent should take a sample itself at now: the hub
// has missed a poll and the last buffered sample is a polling interval old.
func sampleDue(now, lastSample time.Time, hubIdle time.Duration) bool {
	if hubIdle < offlineBufferInterval+offlineBufferGrace {
		return false
	}
	// half a check of slack keeps samples a minute apart instead of drifting later
	return now.Sub(lastSample) >= offlineBufferInterval-offlineBufferCheck/2
}

// runOfflineBuffer takes a sample every minute while the hub is not polling the
// agent, starting shortly after the first missed poll, and saves samples to disk.
// It saves once more before returning when ctx is done.
func (a *Agent) runOfflineBuffer(ctx context.Context) {
	b := a.offlineBuffer
	check := time.NewTicker(offlineBufferCheck)
	defer check.Stop()
	var saveC <-chan time.Time
	if b.path != "" {
		save := time.NewTicker(b.saveEvery)
		defer save.Stop()
		saveC = save.C
	}
	lastSample := b.lastSampleTime(time.Now())
	for {
		select {
		case <-ctx.Done():
			b.save()
			return
		case <-saveC:
			b.save()
		case now := <-check.C:
			if sampleDue(now, lastSample, a.hubIdle()) {
				a.bufferSample(now)
				lastSample = now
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
