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

const day = 24 * time.Hour

func TestRetentionDefaults(t *testing.T) {
	records.ResetRetention()
	t.Cleanup(records.ResetRetention)
	want := []time.Duration{time.Hour, 12 * time.Hour, day, 7 * day, 30 * day, 5 * 365 * day}
	for i, recordType := range records.RecordTypes {
		assert.Equal(t, want[i], records.Retention(recordType), recordType)
	}
}

func TestRetentionSettings(t *testing.T) {
	t.Setenv("RETENTION_1M", "7d")
	t.Setenv("RETENTION_10M", "1h")   // shorter than the default: ignored
	t.Setenv("RETENTION_20M", "soon") // invalid: ignored
	t.Setenv("BESZEL_HUB_RETENTION_120M", "2w")
	t.Setenv("RETENTION_480M", "2160h")
	t.Setenv("RETENTION_24H", "10y")
	records.ResetRetention()
	t.Cleanup(records.ResetRetention)

	assert.Equal(t, 7*day, records.Retention("1m"))
	assert.Equal(t, 12*time.Hour, records.Retention("10m"))
	assert.Equal(t, day, records.Retention("20m"))
	assert.Equal(t, 14*day, records.Retention("120m"))
	assert.Equal(t, 90*day, records.Retention("480m"))
	assert.Equal(t, 10*365*day, records.Retention("24h"))
}

func TestDeleteOldRecordsUsesRetention(t *testing.T) {
	hub, err := tests.NewTestHub(t.TempDir())
	require.NoError(t, err)
	defer hub.Cleanup()

	user, err := tests.CreateUser(hub, "retention@example.com", "testtesttest")
	require.NoError(t, err)
	sys, err := tests.CreateRecord(hub, "systems", map[string]any{
		"name": "retention-system", "host": "localhost", "port": "45876",
		"status": "up", "users": []string{user.Id},
	})
	require.NoError(t, err)

	collection, err := hub.FindCachedCollectionByNameOrId("system_stats")
	require.NoError(t, err)
	created, err := types.ParseDateTime(time.Now().UTC().Add(-2 * day))
	require.NoError(t, err)
	record := core.NewRecord(collection)
	record.Set("system", sys.Id)
	record.Set("type", "1m")
	record.Set("stats", `{"cpu":10}`)
	record.SetRaw("created", created)
	require.NoError(t, hub.SaveNoValidate(record))

	count := func() int64 {
		n, err := hub.CountRecords("system_stats", dbx.HashExp{"system": sys.Id, "type": "1m"})
		require.NoError(t, err)
		return n
	}

	// kept while 1m records are kept for a week
	t.Setenv("RETENTION_1M", "7d")
	records.ResetRetention()
	t.Cleanup(records.ResetRetention)
	require.NoError(t, records.DeleteOldSystemStats(hub))
	assert.EqualValues(t, 1, count())

	// deleted with the default of one hour
	t.Setenv("RETENTION_1M", "")
	records.ResetRetention()
	require.NoError(t, records.DeleteOldSystemStats(hub))
	assert.EqualValues(t, 0, count())
}
