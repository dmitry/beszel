package systems

import (
	"context"
	"slices"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"github.com/henrygd/beszel/internal/common"
	"github.com/henrygd/beszel/internal/entities/container"
	"github.com/henrygd/beszel/internal/entities/proxmox"
	"github.com/henrygd/beszel/internal/entities/system"
	"github.com/henrygd/beszel/internal/records"
)

// maxBufferedBatches limits one catch-up to about four days of samples.
// Anything left is fetched after the next poll.
const maxBufferedBatches = 50

// bufferedDuplicateWindow is how close a stored 1m record must be to a sample
// for the sample to count as already stored. Live records are a minute apart,
// so a sample within a period the hub recorded is always this close to one.
const bufferedDuplicateWindow = 30 * time.Second

// minBufferedAge is the youngest a buffered sample can be. Younger ones would sit
// next to the live record the hub saves from the current poll. The agent doesn't
// send samples younger than 15 seconds.
const minBufferedAge = 10 * time.Second

// maxBufferedAge is the oldest a buffered sample can be. The agent keeps 7 days at most.
const maxBufferedAge = 8 * 24 * time.Hour

// bufferedClockWarning is how far the agent's wall clock may be off before the hub logs it.
const bufferedClockWarning = time.Minute

// datedSample is a buffered sample with the time the hub stores it at.
type datedSample struct {
	taken  time.Time
	sample *system.BufferedSample
}

// fetchBufferedData stores the samples the agent collected while the hub could
// not reach it, then creates the longer records for that time.
func (sys *System) fetchBufferedData() {
	logger := sys.manager.hub.Logger()
	var ack uint64
	var from, to time.Time
	var clockOff time.Duration
	for range maxBufferedBatches {
		ctx, cancel := context.WithTimeout(sys.ctx, 30*time.Second)
		var entries []system.BufferedEntry
		err := sys.request(ctx, common.GetBufferedData, common.BufferedDataRequest{Ack: ack}, &entries)
		received := time.Now()
		cancel()
		if err != nil {
			logger.Warn("Error fetching buffered data", "system", sys.Id, "err", err)
			break
		}
		if len(entries) == 0 {
			break
		}
		samples, off := dateBufferedEntries(entries, received)
		if off.Abs() > clockOff.Abs() {
			clockOff = off
		}
		if err := sys.saveBufferedSamples(samples); err != nil {
			logger.Error("Error saving buffered data", "system", sys.Id, "err", err)
			break
		}
		for _, s := range samples {
			if from.IsZero() || s.taken.Before(from) {
				from = s.taken
			}
			if s.taken.After(to) {
				to = s.taken
			}
		}
		ack = entries[len(entries)-1].Seq
	}
	if clockOff.Abs() > bufferedClockWarning {
		logger.Warn("Agent clock is off, buffered data dated by hub clock", "system", sys.Id, "off", clockOff.Round(time.Second))
	}
	if from.IsZero() {
		return
	}
	logger.Info("Saved buffered data", "system", sys.Id, "from", from.UTC(), "to", to.UTC())
	if err := records.NewRecordManager(sys.manager.hub).BackfillLongerRecords(sys.Id, from, time.Now()); err != nil {
		logger.Error("Error creating longer records for buffered data", "system", sys.Id, "err", err)
	}
}

// dateBufferedEntries dates samples by the hub's clock, from their age when the
// agent sent them, and drops samples with an age that can't be right. It also
// returns how far the agent's wall clock is ahead of the hub's, as seen in the samples.
func dateBufferedEntries(entries []system.BufferedEntry, received time.Time) (samples []datedSample, clockOff time.Duration) {
	samples = make([]datedSample, 0, len(entries))
	for i := range entries {
		entry := &entries[i]
		age := time.Duration(entry.Age) * time.Millisecond
		if age < minBufferedAge || age > maxBufferedAge {
			continue
		}
		taken := received.Add(-age)
		if off := time.UnixMilli(entry.Sample.Time).Sub(taken); off.Abs() > clockOff.Abs() {
			clockOff = off
		}
		samples = append(samples, datedSample{taken: taken, sample: &entry.Sample})
	}
	return samples, clockOff
}

// saveBufferedSamples stores buffered samples as 1m system, container and
// Proxmox guest records at the time they were taken, skipping samples already stored.
func (sys *System) saveBufferedSamples(samples []datedSample) error {
	sys.recordsMu.Lock()
	defer sys.recordsMu.Unlock()
	return sys.manager.hub.RunInTransaction(func(txApp core.App) error {
		systemStatsCollection, err := txApp.FindCachedCollectionByNameOrId("system_stats")
		if err != nil {
			return err
		}
		containerStatsCollection, err := txApp.FindCachedCollectionByNameOrId("container_stats")
		if err != nil {
			return err
		}
		proxmoxStatsCollection, err := txApp.FindCachedCollectionByNameOrId("pve_stats")
		if err != nil {
			return err
		}
		for _, dated := range samples {
			sample := dated.sample
			taken := dated.taken.UTC()
			count, err := txApp.CountRecords(systemStatsCollection.Id, dbx.NewExp(
				"system = {:system} AND type = '1m' AND created >= {:start} AND created <= {:end}",
				dbx.Params{
					"system": sys.Id,
					"start":  taken.Add(-bufferedDuplicateWindow).Format(types.DefaultDateLayout),
					"end":    taken.Add(bufferedDuplicateWindow).Format(types.DefaultDateLayout),
				},
			))
			if err != nil {
				return err
			}
			if count > 0 {
				continue
			}
			created, err := types.ParseDateTime(taken)
			if err != nil {
				return err
			}
			systemStatsRecord := core.NewRecord(systemStatsCollection)
			systemStatsRecord.Set("system", sys.Id)
			systemStatsRecord.Set("stats", sample.Stats)
			systemStatsRecord.Set("type", "1m")
			systemStatsRecord.SetRaw("created", created)
			if err := txApp.SaveNoValidate(systemStatsRecord); err != nil {
				return err
			}
			// The guest list itself isn't updated: it shows the guests as they are now.
			if guestStats := proxmox.RunningStats(sample.Proxmox); len(guestStats) > 0 {
				proxmoxStatsRecord := core.NewRecord(proxmoxStatsCollection)
				proxmoxStatsRecord.Set("system", sys.Id)
				proxmoxStatsRecord.Set("stats", guestStats)
				proxmoxStatsRecord.Set("type", "1m")
				proxmoxStatsRecord.SetRaw("created", created)
				if err := txApp.SaveNoValidate(proxmoxStatsRecord); err != nil {
					return err
				}
			}
			// Like live records, keep stopped containers out of the history.
			running := slices.DeleteFunc(slices.Clone(sample.Containers), func(c *container.Stats) bool {
				return c == nil || isStoppedContainer(c)
			})
			if len(running) == 0 {
				continue
			}
			containerStatsRecord := core.NewRecord(containerStatsCollection)
			containerStatsRecord.Set("system", sys.Id)
			containerStatsRecord.Set("stats", running)
			containerStatsRecord.Set("type", "1m")
			containerStatsRecord.SetRaw("created", created)
			if err := txApp.SaveNoValidate(containerStatsRecord); err != nil {
				return err
			}
		}
		return nil
	})
}
