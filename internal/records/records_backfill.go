package records

import (
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// rollupInterval is how often the hub runs CreateLongerRecords ("*/10 * * * *").
const rollupInterval = 10 * time.Minute

// backfillTickSlack covers records the rollup job creates a moment after its tick.
const backfillTickSlack = 30 * time.Second

// BackfillLongerRecords creates the longer system, container and Proxmox records that a
// system missed between from and to, after the hub stored 1m records the agent
// buffered while it was unreachable. It replays the rollup job at each of its
// ticks in that range, with the same rules, but only for this system, and only
// where the job has not already made a record.
func (rm *RecordManager) BackfillLongerRecords(systemId string, from, to time.Time) error {
	tiers := longerRecordTiers()
	return rm.app.RunInTransaction(func(txApp core.App) error {
		var collections []*core.Collection
		for _, name := range []string{"system_stats", "container_stats", "pve_stats"} {
			collection, err := txApp.FindCachedCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			collections = append(collections, collection)
		}
		db := txApp.DB()
		for tick := from.UTC().Truncate(rollupInterval).Add(rollupInterval); !tick.After(to); tick = tick.Add(rollupInterval) {
			end := tick.Add(backfillTickSlack).Format(types.DefaultDateLayout)
			for _, tier := range tiers {
				for _, collection := range collections {
					count, err := txApp.CountRecords(collection.Id, dbx.NewExp(
						"system = {:system} AND type = {:type} AND created > {:start} AND created <= {:end}",
						dbx.Params{
							"system": systemId,
							"type":   tier.longerType,
							"start":  tick.Add(tier.longerTimeDuration + time.Minute).Format(types.DefaultDateLayout),
							"end":    end,
						},
					))
					if err != nil {
						return err
					}
					if count > 0 {
						continue
					}
					var shorterRecords []StatsRecord
					err = db.Select("stats").From(collection.Name).Where(dbx.NewExp(
						"system = {:system} AND type = {:type} AND created > {:start} AND created <= {:end}",
						dbx.Params{
							"system": systemId,
							"type":   tier.shorterType,
							"start":  tier.shorterRecordCutoff(tick).Format(types.DefaultDateLayout),
							"end":    end,
						},
					)).OrderBy("created").All(&shorterRecords)
					if err != nil {
						return err
					}
					if len(shorterRecords) < tier.minShorterRecords {
						continue
					}
					longerRecord := core.NewRecord(collection)
					longerRecord.Set("system", systemId)
					longerRecord.Set("type", tier.longerType)
					switch collection.Name {
					case "system_stats":
						longerRecord.Set("stats", AverageSystemStats(shorterRecords))
					case "container_stats":
						longerRecord.Set("stats", AverageContainerStats(shorterRecords))
					case "pve_stats":
						longerRecord.Set("stats", AverageProxmoxStats(shorterRecords))
					}
					created, err := types.ParseDateTime(tick)
					if err != nil {
						return err
					}
					longerRecord.SetRaw("created", created)
					if err := txApp.SaveNoValidate(longerRecord); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
}
