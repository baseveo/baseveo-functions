package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/baseveo/baseveo-functions/internal/functions"
	"github.com/baseveo/baseveo-functions/internal/postgres"
	"github.com/baseveo/baseveo-functions/internal/sandbox"
)

const (
	// maximumUpload is the size of a version, its code, sources and files together.
	maximumUpload = 20 << 20
	maximumFiles  = 1000
	maximumSecret = 32 << 10
)

// Upload is a version as the CLI and Studio send it.
type Upload struct {
	Settings functions.Settings `json:"settings"`
	// Bundle is one JavaScript module, with everything it imports.
	Bundle string `json:"bundle"`
	// TypeScript tells that Bundle is a source without imports, sent as it was written.
	TypeScript bool `json:"typescript"`
	// Sources are kept to be read again, and never run.
	Sources map[string]string `json:"sources"`
	// Assets are the files the function reads under ./assets/, in base64.
	Assets map[string][]byte `json:"assets"`
}

// Deploy checks an upload, starts it once, then makes it the active version. When a step fails,
// the active version stays.
func (service *Service) Deploy(ctx context.Context, name string, upload Upload, expected postgres.Expected) (int, error) {
	number, err := service.deploy(ctx, name, upload, expected)
	service.Metrics.deployed(err)
	if err != nil {
		return 0, err
	}
	return number, service.Refresh(ctx)
}

func (service *Service) deploy(ctx context.Context, name string, upload Upload, expected postgres.Expected) (int, error) {
	checked, err := service.check(name, upload)
	if err != nil {
		return 0, err
	}
	// Its secrets of today, or none for a function that does not exist yet.
	values, err := service.environment(ctx, name)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", sandbox.ErrUnavailable, err)
	}
	if err := service.runner.Try(ctx, sandbox.Target{Function: name, Settings: checked.Settings}, code(checked), values); err != nil {
		return 0, err
	}
	return service.store.Deploy(ctx, name, checked, expected)
}

func (service *Service) check(name string, upload Upload) (postgres.Upload, error) {
	if !functions.ValidName(name) {
		return postgres.Upload{}, &functions.InvalidError{Parameter: "name", Message: "a name has lowercase letters, digits and hyphens, starts with a letter, and is not admin or executions"}
	}
	settings, err := upload.Settings.Complete(service.settings.Maximums)
	if err != nil {
		return postgres.Upload{}, err
	}
	if strings.TrimSpace(upload.Bundle) == "" {
		return postgres.Upload{}, &functions.InvalidError{Parameter: "bundle", Message: "there is no code"}
	}
	size := len(upload.Bundle)
	names := make([]string, 0, len(upload.Sources)+len(upload.Assets))
	for file, content := range upload.Sources {
		names, size = append(names, file), size+len(content)
		if strings.ContainsRune(content, 0) {
			return postgres.Upload{}, &functions.InvalidError{Parameter: "sources", Message: file + " is not a text"}
		}
	}
	for file, content := range upload.Assets {
		names, size = append(names, file), size+len(content)
	}
	if len(names) > maximumFiles || size > maximumUpload {
		return postgres.Upload{}, &functions.InvalidError{Parameter: "bundle", Message: fmt.Sprintf("a version holds at most %d files and %d MiB", maximumFiles, maximumUpload>>20)}
	}
	for _, file := range names {
		if !validFile(file) {
			return postgres.Upload{}, &functions.InvalidError{Parameter: "sources", Message: fmt.Sprintf("%q is not a relative path", file)}
		}
	}
	checked := postgres.Upload{
		Settings: settings, Bundle: []byte(upload.Bundle), TypeScript: upload.TypeScript,
		Sources: upload.Sources, Assets: upload.Assets, Size: size,
	}
	if checked.Sources == nil {
		checked.Sources = map[string]string{}
	}
	if checked.Assets == nil {
		checked.Assets = map[string][]byte{}
	}
	// encoding/json writes maps in the order of their keys: the same upload has the same digest.
	content, err := json.Marshal([]any{settings, upload.Bundle, upload.TypeScript, checked.Sources, checked.Assets})
	if err != nil {
		return postgres.Upload{}, err
	}
	digest := sha256.Sum256(content)
	checked.Digest = digest[:]
	return checked, nil
}

// validFile accepts paths that stay in their folder on every system.
func validFile(file string) bool {
	return file != "" && file != "." && len(file) <= 512 && utf8.ValidString(file) && !path.IsAbs(file) &&
		path.Clean(file) == file && file != ".." && !strings.HasPrefix(file, "../") && !strings.ContainsAny(file, "\\:\x00\r\n")
}

// List gives every function, by name.
func (service *Service) List(ctx context.Context) ([]functions.Function, error) {
	return service.store.List(ctx)
}

// Get gives one function.
func (service *Service) Get(ctx context.Context, name string) (functions.Function, error) {
	return service.store.Get(ctx, name)
}

// Versions gives the kept versions of a function, the newest first.
func (service *Service) Versions(ctx context.Context, name string) ([]functions.Version, error) {
	return service.store.Versions(ctx, name)
}

// Source gives a version as it was uploaded.
func (service *Service) Source(ctx context.Context, name string, number int) (Upload, error) {
	content, err := service.store.Content(ctx, name, number)
	return Upload{Settings: content.Settings, Bundle: string(content.Bundle), TypeScript: content.TypeScript, Sources: content.Sources, Assets: content.Assets}, err
}

// Activate makes a kept version active.
func (service *Service) Activate(ctx context.Context, name string, number int, expected postgres.Expected) error {
	return service.changed(ctx, service.store.Activate(ctx, name, number, expected))
}

// SetEnabled stops or restores the calls of a function.
func (service *Service) SetEnabled(ctx context.Context, name string, enabled bool) error {
	return service.changed(ctx, service.store.SetEnabled(ctx, name, enabled))
}

// Delete removes a function and all it has.
func (service *Service) Delete(ctx context.Context, name string) error {
	return service.changed(ctx, service.store.Delete(ctx, name))
}

// changed makes this instance follow at once; the others do in refreshInterval.
func (service *Service) changed(ctx context.Context, err error) error {
	if err != nil {
		return err
	}
	return service.Refresh(ctx)
}

// Secrets gives what can be shown of the secrets of a function.
func (service *Service) Secrets(ctx context.Context, name string) ([]functions.Secret, error) {
	return service.store.Secrets(ctx, name)
}

var validSecret = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// taken are the variables the sandbox itself needs.
var taken = []string{"PATH", "HOME", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "NO_COLOR", "LD_PRELOAD", "LD_LIBRARY_PATH", "SSL_CERT_FILE"}

// ChangeSecrets sets the secrets that have a value and removes the others, all or none.
func (service *Service) ChangeSecrets(ctx context.Context, name string, values map[string]*string) error {
	if !functions.ValidName(name) {
		return &functions.InvalidError{Parameter: "name", Message: "this cannot be the name of a function"}
	}
	var kept []postgres.SealedSecret
	removed := []string{}
	for secret, value := range values {
		upper := strings.ToUpper(secret)
		if !validSecret.MatchString(secret) || strings.HasPrefix(upper, "BASEVEO_") || strings.HasPrefix(upper, "DENO_") || slices.Contains(taken, upper) {
			return &functions.InvalidError{Parameter: secret, Message: "a secret has letters, digits and underscores, and a name the platform does not use, such as BASEVEO_ and DENO_"}
		}
		if value == nil {
			removed = append(removed, secret)
			continue
		}
		if *value == "" || len(*value) > maximumSecret || strings.ContainsRune(*value, 0) {
			return &functions.InvalidError{Parameter: secret, Message: fmt.Sprintf("a value has between 1 and %d bytes", maximumSecret)}
		}
		kept = append(kept, seal(service.keys, name, secret, []byte(*value)))
	}
	return service.changed(ctx, service.store.ChangeSecrets(ctx, name, kept, removed))
}

// Execution gives one recorded call.
func (service *Service) Execution(ctx context.Context, id string) (functions.Execution, error) {
	return service.store.Execution(ctx, id)
}

// Executions gives recorded calls, the newest first.
func (service *Service) Executions(ctx context.Context, filter postgres.Filter) ([]functions.Execution, error) {
	return service.store.Executions(ctx, filter)
}
