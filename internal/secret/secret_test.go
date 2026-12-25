package secret

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func key(letter string) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(letter, 32)))
}

func parse(t *testing.T, text string) *Keys {
	t.Helper()
	keys, err := ParseKeys(text)
	require.NoError(t, err)
	return keys
}

func TestAnEarlierKeyStillReads(t *testing.T) {
	id, sealed := parse(t, "one:"+key("a")).Seal([]byte("value"), "send", "KEY")
	both := parse(t, "two:"+key("b")+", one:"+key("a"))
	value, err := both.Open(id, sealed, "send", "KEY")
	require.NoError(t, err)
	assert.Equal(t, "value", string(value))
	assert.Equal(t, "two", both.Active())
}

func TestAValueIsOnlyReadFromItsPlace(t *testing.T) {
	keys := parse(t, "one:"+key("a")+",two:"+key("a"))
	id, sealed := keys.Seal([]byte("value"), "send", "KEY")
	assert.NotContains(t, string(sealed), "value")
	for name, open := range map[string]func() ([]byte, error){
		"another function":     func() ([]byte, error) { return keys.Open(id, sealed, "other", "KEY") },
		"another name":         func() ([]byte, error) { return keys.Open(id, sealed, "send", "OTHER") },
		"parts joined anew":    func() ([]byte, error) { return keys.Open(id, sealed, "sendK", "EY") },
		"another key's name":   func() ([]byte, error) { return keys.Open("two", sealed, "send", "KEY") },
		"another key's value":  func() ([]byte, error) { return parse(t, "one:"+key("c")).Open(id, sealed, "send", "KEY") },
		"a value that changed": func() ([]byte, error) { return keys.Open(id, append([]byte{0}, sealed...), "send", "KEY") },
	} {
		_, err := open()
		require.Error(t, err, name)
	}
	_, err := keys.Open("gone", sealed, "send", "KEY")
	assert.ErrorIs(t, err, ErrUnknownKey)
}

func TestFingerprintsTellSameValuesOfOnePlace(t *testing.T) {
	keys := parse(t, "one:"+key("a"))
	first := keys.Fingerprint([]byte("value"), "send")
	assert.Equal(t, first, keys.Fingerprint([]byte("value"), "send"))
	assert.NotEqual(t, keys.Fingerprint([]byte("value"), "send"), keys.Fingerprint([]byte("value"), "other"))
	assert.NotEqual(t, keys.Fingerprint([]byte("value")), parse(t, "one:"+key("b")).Fingerprint([]byte("value")))
}

func TestRefusesBadKeysWithoutQuotingThem(t *testing.T) {
	short := base64.StdEncoding.EncodeToString([]byte("too short"))
	for _, text := range []string{"", "one", "one:" + short, key("a"), "One:" + key("a"), "one:" + key("a") + ",one:" + key("b"), "one:" + key("a") + ","} {
		_, err := ParseKeys(text)
		require.Error(t, err, text)
		assert.NotContains(t, err.Error(), short)
		assert.NotContains(t, err.Error(), key("a"))
	}
}
