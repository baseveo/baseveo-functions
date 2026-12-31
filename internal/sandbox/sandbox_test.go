package sandbox

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-functions/internal/functions"
)

func TestTheOutputOfACallEndsAtItsMark(t *testing.T) {
	output := &output{}
	_, _ = output.Write([]byte("one\n"))
	marked := output.expectEnd()
	_, _ = output.Write([]byte("two\n\x00"))
	select {
	case <-marked:
		t.Fatal("the mark is not whole yet")
	default:
	}
	_, _ = output.Write([]byte("\n"))
	<-marked
	assert.Equal(t, "one\ntwo", output.take())
	assert.Empty(t, output.take(), "the next call starts with nothing")
}

func TestTheOutputIsBoundedAndCanBeStored(t *testing.T) {
	output := &output{}
	marked := output.expectEnd()
	for range 100 {
		_, _ = output.Write(bytes.Repeat([]byte("\xff"), 32<<10))
	}
	_, _ = output.Write(endMark)
	<-marked
	kept := output.take()
	assert.Contains(t, kept, "was cut")
	assert.Less(t, len(kept), 4*maximumOutput)
	_, _ = output.Write([]byte("a\x00b"))
	assert.Equal(t, "ab", output.take())
}

func TestAnAnswerCannotSpeakForThePlatform(t *testing.T) {
	header := http.Header{}
	for _, name := range []string{"Set-Cookie", "Access-Control-Allow-Origin", "Baseveo-Function-Version", "X-Baseveo-Role", "Connection", "Upgrade", "X-Request-Id", "Content-Type", "Location"} {
		header.Set(name, "x")
	}
	cleanAnswer(header, false)
	assert.Equal(t, http.Header{"Content-Type": {"x"}, "Location": {"x"}}, header)
}

func TestTwoPortsOfOneHostShareItsAddress(t *testing.T) {
	hosts, addresses := localAddresses([]string{"db.example.com:5432", "mail.example.com:587", "DB.example.com:6543"})
	assert.Equal(t, "127.0.0.1 localhost\n127.0.1.1 db.example.com\n127.0.1.2 mail.example.com\n", hosts)
	assert.Equal(t, []string{"127.0.1.1:5432", "127.0.1.2:587", "127.0.1.1:6543"}, addresses)
}

func TestTheCodeOfAVersionStaysInItsFolder(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "code")
	require.NoError(t, writeCode(folder, Code{Bundle: []byte("a"), Assets: map[string][]byte{"mail/hello.html": []byte("b")}}))
	content, err := os.ReadFile(filepath.Join(folder, "assets/mail/hello.html")) //nolint:gosec // G304: a temporary folder.
	require.NoError(t, err)
	assert.Equal(t, "b", string(content))
	assert.Error(t, writeCode(folder, Code{Assets: map[string][]byte{"../../index.js": []byte("b")}}))
}

func TestASandboxHasNoNetworkNoRightAndReadsOnlyItsOwn(t *testing.T) {
	content, err := specification("/run/calls/a-1", "/run/calls/code", functions.Settings{Context: "process", MemoryMiB: 256}, nil, map[string]string{"KEY": "value"})
	require.NoError(t, err)
	var parsed struct {
		Root    struct{ Readonly bool }
		Process struct {
			Args            []string
			Env             []string
			Cwd             string
			Capabilities    map[string]any
			NoNewPrivileges bool
		}
		Mounts []struct {
			Destination string
			Type        string
			Options     []string
		}
		Linux struct{ Namespaces []struct{ Type string } }
	}
	require.NoError(t, json.Unmarshal(content, &parsed))
	assert.True(t, parsed.Root.Readonly)
	assert.True(t, parsed.Process.NoNewPrivileges)
	assert.Empty(t, parsed.Process.Capabilities)
	assert.Contains(t, parsed.Process.Env, "KEY=value")
	assert.Contains(t, parsed.Process.Args, "--allow-env")
	assert.Equal(t, "/function", parsed.Process.Cwd, "a function reads ./assets/")
	for _, argument := range parsed.Process.Args {
		assert.NotContains(t, argument, "value", "a command line can be read by others")
		assert.False(t, strings.HasPrefix(argument, "--allow-run") || strings.HasPrefix(argument, "--allow-ffi") || argument == "--allow-all")
	}
	types := []string{}
	for _, namespace := range parsed.Linux.Namespaces {
		types = append(types, namespace.Type)
	}
	assert.ElementsMatch(t, []string{"pid", "network", "ipc", "uts", "mount"}, types)
	for _, mount := range parsed.Mounts {
		if mount.Type == "bind" {
			assert.Contains(t, mount.Options, "ro", "%s: nothing of the host can be written", mount.Destination)
		}
	}
}
