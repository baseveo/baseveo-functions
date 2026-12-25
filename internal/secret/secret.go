// Package secret encrypts what the database keeps for functions, so that neither the database nor
// its backups reveal it.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrUnknownKey means that the key which encrypted a value is not configured.
var ErrUnknownKey = errors.New("the key that encrypted this value is not in FUNCTIONS_ENCRYPTION_KEYS")

// Keys encrypt with the first key, and read with all of them.
type Keys struct {
	active string
	byID   map[string]derived
}

type derived struct {
	aead        cipher.AEAD
	fingerprint []byte
}

var validID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ParseKeys reads "id:base64,id:base64", each key of 32 bytes. Its errors never quote a key.
func ParseKeys(text string) (*Keys, error) {
	keys := &Keys{byID: map[string]derived{}}
	for index, item := range strings.Split(text, ",") {
		id, encoded, _ := strings.Cut(strings.TrimSpace(item), ":")
		value, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(value) != 32 || !validID.MatchString(id) {
			return nil, fmt.Errorf("item %d must be written id:key, the key being 32 bytes in base64 (openssl rand -base64 32)", index+1)
		}
		if _, twice := keys.byID[id]; twice {
			return nil, fmt.Errorf("the identifier %s is there twice", id)
		}
		// One key for each use.
		encryption, err := hkdf.Key(sha256.New, value, nil, "baseveo-functions encryption", 32)
		if err != nil {
			return nil, err
		}
		fingerprint, err := hkdf.Key(sha256.New, value, nil, "baseveo-functions fingerprint", 32)
		if err != nil {
			return nil, err
		}
		block, err := aes.NewCipher(encryption)
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCMWithRandomNonce(block)
		if err != nil {
			return nil, err
		}
		if index == 0 {
			keys.active = id
		}
		keys.byID[id] = derived{aead, fingerprint}
	}
	return keys, nil
}

// Active names the key that Seal uses.
func (keys *Keys) Active() string { return keys.active }

// Seal encrypts value for one place, such as a secret of a function. It cannot be read as if it
// were from another place.
func (keys *Keys) Seal(value []byte, place ...string) (keyID string, sealed []byte) {
	return keys.active, keys.byID[keys.active].aead.Seal(nil, nil, value, about(keys.active, place)) //nolint:gosec // G407: this AEAD draws its own nonce.
}

// Open reads a value that Seal made for the same place.
func (keys *Keys) Open(keyID string, sealed []byte, place ...string) ([]byte, error) {
	key, found := keys.byID[keyID]
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrUnknownKey, keyID)
	}
	value, err := key.aead.Open(nil, nil, sealed, about(keyID, place))
	if err != nil {
		return nil, errors.New("this value was changed, moved, or encrypted with another key of the same name")
	}
	return value, nil
}

// Fingerprint tells whether two secrets are the same, and nothing to who does not have the key.
func (keys *Keys) Fingerprint(value []byte, place ...string) string {
	mac := hmac.New(sha256.New, keys.byID[keys.active].fingerprint)
	mac.Write(about("", place))
	mac.Write(value)
	return hex.EncodeToString(mac.Sum(nil)[:8])
}

// GatewayKey is what the calls of functions to the gateway carry. The gateway computes the same
// value from the secret the two share, so there is nothing more to configure.
func GatewayKey(gatewaySecret string) string {
	mac := hmac.New(sha256.New, []byte(gatewaySecret))
	mac.Write([]byte("baseveo calls from functions"))
	return hex.EncodeToString(mac.Sum(nil))
}

// about writes a place without ambiguity: the length of each part comes first.
func about(keyID string, place []string) []byte {
	var text strings.Builder
	for _, part := range append([]string{keyID}, place...) {
		fmt.Fprintf(&text, "%d:%s", len(part), part)
	}
	return []byte(text.String())
}

// NewID returns an identifier nobody can guess.
func NewID() string { return strings.ToLower(rand.Text()) }

// Has tells whether the key id is configured.
func (keys *Keys) Has(id string) bool {
	_, found := keys.byID[id]
	return found
}
