package stats

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := OpenDB(filepath.Join(t.TempDir(), DBFileName))
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

var (
	machineEntity = Entity{Kind: KindMachine, ID: MachineEntityID}
	webEntity     = Entity{Kind: KindContainer, ID: "c1", Name: "web-1", ServiceID: "s1", ServiceName: "web"}
	dbEntity      = Entity{Kind: KindContainer, ID: "c2", Name: "db-1", ServiceID: "s2", ServiceName: "db"}
)

func snapshotAt(ts int64, samples ...EntitySample) Snapshot {
	return Snapshot{Time: time.Unix(ts, 0), Samples: samples}
}

func TestDBWriteQuery(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	require.NoError(t, db.Write(ctx, snapshotAt(600,
		EntitySample{Entity: machineEntity, Values: Values{CPUCount: 2, MemUsed: 100}},
		EntitySample{Entity: webEntity, Values: Values{MemUsed: 10}},
		EntitySample{Entity: dbEntity, Values: Values{MemUsed: 20}},
	)))
	require.NoError(t, db.Write(ctx, snapshotAt(615,
		EntitySample{Entity: machineEntity, Values: Values{CPUCount: 2, MemUsed: 110, CPUUsed: 0.5}},
		EntitySample{Entity: webEntity, Values: Values{MemUsed: 12, CPUUsed: math.NaN()}},
	)))

	all, err := db.Query(ctx, Query{Start: time.Unix(0, 0), End: time.Unix(1000, 0), Resolution: ResolutionSamples})
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.Equal(t, []string{"c1", "c2", MachineEntityID}, []string{all[0].Entity.ID, all[1].Entity.ID, all[2].Entity.ID})
	assert.Equal(t, webEntity, all[0].Entity)
	assert.Len(t, all[0].Columns, len(Metrics))

	q := Query{
		Start: time.Unix(0, 0), End: time.Unix(1000, 0), Resolution: ResolutionSamples,
		EntityIDs: []string{MachineEntityID}, Metrics: []string{MemUsed, CPUUsed},
	}
	m, err := db.Query(ctx, q)
	require.NoError(t, err)
	require.Len(t, m, 1)
	assert.Equal(t, []int64{600, 615}, m[0].Times)
	assert.Equal(t, Column{Metric: MemUsed, Values: []float64{100, 110}}, m[0].Columns[0])
	// A missing value is NaN.
	assert.True(t, math.IsNaN(m[0].Columns[1].Values[0]))
	assert.Equal(t, 0.5, m[0].Columns[1].Values[1])

	// By service, and the time range is inclusive.
	q = Query{Start: time.Unix(615, 0), End: time.Unix(615, 0), Resolution: ResolutionSamples,
		ServiceIDs: []string{"s1"}, Metrics: []string{MemUsed, CPUUsed}}
	web, err := db.Query(ctx, q)
	require.NoError(t, err)
	require.Len(t, web, 1)
	assert.Equal(t, "c1", web[0].Entity.ID)
	assert.Equal(t, []float64{12}, web[0].Columns[0].Values)
	// A NaN value is stored as missing.
	assert.True(t, math.IsNaN(web[0].Columns[1].Values[0]))

	_, err = db.Query(ctx, Query{Start: time.Unix(0, 0), End: time.Unix(1000, 0), Metrics: []string{"bogus"}})
	assert.ErrorContains(t, err, "unknown metric")
}

func TestDBRollupTrim(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// Two minutes of samples, starting at 600 (a minute boundary), and one in the current minute.
	for i, v := range []float64{1, 3, 2, 6, 10, 20, 30, 40, 99} {
		require.NoError(t, db.Write(ctx, snapshotAt(600+int64(i)*15,
			EntitySample{Entity: webEntity, Values: Values{CPUUsed: v, MemLimit: 512}})))
	}
	// Now is 15 s into minute 720.
	require.NoError(t, db.Rollup(ctx, time.Unix(735, 0)))

	q := Query{Start: time.Unix(0, 0), End: time.Unix(10_000, 0), Resolution: ResolutionMinutes,
		Metrics: []string{CPUUsed, MemUsed, MemLimit}}
	got, err := db.Query(ctx, q)
	require.NoError(t, err)
	require.Len(t, got, 1)
	// Only the completed minutes 600 and 660.
	assert.Equal(t, []int64{600, 660}, got[0].Times)
	assert.Equal(t, []float64{3, 25}, got[0].Columns[0].Values)
	assert.Equal(t, []float64{6, 40}, got[0].Columns[0].Max)
	assert.True(t, math.IsNaN(got[0].Columns[1].Values[0]))
	// A limit doesn't change within a minute, so it has no maximum.
	assert.Equal(t, Column{Metric: MemLimit, Values: []float64{512, 512}}, got[0].Columns[2])

	// Rolling up again after the next minute adds it, and recomputing the earlier ones changes nothing.
	require.NoError(t, db.Rollup(ctx, time.Unix(790, 0)))
	got, err = db.Query(ctx, q)
	require.NoError(t, err)
	assert.Equal(t, []int64{600, 660, 720}, got[0].Times)
	assert.Equal(t, []float64{3, 25, 99}, got[0].Columns[0].Values)

	// Samples older than 1 hour and minutes older than 1 day go.
	now := time.Unix(720+3600, 0)
	require.NoError(t, db.Trim(ctx, Retention{Samples: time.Hour, Minutes: day}, now))
	samples, err := db.Query(ctx, Query{Start: time.Unix(0, 0), End: now, Resolution: ResolutionSamples})
	require.NoError(t, err)
	require.Len(t, samples, 1)
	assert.Equal(t, []int64{720}, samples[0].Times)
	got, err = db.Query(ctx, q)
	require.NoError(t, err)
	assert.Len(t, got[0].Times, 3)

	// Once the minutes are gone too, so is the entity.
	later := time.Unix(720+day.Milliseconds()/1000+1, 0)
	require.NoError(t, db.Trim(ctx, Retention{Samples: time.Hour, Minutes: day}, later))
	var entities int
	require.NoError(t, db.db.Get(&entities, "SELECT count(*) FROM entities"))
	assert.Zero(t, entities)
}

func TestDBRecreatedOnOtherVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), DBFileName)
	db, err := OpenDB(path)
	require.NoError(t, err)
	ctx := context.Background()
	require.NoError(t, db.Write(ctx, snapshotAt(600, EntitySample{Entity: machineEntity, Values: Values{MemUsed: 1}})))
	_, err = db.db.Exec("PRAGMA user_version = 999")
	require.NoError(t, err)
	require.NoError(t, db.Close())

	db, err = OpenDB(path)
	require.NoError(t, err)
	defer db.Close()
	got, err := db.Query(ctx, Query{Start: time.Unix(0, 0), End: time.Unix(1000, 0), Resolution: ResolutionSamples})
	require.NoError(t, err)
	assert.Empty(t, got)

	// The same version keeps the history.
	require.NoError(t, db.Write(ctx, snapshotAt(600, EntitySample{Entity: machineEntity, Values: Values{MemUsed: 1}})))
	require.NoError(t, db.Close())
	db, err = OpenDB(path)
	require.NoError(t, err)
	got, err = db.Query(ctx, Query{Start: time.Unix(0, 0), End: time.Unix(1000, 0), Resolution: ResolutionSamples})
	require.NoError(t, err)
	assert.Len(t, got, 1)
}
