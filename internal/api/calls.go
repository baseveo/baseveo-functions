package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/baseveo/baseveo-functions/internal/functions"
	"github.com/baseveo/baseveo-functions/internal/sandbox"
	"github.com/baseveo/baseveo-go/httperror"
	"github.com/baseveo/baseveo-go/requestid"
)

const (
	// maximumDepth is how many functions may call each other in a row.
	maximumDepth = 4
	// maximumAsyncBody is smaller than for other calls: it waits in the database.
	maximumAsyncBody = 1 << 20
	maximumDelay     = 30 * 24 * time.Hour
	versionHeader    = "Baseveo-Function-Version"
	runAtHeader      = "Baseveo-Run-At"
)

func (handler *Handler) call(writer http.ResponseWriter, request *http.Request) {
	depth, _ := strconv.Atoi(request.Header.Get(depthHeader))
	if depth > maximumDepth {
		httperror.Write(writer, http.StatusLoopDetected, httperror.Response{
			Error: "function_loop", Message: "functions called each other more than " + strconv.Itoa(maximumDepth) + " times in a row",
		})
		return
	}
	name := request.PathValue("name")
	function, err := handler.service.Find(name)
	if errors.Is(err, functions.ErrNotFound) {
		httperror.Write(writer, http.StatusNotFound, httperror.Response{Error: "function_not_found", Message: "there is no function here, or it is disabled"})
		return
	}
	if err != nil {
		handler.refuse(writer, request, err)
		return
	}
	user, err := caller(request.Header)
	if err != nil {
		handler.refuse(writer, request, err)
		return
	}
	if refusal := allow(function.Settings.Access, request.Header.Get(keyHeader), user); refusal != nil {
		httperror.Write(writer, http.StatusUnauthorized, *refusal)
		return
	}

	path := strings.TrimPrefix(request.URL.EscapedPath(), "/"+name)
	if path == "" {
		path = "/"
	}
	call := sandbox.Call{
		Method: request.Method, Path: path, RawQuery: request.URL.RawQuery,
		Header: forwarded(request.Header), ContentLength: request.ContentLength, Depth: depth,
		Facts: sandbox.Facts{User: user, RequestID: requestid.FromContext(request.Context())},
	}
	writer.Header().Set(versionHeader, strconv.Itoa(*function.ActiveVersion))
	if wantsAsync(request.Header) {
		handler.enqueue(writer, request, function, call)
		return
	}
	call.Body = http.MaxBytesReader(writer, request.Body, handler.body)
	if err := handler.service.Invoke(request.Context(), function, call, &answer{writer}); err != nil {
		if _, stopped := errors.AsType[*sandbox.StartError](err); stopped {
			(&answer{writer}).Fail(sandbox.FailureCrashed)
			return
		}
		handler.refuse(writer, request, err)
	}
}

// caller reads who the gateway says is signed in.
func caller(header http.Header) (*sandbox.Caller, error) {
	id := header.Get(userIDHeader)
	if id == "" {
		return nil, nil //nolint:nilnil // Nobody is signed in, which is no error.
	}
	user := &sandbox.Caller{}
	if claims := header.Get(claimsHeader); claims != "" {
		if err := json.Unmarshal([]byte(claims), user); err != nil {
			return nil, errors.New("the gateway sent claims that cannot be read")
		}
	}
	user.ID, user.Role = id, header.Get(roleHeader)
	return user, nil
}

// allow applies the access rule of the version. It returns why it refuses.
func allow(access, key string, user *sandbox.Caller) *httperror.Response {
	switch {
	case key == roleService, access == functions.AccessPublic:
		return nil
	case key != roleAnon:
		return &httperror.Response{Error: "invalid_api_key", Reason: "missing_api_key", Message: "this function needs the project's API key in the apikey header", Parameter: "apikey"}
	case access == functions.AccessKey, access == functions.AccessUser && user != nil:
		return nil
	default:
		return &httperror.Response{Error: "invalid_token", Reason: "missing_token", Message: "this function needs a signed-in user", Parameter: "Authorization"}
	}
}

// forwarded gives the headers a function receives.
func forwarded(header http.Header) http.Header {
	kept := header.Clone()
	upgrade := kept.Get("Upgrade")
	for name := range kept {
		if strings.HasPrefix(name, "Baseveo-") || strings.HasPrefix(name, "X-Baseveo-") {
			kept.Del(name)
		}
	}
	for _, name := range []string{"Apikey", "Cookie", "Connection", "Keep-Alive", "Proxy-Authorization", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		kept.Del(name)
	}
	if strings.EqualFold(upgrade, "websocket") {
		kept.Set("Connection", "Upgrade")
		kept.Set("Upgrade", "websocket")
	}
	return kept
}

// wantsAsync reads the Prefer header of RFC 7240.
func wantsAsync(header http.Header) bool {
	for _, value := range header.Values("Prefer") {
		for preference := range strings.SplitSeq(value, ",") {
			name, _, _ := strings.Cut(preference, ";")
			if strings.EqualFold(strings.TrimSpace(name), "respond-async") {
				return true
			}
		}
	}
	return false
}

// enqueue answers 202 once the call is kept: from then on, it is not lost.
func (handler *Handler) enqueue(writer http.ResponseWriter, request *http.Request, function functions.Function, call sandbox.Call) {
	runAt, err := runAt(request.Header)
	if err != nil {
		handler.refuse(writer, request, err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, maximumAsyncBody))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			(&answer{writer}).Fail(sandbox.FailureTooLarge)
		}
		return
	}
	call.Header.Del("Prefer")
	id, err := handler.service.Enqueue(request.Context(), function, call, body, runAt)
	if err != nil {
		handler.refuse(writer, request, err)
		return
	}
	writer.Header().Set("Preference-Applied", "respond-async")
	writeJSON(writer, http.StatusAccepted, map[string]string{"id": id, "status": functions.StatusQueued})
}

func runAt(header http.Header) (time.Time, error) {
	text := header.Get(runAtHeader)
	if text == "" {
		return time.Now(), nil
	}
	// The token of a user would be over by then.
	if header.Get(keyHeader) != roleService {
		return time.Time{}, &functions.InvalidError{Parameter: runAtHeader, Message: "only the service_role key may choose when a call runs"}
	}
	moment, err := time.Parse(time.RFC3339, text)
	if err != nil || time.Until(moment) > maximumDelay {
		return time.Time{}, &functions.InvalidError{Parameter: runAtHeader, Message: "must be a date such as 2027-01-31T08:00:00Z, at most 30 days ahead"}
	}
	return moment, nil
}

// answer writes what a function sends, or why it sent nothing.
type answer struct{ http.ResponseWriter }

// Unwrap lets http.ResponseController reach the connection.
func (answer *answer) Unwrap() http.ResponseWriter { return answer.ResponseWriter }

func (answer *answer) Fail(failure string) {
	status, message := http.StatusBadGateway, "the function stopped before it answered"
	switch failure {
	case sandbox.FailureError:
		status, message = http.StatusInternalServerError, "the function failed: its logs say why"
	case sandbox.FailureTimeout:
		status, message = http.StatusGatewayTimeout, "the function used all its time"
	case sandbox.FailureTooLarge:
		status, message = http.StatusRequestEntityTooLarge, "the body is too large"
	case sandbox.FailureCancelled:
		// Nobody is there to read an answer.
		return
	default:
		failure = sandbox.FailureCrashed
	}
	httperror.Write(answer, status, httperror.Response{Error: failure, Message: message})
}

// ownExecution shows a caller what became of a call it made.
func (handler *Handler) ownExecution(writer http.ResponseWriter, request *http.Request) error {
	key := request.Header.Get(keyHeader)
	if key != roleAnon && key != roleService {
		httperror.Write(writer, http.StatusUnauthorized, httperror.Response{
			Error: "invalid_api_key", Reason: "missing_api_key", Message: "send the project's API key in the apikey header", Parameter: "apikey",
		})
		return nil
	}
	execution, err := handler.service.Execution(request.Context(), request.PathValue("id"))
	if err != nil {
		return err
	}
	// A call without user is found by its identifier, which nobody can guess.
	owner := execution.UserID == nil || *execution.UserID == request.Header.Get(userIDHeader)
	if key != roleService && (execution.Trigger != functions.TriggerAsync || !owner) {
		return functions.ErrNotFound
	}
	writeJSON(writer, http.StatusOK, map[string]any{
		"id": execution.ID, "function": execution.Function, "version": execution.Version, "status": execution.Status, "error": execution.Failure,
		"response_status": execution.ResponseStatus, "created_at": execution.CreatedAt, "finished_at": execution.FinishedAt,
	})
	return nil
}

func writeJSON(writer http.ResponseWriter, status int, content any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(content)
}
