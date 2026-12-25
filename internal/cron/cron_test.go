package cron

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func at(t *testing.T, text string) time.Time {
	t.Helper()
	moment, err := time.Parse("2006-01-02 15:04", text)
	require.NoError(t, err)
	return moment
}

func TestMatchesTheMinutesTheExpressionNames(t *testing.T) {
	for _, test := range []struct {
		expression, moment string
		matches            bool
	}{
		{"* * * * *", "2026-12-25 10:07", true},
		{"*/5 * * * *", "2026-12-25 10:05", true},
		{"*/5 * * * *", "2026-12-25 10:07", false},
		{"10/20 * * * *", "2026-12-25 10:50", true},
		{"0 8-18/2 * * mon-fri", "2026-12-25 10:00", true},
		{"0 8-18/2 * * mon-fri", "2026-12-25 11:00", false},
		{"0 8 * * sat,sun", "2026-12-25 08:00", false},
		{"0 8 * dec *", "2026-12-25 08:00", true},
		{"0 8 * * 7", "2026-12-27 08:00", true},
		{"0 8 * * 0", "2026-12-27 08:00", true},
		// Both days restricted: one is enough.
		{"0 8 1 * fri", "2026-12-25 08:00", true},
		{"0 8 25 * mon", "2026-12-25 08:00", true},
		{"0 8 24 * mon", "2026-12-25 08:00", false},
		{"0 8 24 * *", "2026-12-25 08:00", false},
	} {
		schedule, err := Parse(test.expression)
		require.NoError(t, err, test.expression)
		assert.Equal(t, test.matches, schedule.Matches(at(t, test.moment)), "%s at %s", test.expression, test.moment)
	}
}

func TestRefusesWhatIsNotASchedule(t *testing.T) {
	for _, expression := range []string{"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "* * * * 8", "*/0 * * * *", "5-1 * * * *", "a * * * *", "-1 * * * *", "0 0 31 2 *", "@daily"} {
		_, err := Parse(expression)
		assert.Error(t, err, expression)
	}
}

func TestSeveralMissedMinutesAreOneCall(t *testing.T) {
	schedule, err := Parse("*/5 * * * *")
	require.NoError(t, err)
	due, found := schedule.Due(at(t, "2026-12-25 10:00"), at(t, "2026-12-25 10:17"), time.UTC)
	assert.True(t, found)
	assert.Equal(t, at(t, "2026-12-25 10:15"), due)
	_, found = schedule.Due(at(t, "2026-12-25 10:15"), at(t, "2026-12-25 10:17"), time.UTC)
	assert.False(t, found, "the minute already seen is not due again")
}

func TestAnHourNamedByTheScheduleComesOnceWhenClocksGoBack(t *testing.T) {
	paris, err := time.LoadLocation("Europe/Paris")
	require.NoError(t, err)
	schedule, err := Parse("30 2 * * *")
	require.NoError(t, err)
	// On 25 October 2026, 2:30 is at 0:30 and at 1:30 UTC.
	_, first := schedule.Due(at(t, "2026-10-25 00:29"), at(t, "2026-10-25 00:30"), paris)
	_, second := schedule.Due(at(t, "2026-10-25 01:29"), at(t, "2026-10-25 01:30"), paris)
	assert.True(t, first)
	assert.False(t, second)
}
