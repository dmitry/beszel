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
	"github.com/henrygd/beszel/internal/entities/system"
	"github.com/henrygd/beszel/internal/records"
)

// maxBufferedBatches limits one catch-up to about four days of samples.
// Anything left is fetched after the next poll.
const maxBufferedBatches = 50

// bufferedDuplicateWindow is how close a stored 1m record must be to a sample
// for the sample to count as already stored. The agent only buffers after the
// hub has been silent for 90 seconds, so live records are never this close.
const bufferedDuplicateWindow = 30 * time.Second

// fetchBufferedData stores the samples the agent collected while the hub could
// not reach it, then creates the longer records for that time.
func (sys *System) fetchBufferedData() {
	logger := sys.manager.hub.Logger()
	var ack, from int64
	for range maxBufferedBatches {
		ctx, cancel := context.WithTimeout(sys.ctx, 30*time.Second)
		var samples []system.BufferedSample
		err := sys.request(ctx, common.GetBufferedData, common.BufferedDataRequest{Ack: ack}, &samples)
		cancel()
		if err != nil {
			logger.Warn("Error fetching buffered data", "system", sys.Id, "err", err)
			break
		}
		if len(samples) == 0 {
			break
		}
		if err := sys.saveBufferedSamples(samples); err != nil {
			logger.Error("Error saving buffered data", "system", sys.Id, "err", err)
			break
		}
		if from == 0 {
			from = samples[0].Time
		}
		ack = samples[len(samples)-1].Time
	}
	if from == 0 {
		return
	}
	logger.Info("Saved buffered data", "system", sys.Id, "from", time.UnixMilli(from).UTC(), "to", time.UnixMilli(ack).UTC())
	if err := records.NewRecordManager(sys.manager.hub).BackfillLongerRecords(sys.Id, time.UnixMilli(from), time.Now()); err != nil {
		logger.Error("Error creating longer records for buffered data", "system", sys.Id, "err", err)
	}
}

// saveBufferedSamples stores buffered samples as 1m system and container
// records at the time they were taken, skipping samples already stored.
func (sys *System) saveBufferedSamples(samples []system.BufferedSample) error {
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
		for i := range samples {
			sample := &samples[i]
			taken := time.UnixMilli(sample.Time).UTC()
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
