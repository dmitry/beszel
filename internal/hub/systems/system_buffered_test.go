//go:build testing

package systems

import (
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"github.com/henrygd/beszel/internal/entities/container"
	"github.com/henrygd/beszel/internal/entities/proxmox"
	"github.com/henrygd/beszel/internal/entities/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSaveBufferedSamples(t *testing.T) {
	sys, app := newTestSystemWithHub(t)

	taken := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	samples := []datedSample{
		{
			taken: taken,
			sample: &system.BufferedSample{
				Stats: system.Stats{Cpu: 12},
				Containers: []*container.Stats{
					{Name: "web", Cpu: 5},
					{Name: "old", Status: "Exited (0) 2 hours ago"},
					nil,
				},
				Proxmox: []*proxmox.Guest{
					{VMID: 100, Name: "web-vm", Type: "qemu", Status: proxmox.StatusRunning, Cpu: 7},
					nil,
				},
			},
		},
		{
			taken:  taken.Add(time.Minute),
			sample: &system.BufferedSample{Stats: system.Stats{Cpu: 34}},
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

	var guestStats []struct {
		Created types.DateTime `db:"created"`
		Stats   string         `db:"stats"`
	}
	require.NoError(t, app.DB().Select("created", "stats").From("pve_stats").
		Where(dbx.HashExp{"system": sys.Id, "type": "1m"}).All(&guestStats))
	require.Len(t, guestStats, 1, "samples without running guests add no guest record")
	assert.Equal(t, taken, guestStats[0].Created.Time())
	assert.Contains(t, guestStats[0].Stats, `"n":"web-vm"`)

	// a batch the hub saved but did not acknowledge comes again and is skipped
	require.NoError(t, sys.saveBufferedSamples(samples))
	count, err := app.CountRecords("system_stats", dbx.HashExp{"system": sys.Id, "type": "1m"})
	require.NoError(t, err)
	assert.EqualValues(t, 2, count)
}

func TestDateBufferedEntries(t *testing.T) {
	received := time.Now()
	// the agent's wall clock is 3 hours ahead
	agentTime := func(age time.Duration) int64 { return received.Add(3*time.Hour - age).UnixMilli() }
	entries := []system.BufferedEntry{
		{Seq: 1, Age: (2 * time.Minute).Milliseconds(), Sample: system.BufferedSample{Time: agentTime(2 * time.Minute)}},
		{Seq: 2, Age: time.Minute.Milliseconds(), Sample: system.BufferedSample{Time: agentTime(time.Minute)}},
		// would sit next to the live record of this poll
		{Seq: 3, Age: (5 * time.Second).Milliseconds()},
		// older than any agent keeps samples, so the age is wrong
		{Seq: 4, Age: (30 * 24 * time.Hour).Milliseconds()},
		{Seq: 5, Age: -time.Minute.Milliseconds()},
	}
	samples, clockOff := dateBufferedEntries(entries, received)
	require.Len(t, samples, 2)
	assert.True(t, samples[0].taken.Equal(received.Add(-2*time.Minute)), "dated by the hub clock")
	assert.True(t, samples[1].taken.Equal(received.Add(-time.Minute)))
	assert.InDelta(t, 3*time.Hour, clockOff, float64(time.Second))
}
