//go:build testing

package systems

import (
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"github.com/henrygd/beszel/internal/entities/container"
	"github.com/henrygd/beszel/internal/entities/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSaveBufferedSamples(t *testing.T) {
	sys, app := newTestSystemWithHub(t)

	taken := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	samples := []system.BufferedSample{
		{
			Time:  taken.UnixMilli(),
			Stats: system.Stats{Cpu: 12},
			Containers: []*container.Stats{
				{Name: "web", Cpu: 5},
				{Name: "old", Status: "Exited (0) 2 hours ago"},
				nil,
			},
		},
		{
			Time:  taken.Add(time.Minute).UnixMilli(),
			Stats: system.Stats{Cpu: 34},
		},
	}
	require.NoError(t, sys.saveBufferedSamples(samples))

	var stored []struct {
		Created types.DateTime `db:"created"`
		Stats   string         `db:"stats"`
	}
	require.NoError(t, app.DB().Select("created", "stats").From("system_stats").
		Where(dbx.HashExp{"system": sys.Id, "type": "1m"}).OrderBy("created").All(&stored))
	require.Len(t, stored, 2)
	assert.Equal(t, taken, stored[0].Created.Time(), "dated when the agent took the sample")
	assert.Contains(t, stored[0].Stats, `"cpu":12`)
	assert.Contains(t, stored[1].Stats, `"cpu":34`)

	var containerStats []struct {
		Stats string `db:"stats"`
	}
	require.NoError(t, app.DB().Select("stats").From("container_stats").
		Where(dbx.HashExp{"system": sys.Id, "type": "1m"}).All(&containerStats))
	require.Len(t, containerStats, 1, "samples without running containers add no container record")
	assert.Contains(t, containerStats[0].Stats, `"n":"web"`)
	assert.NotContains(t, containerStats[0].Stats, `"n":"old"`)

	// a batch the hub saved but did not acknowledge comes again and is skipped
	require.NoError(t, sys.saveBufferedSamples(samples))
	count, err := app.CountRecords("system_stats", dbx.HashExp{"system": sys.Id, "type": "1m"})
	require.NoError(t, err)
	assert.EqualValues(t, 2, count)
}
