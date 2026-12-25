package functions_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-functions/internal/config"
	"github.com/baseveo/baseveo-functions/internal/functions"
)

func TestCheckSettings(t *testing.T) {
	for content, want := range map[string]string{
		`{}`: "",
		`{"access":"public","tcp":["db.example.com:5432"],"schedules":[{"cron":"0 7 * * *","timezone":"Europe/Paris"}]}`: "",
		`{"acces":"public"}`:               `unknown field "acces"`,
		`{"access":"everyone"}`:            "access: unknown value",
		`{"schedules":[{"cron":"often"}]}`: "schedules",
		`{"memory_mib":100000}`:            "memory_mib: must be between",
		`{} {}`:                            "nothing after it",
		`access = "public"`:                "not the settings of a function",
	} {
		t.Run(content, func(t *testing.T) {
			err := functions.CheckSettings([]byte(content), config.DefaultMaximums)

			if want == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), want)
		})
	}
}
