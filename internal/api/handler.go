// Package api answers what the gateway sends: the calls of functions and their administration.
package api

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/baseveo/baseveo-functions/internal/functions"
	"github.com/baseveo/baseveo-functions/internal/sandbox"
	"github.com/baseveo/baseveo-functions/internal/service"
	"github.com/baseveo/baseveo-go/httperror"
)

// Headers the gateway sets. It removes any value a client sends.
const (
	roleHeader   = "X-Baseveo-Role"
	userIDHeader = "X-Baseveo-User-Id"
	claimsHeader = "X-Baseveo-Claims"
	// keyHeader is the role of the API key, or "none" for a call without key. A call without this
	// header is taken for one without key.
	keyHeader   = "X-Baseveo-Key-Role"
	depthHeader = "X-Baseveo-Function-Depth"
	// deployKeyHeader is the name of the deploy key.
	deployKeyHeader = "X-Baseveo-Deploy-Key"

	roleService = "service_role"
	// roleDeploy is the role of a deploy key, which a CI holds instead of the service_role key.
	roleDeploy = "functions_deploy"
	roleAnon   = "anon"
)

// Handler serves the routes under /functions/v1, without this prefix.
type Handler struct {
	service *service.Service
	// body bounds the body of a call.
	body   int64
	counts func() sandbox.Counts
	logger *slog.Logger
}

// NewHandler returns the handler of one service.
func NewHandler(service *service.Service, body int64, counts func() sandbox.Counts, logger *slog.Logger) *Handler {
	return &Handler{service: service, body: body, counts: counts, logger: logger}
}

// Routes returns every route. They trust the identity headers: only the gateway may reach them.
func (handler *Handler) Routes() http.Handler {
	admin := http.NewServeMux()
	for pattern, handle := range map[string]func(http.ResponseWriter, *http.Request) error{
		"GET /admin/functions":                                  handler.list,
		"PUT /admin/functions/{name}":                           handler.deploy,
		"GET /admin/functions/{name}":                           handler.get,
		"DELETE /admin/functions/{name}":                        handler.remove,
		"POST /admin/functions/{name}/activate":                 handler.activate,
		"POST /admin/functions/{name}/enable":                   handler.enable(true),
		"POST /admin/functions/{name}/disable":                  handler.enable(false),
		"GET /admin/functions/{name}/versions":                  handler.versions,
		"GET /admin/functions/{name}/versions/{version}/source": handler.source,
		"GET /admin/functions/{name}/secrets":                   handler.secrets,
		"PATCH /admin/functions/{name}/secrets":                 handler.changeSecrets,
		"GET /admin/executions":                                 handler.executions,
		"GET /admin/executions/{id}":                            handler.execution,
		"GET /admin/metrics":                                    handler.metrics,
	} {
		admin.Handle(pattern, handler.answering(handle))
	}

	routes := http.NewServeMux()
	routes.Handle("/admin/", onlyAdministrators(admin, httperror.WithJSONErrors(admin)))
	routes.Handle("GET /executions/{id}", handler.answering(handler.ownExecution))
	routes.HandleFunc("/{name}", handler.call)
	routes.HandleFunc("/{name}/{path...}", handler.call)
	return httperror.WithJSONErrors(routes)
}

// deployRoutes are what a deploy key opens: it deploys and goes back, and learns what it needs for
// that. It reads no source, secret, record or metric, and stops or deletes nothing.
var deployRoutes = map[string]bool{
	"GET /admin/functions":                  true,
	"GET /admin/functions/{name}":           true,
	"PUT /admin/functions/{name}":           true,
	"GET /admin/functions/{name}/versions":  true,
	"POST /admin/functions/{name}/activate": true,
}

func onlyAdministrators(routes *http.ServeMux, next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		role := request.Header.Get(keyHeader)
		allowed := role == roleService
		if role == roleDeploy {
			_, pattern := routes.Handler(request)
			allowed = deployRoutes[pattern]
		}
		if !allowed || request.Header.Get(roleHeader) != role {
			httperror.Write(writer, http.StatusForbidden, httperror.Response{
				Error: "forbidden", Reason: "role_not_allowed", Message: "this needs the service_role key: a deploy key only lists, deploys and goes back",
				Parameter: "apikey", Expected: []string{roleService},
			})
			return
		}
		next.ServeHTTP(writer, request)
	})
}

func (handler *Handler) answering(handle func(http.ResponseWriter, *http.Request) error) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if err := handle(writer, request); err != nil {
			handler.refuse(writer, request, err)
		}
	})
}

// refuse answers an error. Nothing was sent yet.
func (handler *Handler) refuse(writer http.ResponseWriter, request *http.Request, err error) {
	status, answer := http.StatusInternalServerError, httperror.Response{Error: "internal_error", Message: "the request failed: see the logs of the service"}
	invalid, isInvalid := errors.AsType[*functions.InvalidError](err)
	start, isStart := errors.AsType[*sandbox.StartError](err)
	switch {
	case isInvalid:
		status, answer = http.StatusBadRequest, httperror.Response{Error: "invalid_request", Reason: "invalid_function", Message: invalid.Error(), Parameter: invalid.Parameter, Expected: invalid.Expected}
	case isStart:
		// Only the administration gets here: a client never sees the output of a function.
		answer = httperror.Response{Error: "invalid_request", Reason: "function_does_not_start", Message: start.Error() + "\n" + start.Output, Parameter: "bundle"}
		status = http.StatusBadRequest
	case errors.Is(err, functions.ErrNotFound):
		status, answer = http.StatusNotFound, httperror.Response{Error: "not_found", Message: "there is no such function, version or execution"}
	case errors.Is(err, functions.ErrConflict):
		status, answer = http.StatusConflict, httperror.Response{Error: "version_conflict", Message: "another version is active now: read it again before you change it", Parameter: "If-Match"}
	case errors.Is(err, functions.ErrFull), errors.Is(err, sandbox.ErrBusy):
		writer.Header().Set("Retry-After", "1")
		status, answer = http.StatusTooManyRequests, httperror.Response{Error: "function_busy", Message: "this function has too many calls: this one did not start"}
	case errors.Is(err, sandbox.ErrUnavailable):
		handler.logger.ErrorContext(request.Context(), "functions unavailable", "error", err)
		writer.Header().Set("Retry-After", "1")
		status, answer = http.StatusServiceUnavailable, httperror.Response{Error: "functions_unavailable", Message: "functions cannot run now: this call did not start"}
	case request.Context().Err() != nil:
		return
	default:
		// The route and not the path, which a caller may have filled with anything.
		handler.logger.ErrorContext(request.Context(), "request failed", "route", request.Pattern, "error", err)
	}
	httperror.Write(writer, status, answer)
}
