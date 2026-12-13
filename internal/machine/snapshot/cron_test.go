package snapshot

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCron(t *testing.T) {
	for _, expr := range []string{"0 3 * * *", "*/15 * * * 1-5", "@daily", "@hourly", "@weekly", "@monthly"} {
		_, err := parseCron(expr, "")
		assert.NoError(t, err, expr)
	}
	for expr, want := range map[string]string{
		"":                         "required",
		"@every 1h":                "@every isn't supported",
		"0 0 3 * * *":              "expected exactly 5 fields",
		"61 * * * *":               "above maximum",
		"CRON_TZ=UTC 0 3 * * *":    "set the time zone on its own",
		"0 3 * * * extra-field-ok": "expected exactly 5 fields",
	} {
		_, err := parseCron(expr, "")
		require.Error(t, err, expr)
		assert.Contains(t, err.Error(), want, expr)
	}
	_, err := parseCron("0 3 * * *", "Mars/Olympus")
	assert.ErrorContains(t, err, "time zone")
}

func TestCronTimeZoneAndDaylightSaving(t *testing.T) {
	c, err := parseCron("0 3 * * *", "Europe/Berlin")
	require.NoError(t, err)
	// 3:00 in Berlin is 2:00 UTC in winter and 1:00 UTC in summer.
	assert.Equal(t, time.Date(2026, 12, 14, 2, 0, 0, 0, time.UTC), c.next(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)))
	assert.Equal(t, time.Date(2026, 7, 2, 1, 0, 0, 0, time.UTC), c.next(time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)))

	runs := c.nextRuns(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC), 3)
	require.Len(t, runs, 3)
	assert.Equal(t, 24*time.Hour, runs[1].Sub(runs[0]))
	assert.Equal(t, time.UTC, runs[0].Location())
}

func TestDueRun(t *testing.T) {
	c, err := parseCron("0 * * * *", "")
	require.NoError(t, err)
	at := func(h, m int) time.Time { return time.Date(2026, 12, 13, h, m, 0, 0, time.UTC) }

	_, ok, _ := dueRun(c, at(10, 0), at(10, 59))
	assert.False(t, ok, "not due before the next hour")

	due, ok, catchUp := dueRun(c, at(10, 0), at(11, 0).Add(15*time.Second))
	assert.True(t, ok)
	assert.Equal(t, at(11, 0), due)
	assert.False(t, catchUp, "a few seconds late is on time")

	// Down from 10:30 to 14:20: 11:00, 12:00, 13:00 and 14:00 were missed, and run once.
	due, ok, catchUp = dueRun(c, at(10, 0), at(14, 20))
	assert.True(t, ok)
	assert.Equal(t, at(11, 0), due)
	assert.True(t, catchUp)
	_, ok, _ = dueRun(c, at(14, 20), at(14, 59))
	assert.False(t, ok, "after the catch-up, nothing is due until 15:00")
}
