package api

import (
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/baseveo/baseveo-functions/internal/functions"
	"github.com/baseveo/baseveo-functions/internal/postgres"
	"github.com/baseveo/baseveo-functions/internal/service"
	"github.com/baseveo/baseveo-go/httperror"
)

var (
	// An upload is 20 MiB at most, and JSON and base64 make it longer.
	uploads = httperror.BodyDecoder{ErrorCode: "invalid_request", MaxBytes: 40 << 20}
	changes = httperror.BodyDecoder{ErrorCode: "invalid_request", MaxBytes: 4 << 20}
)

func (handler *Handler) list(writer http.ResponseWriter, request *http.Request) error {
	list, err := handler.service.List(request.Context())
	if err != nil {
		return err
	}
	writeJSON(writer, http.StatusOK, map[string]any{"functions": append([]functions.Function{}, list...)})
	return nil
}

func (handler *Handler) get(writer http.ResponseWriter, request *http.Request) error {
	function, err := handler.service.Get(request.Context(), request.PathValue("name"))
	if err != nil {
		return err
	}
	if function.ActiveVersion != nil {
		writer.Header().Set("ETag", strconv.Quote(strconv.Itoa(*function.ActiveVersion)))
	}
	writeJSON(writer, http.StatusOK, function)
	return nil
}

// expected reads which version the change was made against.
func expected(header http.Header) (postgres.Expected, error) {
	if header.Get("If-None-Match") == "*" {
		return postgres.Expected{}, nil
	}
	match := header.Get("If-Match")
	if match == "" {
		return postgres.Expected{Any: true}, nil
	}
	version, err := strconv.Atoi(strings.Trim(match, `"`))
	if err != nil {
		return postgres.Expected{}, &functions.InvalidError{Parameter: "If-Match", Message: `must be the active version, such as "3"`}
	}
	return postgres.Expected{Version: &version}, nil
}

func (handler *Handler) deploy(writer http.ResponseWriter, request *http.Request) error {
	expected, err := expected(request.Header)
	if err != nil {
		return err
	}
	var upload service.Upload
	if !uploads.Decode(writer, request, &upload) {
		return nil
	}
	version, err := handler.service.Deploy(request.Context(), request.PathValue("name"), upload, expected)
	if err != nil {
		return err
	}
	handler.logChange(request, "function deployed", "version", version)
	writeJSON(writer, http.StatusOK, map[string]any{"name": request.PathValue("name"), "active_version": version})
	return nil
}

// logChange says what the administration changed and with which key, to find out later who did.
// It never gets a value of a secret, nor anything a function wrote.
func (handler *Handler) logChange(request *http.Request, change string, details ...any) {
	by := request.Header.Get(keyHeader)
	if name := request.Header.Get(deployKeyHeader); name != "" {
		by = "deploy key " + name
	}
	handler.logger.InfoContext(request.Context(), change, append([]any{"function", request.PathValue("name"), "by", by}, details...)...)
}

func (handler *Handler) activate(writer http.ResponseWriter, request *http.Request) error {
	expected, err := expected(request.Header)
	if err != nil {
		return err
	}
	var body struct {
		Version int `json:"version"`
	}
	if !changes.Decode(writer, request, &body) {
		return nil
	}
	if err := handler.service.Activate(request.Context(), request.PathValue("name"), body.Version, expected); err != nil {
		return err
	}
	handler.logChange(request, "function deployed", "version", body.Version)
	writeJSON(writer, http.StatusOK, map[string]any{"name": request.PathValue("name"), "active_version": body.Version})
	return nil
}

func (handler *Handler) enable(enabled bool) func(http.ResponseWriter, *http.Request) error {
	change := "function disabled"
	if enabled {
		change = "function enabled"
	}
	return func(writer http.ResponseWriter, request *http.Request) error {
		if err := handler.service.SetEnabled(request.Context(), request.PathValue("name"), enabled); err != nil {
			return err
		}
		handler.logChange(request, change)
		writer.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func (handler *Handler) remove(writer http.ResponseWriter, request *http.Request) error {
	if err := handler.service.Delete(request.Context(), request.PathValue("name")); err != nil {
		return err
	}
	handler.logChange(request, "function deleted")
	writer.WriteHeader(http.StatusNoContent)
	return nil
}

func (handler *Handler) versions(writer http.ResponseWriter, request *http.Request) error {
	versions, err := handler.service.Versions(request.Context(), request.PathValue("name"))
	if err != nil {
		return err
	}
	writeJSON(writer, http.StatusOK, map[string]any{"versions": append([]functions.Version{}, versions...)})
	return nil
}

func (handler *Handler) source(writer http.ResponseWriter, request *http.Request) error {
	number, err := strconv.Atoi(request.PathValue("version"))
	if err != nil {
		return functions.ErrNotFound
	}
	source, err := handler.service.Source(request.Context(), request.PathValue("name"), number)
	if err != nil {
		return err
	}
	writeJSON(writer, http.StatusOK, source)
	return nil
}

func (handler *Handler) secrets(writer http.ResponseWriter, request *http.Request) error {
	secrets, err := handler.service.Secrets(request.Context(), request.PathValue("name"))
	if err != nil {
		return err
	}
	writeJSON(writer, http.StatusOK, map[string]any{"secrets": append([]functions.Secret{}, secrets...)})
	return nil
}

func (handler *Handler) changeSecrets(writer http.ResponseWriter, request *http.Request) error {
	var body struct {
		// Secrets have their new value, or null to be removed.
		Secrets map[string]*string `json:"secrets"`
	}
	if !changes.Decode(writer, request, &body) {
		return nil
	}
	if len(body.Secrets) == 0 {
		return &functions.InvalidError{Parameter: "secrets", Message: "there is nothing to change"}
	}
	if err := handler.service.ChangeSecrets(request.Context(), request.PathValue("name"), body.Secrets); err != nil {
		return err
	}
	handler.logChange(request, "function secrets changed", "names", slices.Sorted(maps.Keys(body.Secrets)))
	return handler.secrets(writer, request)
}

func (handler *Handler) executions(writer http.ResponseWriter, request *http.Request) error {
	query := request.URL.Query()
	filter := postgres.Filter{Function: query.Get("function"), Status: query.Get("status"), Trigger: query.Get("trigger"), Before: query.Get("before"), Limit: 50}
	for parameter, allowed := range map[string][]string{
		"status":  {functions.StatusQueued, functions.StatusRunning, functions.StatusSucceeded, functions.StatusFailed},
		"trigger": {functions.TriggerRequest, functions.TriggerAsync, functions.TriggerSchedule, functions.TriggerEvent},
	} {
		if value := query.Get(parameter); value != "" && !slices.Contains(allowed, value) {
			return &functions.InvalidError{Parameter: parameter, Message: "unknown value", Expected: allowed}
		}
	}
	if text := query.Get("limit"); text != "" {
		limit, err := strconv.Atoi(text)
		if err != nil || limit < 1 || limit > 200 {
			return &functions.InvalidError{Parameter: "limit", Message: "must be between 1 and 200"}
		}
		filter.Limit = limit
	}
	executions, err := handler.service.Executions(request.Context(), filter)
	if err != nil {
		return err
	}
	writeJSON(writer, http.StatusOK, map[string]any{"executions": append([]functions.Execution{}, executions...)})
	return nil
}

func (handler *Handler) execution(writer http.ResponseWriter, request *http.Request) error {
	execution, err := handler.service.Execution(request.Context(), request.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(writer, http.StatusOK, execution)
	return nil
}

func (handler *Handler) metrics(writer http.ResponseWriter, _ *http.Request) error {
	writer.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	return handler.service.Metrics.Write(writer, handler.counts())
}
