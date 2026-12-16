//go:build testing

package records_test

import (
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"github.com/henrygd/beszel/internal/records"
	"github.com/henrygd/beszel/internal/tests"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBackfillLongerRecords(t *testing.T) {
	hub, err := tests.NewTestHub(t.TempDir())
	require.NoError(t, err)
	defer hub.Cleanup()

	user, err := tests.CreateUser(hub, "backfill@example.com", "testtesttest")
	require.NoError(t, err)
	sys, err := tests.CreateRecord(hub, "systems", map[string]any{
		"name": "backfill-system", "host": "localhost", "port": "45876",
		"status": "up", "users": []string{user.Id},
	})
	require.NoError(t, err)

	// 130 one-minute samples, as if an agent buffered them during an outage
	start := time.Now().UTC().Truncate(10 * time.Minute).Add(-4 * time.Hour)
	for i := 1; i <= 130; i++ {
		created, err := types.ParseDateTime(start.Add(time.Duration(i) * time.Minute))
		require.NoError(t, err)
		for collectionName, stats := range map[string]string{
			"system_stats":    `{"cpu":10}`,
			"container_stats": `[{"n":"web","c":10}]`,
		} {
			collection, err := hub.FindCachedCollectionByNameOrId(collectionName)
			require.NoError(t, err)
			record := core.NewRecord(collection)
			record.Set("system", sys.Id)
			record.Set("type", "1m")
			record.Set("stats", stats)
			record.SetRaw("created", created)
			require.NoError(t, hub.SaveNoValidate(record))
		}
	}

	count := func(collection, recordType string) int {
		n, err := hub.CountRecords(collection, dbx.HashExp{"system": sys.Id, "type": recordType})
		require.NoError(t, err)
		return int(n)
	}

	rm := records.NewRecordManager(hub)
	require.NoError(t, rm.BackfillLongerRecords(sys.Id, start.Add(time.Minute), time.Now()))

	for _, collection := range []string{"system_stats", "container_stats"} {
		// a 10m record for every full 10 minutes, then the job's other tiers
		assert.Equal(t, 13, count(collection, "10m"), collection)
		assert.Equal(t, 6, count(collection, "20m"), collection)
		assert.Equal(t, 1, count(collection, "120m"), collection)
		assert.Equal(t, 0, count(collection, "480m"), collection)
	}

	// records are dated at the replayed tick, not at backfill time
	var first struct {
		Created types.DateTime `db:"created"`
	}
	require.NoError(t, hub.DB().Select("created").From("system_stats").
		Where(dbx.HashExp{"system": sys.Id, "type": "10m"}).OrderBy("created").Limit(1).One(&first))
	assert.Equal(t, start.Add(10*time.Minute), first.Created.Time())

	// running again does not duplicate anything
	require.NoError(t, rm.BackfillLongerRecords(sys.Id, start.Add(time.Minute), time.Now()))
	assert.Equal(t, 13, count("system_stats", "10m"))
	assert.Equal(t, 6, count("system_stats", "20m"))
	assert.Equal(t, 1, count("system_stats", "120m"))
}
