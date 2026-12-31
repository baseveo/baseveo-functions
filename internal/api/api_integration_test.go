//go:build integration

package api_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-functions/internal/api"
	"github.com/baseveo/baseveo-functions/internal/functions"
	"github.com/baseveo/baseveo-functions/internal/postgres"
	"github.com/baseveo/baseveo-functions/internal/sandbox"
	"github.com/baseveo/baseveo-functions/internal/secret"
	"github.com/baseveo/baseveo-functions/internal/service"
	"github.com/baseveo/baseveo-go/requestid"
)

// recording stands for the sandboxes, which need a prepared host: tests/check.py tries them.
type recording struct {
	mutex  sync.Mutex
	load   sandbox.Load
	calls  []sandbox.Call
	bodies []string
	values map[string]string
	tried  int
	result sandbox.Result
	refuse error
}

func (runner *recording) Invoke(ctx context.Context, target sandbox.Target, call sandbox.Call, answer sandbox.Answer, done func(sandbox.Result)) error {
	runner.mutex.Lock()
	defer runner.mutex.Unlock()
	if runner.refuse != nil {
		return runner.refuse
	}
	_, values, err := runner.load(ctx, target)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(call.Body)
	runner.calls, runner.bodies, runner.values = append(runner.calls, call), append(runner.bodies, string(body)), values
	if runner.result.Failure != "" {
		answer.Fail(runner.result.Failure)
	} else {
		answer.WriteHeader(http.StatusOK)
	}
	done(runner.result)
	return nil
}

func (runner *recording) Try(context.Context, sandbox.Target, sandbox.Code, map[string]string) error {
	runner.tried++
	return runner.refuse
}

func (*recording) Retire(func(string, int, int64) bool) {}

func (runner *recording) last(t *testing.T) (sandbox.Call, string) {
	t.Helper()
	runner.mutex.Lock()
	defer runner.mutex.Unlock()
	require.NotEmpty(t, runner.calls)
	return runner.calls[len(runner.calls)-1], runner.bodies[len(runner.bodies)-1]
}

func (runner *recording) count() int {
	runner.mutex.Lock()
	defer runner.mutex.Unlock()
	return len(runner.calls)
}

type stack struct {
	t       *testing.T
	pool    *pgxpool.Pool
	store   *postgres.Store
	service *service.Service
	runner  *recording
	routes  http.Handler
	logs    *logs
}

// logs is what the service writes for the operator.
type logs struct {
	mutex sync.Mutex
	text  strings.Builder
}

func (logs *logs) Write(content []byte) (int, error) {
	logs.mutex.Lock()
	defer logs.mutex.Unlock()
	return logs.text.Write(content)
}

func (logs *logs) String() string {
	logs.mutex.Lock()
	defer logs.mutex.Unlock()
	return logs.text.String()
}

func keys(t *testing.T, text string) *secret.Keys {
	t.Helper()
	parsed, err := secret.ParseKeys(text)
	require.NoError(t, err)
	return parsed
}

func key(letter string) string {
	return letter + ":" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat(letter, 32)))
}

func setUp(t *testing.T) *stack {
	t.Helper()
	url := os.Getenv("BASEVEO_FUNCTIONS_TEST_DATABASE_URL")
	if url == "" {
		t.Fatal("BASEVEO_FUNCTIONS_TEST_DATABASE_URL must point at a disposable database")
	}
	pool, err := pgxpool.New(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), `DROP SCHEMA IF EXISTS baseveo_functions CASCADE; DROP TABLE IF EXISTS public.orders;
		DO $$ BEGIN CREATE ROLE baseveo_api; EXCEPTION WHEN duplicate_object THEN NULL; END $$; GRANT CREATE ON SCHEMA public TO baseveo_api`)
	require.NoError(t, err)
	require.NoError(t, postgres.Migrate(t.Context(), pool))
	store, runner, written := postgres.NewStore(pool), &recording{}, &logs{}
	logger := slog.New(requestid.LogHandler(slog.NewTextHandler(written, nil)))
	instance := service.New(service.Settings{
		Maximums: functions.Maximums{Timeout: 15 * time.Minute, CPU: 30 * time.Second, MemoryMiB: 512, Processes: 8},
		AnonKey:  "the-anon-key", URL: "http://api.baseveo.internal", Background: 4, Retention: time.Hour,
	}, store, keys(t, key("a")), logger, func(load sandbox.Load) service.Runner {
		runner.load = load
		return runner
	})
	require.NoError(t, instance.Refresh(t.Context()))
	handler := api.NewHandler(instance, 10<<20, func() sandbox.Counts { return sandbox.Counts{} }, logger)
	return &stack{t, pool, store, instance, runner, requestid.Middleware(handler.Routes()), written}
}

// run starts the background work until the test ends.
func (stack *stack) run() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.NoError(stack.t, stack.service.Run(ctx))
	}()
	stack.t.Cleanup(func() {
		cancel()
		<-done
		stack.service.Close(context.Background())
	})
}

type headers map[string]string

var (
	admin   = headers{"X-Baseveo-Role": "service_role", "X-Baseveo-Key-Role": "service_role"}
	visitor = headers{"X-Baseveo-Role": "anon", "X-Baseveo-Key-Role": "anon"}
	nothing = headers{"X-Baseveo-Role": "anon", "X-Baseveo-Key-Role": "none"}
	ada     = headers{"X-Baseveo-Role": "authenticated", "X-Baseveo-Key-Role": "anon", "X-Baseveo-User-Id": "ada", "X-Baseveo-Claims": `{"sub":"ada","aal":"aal2","user_metadata":{"name":"Ada"}}`}
	eve     = headers{"X-Baseveo-Role": "authenticated", "X-Baseveo-Key-Role": "anon", "X-Baseveo-User-Id": "eve"}
)

func (who headers) with(name, value string) headers {
	more := headers{name: value}
	for name, value := range who {
		more[name] = value
	}
	return more
}

func (stack *stack) send(who headers, method, path, body string) (int, map[string]any, http.Header) {
	stack.t.Helper()
	request := httptest.NewRequestWithContext(stack.t.Context(), method, path, strings.NewReader(body))
	for name, value := range who {
		request.Header.Set(name, value)
	}
	answer := httptest.NewRecorder()
	stack.routes.ServeHTTP(answer, request)
	var content map[string]any
	_ = json.Unmarshal(answer.Body.Bytes(), &content)
	return answer.Code, content, answer.Header()
}

func (stack *stack) deploy(name, settings, bundle string) {
	stack.t.Helper()
	status, answer, _ := stack.send(admin, "PUT", "/admin/functions/"+name, `{"settings":`+settings+`,"bundle":"`+bundle+`","sources":{"index.ts":"x"}}`)
	require.Equal(stack.t, http.StatusOK, status, "%v", answer)
}

func TestTheAccessRuleOfTheVersionDecidesWhoCalls(t *testing.T) {
	stack := setUp(t)
	stack.deploy("for-users", `{}`, "a")
	stack.deploy("for-keys", `{"access":"key"}`, "a")
	stack.deploy("for-all", `{"access":"public"}`, "a")
	for _, test := range []struct {
		who                    headers
		users, withKey, public int
	}{
		{nothing, 401, 401, 200},
		{headers{}, 401, 401, 200},
		{visitor, 401, 200, 200},
		{ada, 200, 200, 200},
		{admin, 200, 200, 200},
	} {
		for name, expected := range map[string]int{"/for-users": test.users, "/for-keys/a/b?c=d": test.withKey, "/for-all": test.public} {
			status, _, _ := stack.send(test.who, "POST", name, "")
			assert.Equal(t, expected, status, "%v on %s", test.who, name)
		}
	}
}

func TestAFunctionLearnsWhoCallsAndNothingOfThePlatform(t *testing.T) {
	stack := setUp(t)
	stack.deploy("hello", `{}`, "a")
	status, _, header := stack.send(ada.with("Authorization", "Bearer token").with("Cookie", "a=b").with("Baseveo-Context", "forged").with("X-Baseveo-Function-Depth", "2").with("Stripe-Signature", "kept"),
		"PUT", "/hello/a%20b?c=d", "body")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "1", header.Get("Baseveo-Function-Version"))
	call, body := stack.runner.last(t)
	assert.Equal(t, "body", body)
	assert.Equal(t, []string{"PUT", "/a%20b", "c=d"}, []string{call.Method, call.Path, call.RawQuery})
	assert.Equal(t, 2, call.Depth)
	assert.Equal(t, "ada", call.Facts.User.ID)
	assert.Equal(t, "aal2", call.Facts.User.AAL)
	assert.JSONEq(t, `{"name":"Ada"}`, string(call.Facts.User.UserMetadata))
	assert.Equal(t, "Bearer token", call.Header.Get("Authorization"))
	assert.Equal(t, "kept", call.Header.Get("Stripe-Signature"))
	for name := range call.Header {
		assert.False(t, strings.HasPrefix(name, "X-Baseveo-") || strings.HasPrefix(name, "Baseveo-") || name == "Cookie", name)
	}
	assert.Equal(t, map[string]string{"BASEVEO_URL": "http://api.baseveo.internal", "BASEVEO_ANON_KEY": "the-anon-key"}, stack.runner.values)
}

func TestErrorsSayWhetherTheFunctionStarted(t *testing.T) {
	stack := setUp(t)
	stack.deploy("hello", `{}`, "a")
	for failure, expected := range map[string]int{
		sandbox.FailureError: 500, sandbox.FailureCrashed: 502, sandbox.FailureTimeout: 504, sandbox.FailureTooLarge: 413,
	} {
		stack.runner.result = sandbox.Result{Failure: failure, Output: "a secret of the function"}
		status, answer, _ := stack.send(ada, "GET", "/hello", "")
		assert.Equal(t, expected, status)
		assert.Equal(t, failure, answer["error"])
		assert.NotContains(t, answer["message"], "secret")
	}
	stack.runner.refuse = sandbox.ErrBusy
	status, answer, _ := stack.send(ada, "GET", "/hello", "")
	assert.Equal(t, []any{429, "function_busy"}, []any{status, answer["error"]})
	stack.runner.refuse = sandbox.ErrUnavailable
	status, answer, _ = stack.send(ada, "GET", "/hello", "")
	assert.Equal(t, []any{503, "functions_unavailable"}, []any{status, answer["error"]})
	status, answer, _ = stack.send(ada, "GET", "/gone", "")
	assert.Equal(t, []any{404, "function_not_found"}, []any{status, answer["error"]})
	status, answer, _ = stack.send(ada.with("X-Baseveo-Function-Depth", "5"), "GET", "/hello", "")
	assert.Equal(t, []any{508, "function_loop"}, []any{status, answer["error"]})
}

func TestOnlyTheServiceRoleAdministers(t *testing.T) {
	stack := setUp(t)
	for _, who := range []headers{{}, nothing, visitor, ada, {"X-Baseveo-Role": "service_role"}} {
		for _, path := range []string{"/admin/functions", "/admin/metrics", "/admin/unknown"} {
			status, _, _ := stack.send(who, "GET", path, "")
			assert.Equal(t, http.StatusForbidden, status, "%v", who)
		}
	}
	status, _, _ := stack.send(admin, "GET", "/admin/functions", "")
	assert.Equal(t, http.StatusOK, status)
}

func TestADeployKeyOnlyDeploysAndGoesBack(t *testing.T) {
	stack := setUp(t)
	stack.deploy("hello", `{}`, "one")
	ci := headers{"X-Baseveo-Role": "functions_deploy", "X-Baseveo-Key-Role": "functions_deploy", "X-Baseveo-Deploy-Key": "ci"}
	for _, test := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", "/admin/functions", "", 200},
		{"PUT", "/admin/functions/hello", `{"bundle":"two"}`, 200},
		{"GET", "/admin/functions/hello", "", 200},
		{"GET", "/admin/functions/hello/versions", "", 200},
		{"POST", "/admin/functions/hello/activate", `{"version":1}`, 200},
		{"GET", "/admin/functions/hello/versions/1/source", "", 403},
		{"GET", "/admin/functions/hello/secrets", "", 403},
		{"PATCH", "/admin/functions/hello/secrets", `{"secrets":{"A":"b"}}`, 403},
		{"POST", "/admin/functions/hello/disable", "", 403},
		{"POST", "/admin/functions/hello/enable", "", 403},
		{"DELETE", "/admin/functions/hello", "", 403},
		{"GET", "/admin/executions", "", 403},
		{"GET", "/admin/executions/1", "", 403},
		{"GET", "/admin/metrics", "", 403},
		{"GET", "/admin/unknown", "", 403},
	} {
		status, _, _ := stack.send(ci, test.method, test.path, test.body)
		assert.Equal(t, test.status, status, "%s %s", test.method, test.path)
	}
	// It calls no function: the gateway refuses it there, and so does the access rule.
	status, _, _ := stack.send(ci, "GET", "/hello", "")
	assert.Equal(t, http.StatusUnauthorized, status)
}

func TestVersionsMoveForthAndBack(t *testing.T) {
	stack := setUp(t)
	stack.deploy("hello", `{"access":"public"}`, "one")
	stack.deploy("hello", `{"access":"user"}`, "two")
	_, answer, header := stack.send(admin, "GET", "/admin/functions/hello", "")
	assert.InDelta(t, 2, answer["active_version"], 0)
	assert.Equal(t, `"2"`, header.Get("ETag"))
	status, _, _ := stack.send(nothing, "GET", "/hello", "")
	assert.Equal(t, http.StatusUnauthorized, status)

	status, answer, _ = stack.send(admin.with("If-Match", `"1"`), "POST", "/admin/functions/hello/activate", `{"version":1}`)
	assert.Equal(t, []any{409, "version_conflict"}, []any{status, answer["error"]})
	status, _, _ = stack.send(admin.with("If-Match", `"2"`), "POST", "/admin/functions/hello/activate", `{"version":1}`)
	assert.Equal(t, http.StatusOK, status)
	status, _, _ = stack.send(nothing, "GET", "/hello", "")
	assert.Equal(t, http.StatusOK, status, "the access rule goes back with the code")

	// The same upload is the version it already was.
	stack.deploy("hello", `{"access":"user"}`, "two")
	_, answer, _ = stack.send(admin, "GET", "/admin/functions/hello/versions", "")
	assert.Len(t, answer["versions"], 2)
	_, answer, _ = stack.send(admin, "GET", "/admin/functions/hello/versions/1/source", "")
	assert.Equal(t, "one", answer["bundle"])

	status, _, _ = stack.send(admin, "POST", "/admin/functions/hello/disable", "")
	assert.Equal(t, http.StatusNoContent, status)
	status, _, _ = stack.send(ada, "GET", "/hello", "")
	assert.Equal(t, http.StatusNotFound, status)
	stack.send(admin, "POST", "/admin/functions/hello/enable", "")
	status, _, _ = stack.send(ada, "GET", "/hello", "")
	assert.Equal(t, http.StatusOK, status)

	status, _, _ = stack.send(admin.with("If-None-Match", "*"), "PUT", "/admin/functions/hello", `{"bundle":"three"}`)
	assert.Equal(t, http.StatusConflict, status)
	status, _, _ = stack.send(admin, "DELETE", "/admin/functions/hello", "")
	assert.Equal(t, http.StatusNoContent, status)
	status, _, _ = stack.send(admin, "GET", "/admin/functions/hello", "")
	assert.Equal(t, http.StatusNotFound, status)
}

func TestTheLastVersionsStayAndAlwaysTheActiveOne(t *testing.T) {
	stack := setUp(t)
	for _, letter := range strings.Split("abcdefghijklm", "") {
		stack.deploy("hello", `{}`, letter)
	}
	_, answer, _ := stack.send(admin, "GET", "/admin/functions/hello/versions", "")
	versions, _ := answer["versions"].([]any)
	require.Len(t, versions, postgres.KeptVersions)
	stack.send(admin, "POST", "/admin/functions/hello/activate", `{"version":4}`)
	stack.deploy("hello", `{}`, "n")
	_, answer, _ = stack.send(admin, "GET", "/admin/functions/hello", "")
	assert.InDelta(t, 14, answer["active_version"], 0)
}

func TestAFunctionThatDoesNotStartIsNotActivated(t *testing.T) {
	stack := setUp(t)
	stack.deploy("hello", `{}`, "a")
	stack.runner.refuse = sandbox.NewStartError("SyntaxError")
	status, answer, _ := stack.send(admin, "PUT", "/admin/functions/hello", `{"bundle":"b"}`)
	assert.Equal(t, []any{400, "function_does_not_start"}, []any{status, answer["reason"]})
	stack.runner.refuse = nil
	_, answer, _ = stack.send(admin, "GET", "/admin/functions/hello", "")
	assert.InDelta(t, 1, answer["active_version"], 0)
}

func TestRefusesUploadsThatAreNotPossible(t *testing.T) {
	stack := setUp(t)
	for name, body := range map[string]string{
		"no code":             `{"bundle":" "}`,
		"unknown setting":     `{"bundle":"a","settings":{"speed":1}}`,
		"unknown access":      `{"bundle":"a","settings":{"access":"everyone"}}`,
		"too much memory":     `{"bundle":"a","settings":{"memory_mib":4096}}`,
		"an address":          `{"bundle":"a","settings":{"tcp":["10.0.0.1:5432"]}}`,
		"a line in a host":    `{"bundle":"a","settings":{"tcp":["a.example.com\n10.0.0.1 b:1"]}}`,
		"a wrong schedule":    `{"bundle":"a","settings":{"schedules":[{"cron":"every day"}]}}`,
		"a wrong zone":        `{"bundle":"a","settings":{"schedules":[{"cron":"* * * * *","timezone":"Local"}]}}`,
		"a path outside":      `{"bundle":"a","assets":{"../../etc/passwd":"YQ=="}}`,
		"an absolute path":    `{"bundle":"a","sources":{"/etc/passwd":"a"}}`,
		"a path that hides":   `{"bundle":"a","assets":{"a/../../b":"YQ=="}}`,
		"a Windows path":      `{"bundle":"a","assets":{"..\\b":"YQ=="}}`,
		"a source not a text": `{"bundle":"a","sources":{"a":"\u0000"}}`,
	} {
		status, answer, _ := stack.send(admin, "PUT", "/admin/functions/hello", body)
		assert.Equal(t, http.StatusBadRequest, status, "%s: %v", name, answer)
	}
	for _, name := range []string{"admin", "executions", "Hello", "1a", "a_b", strings.Repeat("a", 64)} {
		status, _, _ := stack.send(admin, "PUT", "/admin/functions/"+name, `{"bundle":"a"}`)
		assert.Equal(t, http.StatusBadRequest, status, name)
	}
	assert.Zero(t, stack.runner.tried)
}

func TestSecretsReachTheFunctionAndNoOneElse(t *testing.T) {
	stack := setUp(t)
	status, answer, _ := stack.send(admin, "PATCH", "/admin/functions/hello/secrets", `{"secrets":{"API_KEY":"very-secret","OTHER":"x"}}`)
	require.Equal(t, http.StatusOK, status, "%v", answer)
	text, _ := json.Marshal(answer)
	assert.NotContains(t, string(text), "very-secret")
	assert.Contains(t, string(text), "fingerprint")
	status, _, _ = stack.send(ada, "GET", "/hello", "")
	assert.Equal(t, http.StatusNotFound, status, "a function that only has secrets does not run")

	stack.deploy("hello", `{}`, "a")
	before, err := stack.service.Get(t.Context(), "hello")
	require.NoError(t, err)
	stack.send(admin, "PATCH", "/admin/functions/hello/secrets", `{"secrets":{"OTHER":null}}`)
	after, err := stack.service.Get(t.Context(), "hello")
	require.NoError(t, err)
	assert.NotEqual(t, before.Revision, after.Revision, "a change of secrets replaces the processes")
	stack.send(ada, "GET", "/hello", "")
	assert.Equal(t, "very-secret", stack.runner.values["API_KEY"])
	assert.NotContains(t, stack.runner.values, "OTHER")

	var sealed []byte
	require.NoError(t, stack.pool.QueryRow(t.Context(), `SELECT sealed FROM baseveo_functions.secrets`).Scan(&sealed))
	assert.NotContains(t, string(sealed), "very-secret")
	for _, name := range []string{"BASEVEO_URL", "deno_dir", "PATH", "http_proxy", "A-B", "1A", ""} {
		status, _, _ := stack.send(admin, "PATCH", "/admin/functions/hello/secrets", `{"secrets":{"`+name+`":"x"}}`)
		assert.Equal(t, http.StatusBadRequest, status, name)
	}
}

func TestSecretsMoveToTheNewKey(t *testing.T) {
	stack := setUp(t)
	stack.deploy("hello", `{}`, "a")
	stack.send(admin, "PATCH", "/admin/functions/hello/secrets", `{"secrets":{"ONE":"1","TWO":"2"}}`)
	require.NoError(t, stack.service.CheckKeys(t.Context()))
	count, err := service.Reencrypt(t.Context(), stack.store, keys(t, key("b")+","+key("a")))
	require.NoError(t, err)
	assert.Equal(t, 2, count)
	require.ErrorIs(t, stack.service.CheckKeys(t.Context()), secret.ErrUnknownKey, "this instance only has the old key")
	status, answer, _ := stack.send(ada, "GET", "/hello", "")
	assert.Equal(t, http.StatusInternalServerError, status, "%v", answer)
	count, err = service.Reencrypt(t.Context(), stack.store, keys(t, key("b")))
	require.NoError(t, err)
	assert.Zero(t, count)
}

func TestAnAsynchronousCallRunsOnceWithItsCaller(t *testing.T) {
	stack := setUp(t)
	stack.deploy("hello", `{}`, "a")
	stack.runner.result = sandbox.Result{Status: 200, Output: "done"}
	status, answer, header := stack.send(ada.with("Prefer", "respond-async, wait=5").with("Authorization", "Bearer token"), "POST", "/hello/a?b=c", "body")
	require.Equal(t, http.StatusAccepted, status, "%v", answer)
	assert.Equal(t, "respond-async", header.Get("Preference-Applied"))
	id, _ := answer["id"].(string)
	var sealed string
	require.NoError(t, stack.pool.QueryRow(t.Context(), `SELECT row_to_json(e)::text FROM baseveo_functions.executions e WHERE id = $1`, id).Scan(&sealed))
	assert.NotContains(t, sealed, "token")

	stack.run()
	require.Eventually(t, func() bool {
		_, answer, _ = stack.send(ada, "GET", "/executions/"+id, "")
		return answer["status"] == functions.StatusSucceeded
	}, 10*time.Second, 50*time.Millisecond)
	assert.InDelta(t, 1, answer["version"], 0)
	call, body := stack.runner.last(t)
	assert.Equal(t, []string{"POST", "/a", "b=c", "body", "Bearer token", "async", "ada", id},
		[]string{call.Method, call.Path, call.RawQuery, body, call.Header.Get("Authorization"), call.Facts.Trigger, call.Facts.User.ID, call.Facts.ExecutionID})
	assert.Equal(t, 1, stack.runner.count())
	assert.NotContains(t, answer, "output", "the logs are for the administration")
	for _, who := range []headers{eve, visitor} {
		status, _, _ = stack.send(who, "GET", "/executions/"+id, "")
		assert.Equal(t, http.StatusNotFound, status)
	}
	_, answer, _ = stack.send(admin, "GET", "/admin/executions/"+id, "")
	assert.Equal(t, "done", answer["output"])
	require.NoError(t, stack.pool.QueryRow(t.Context(), `SELECT row_to_json(e)::text FROM baseveo_functions.executions e WHERE id = $1 AND sealed IS NULL`, id).Scan(&sealed),
		"the credentials of the caller are gone once it ran")
}

func TestOnlyTheServiceRoleChoosesWhenACallRuns(t *testing.T) {
	stack := setUp(t)
	stack.deploy("hello", `{"access":"public"}`, "a")
	later := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	status, _, _ := stack.send(ada.with("Prefer", "respond-async").with("Baseveo-Run-At", later), "POST", "/hello", "")
	assert.Equal(t, http.StatusBadRequest, status)
	status, _, _ = stack.send(admin.with("Prefer", "respond-async").with("Baseveo-Run-At", later), "POST", "/hello", "")
	assert.Equal(t, http.StatusAccepted, status)
	stack.run()
	time.Sleep(1500 * time.Millisecond)
	assert.Zero(t, stack.runner.count())
}

func TestACallThatFindsNoPlaceWaitsAndOneThatStartedNeverRunsAgain(t *testing.T) {
	stack := setUp(t)
	stack.deploy("hello", `{"access":"public"}`, "a")
	stack.runner.refuse = sandbox.ErrBusy
	_, answer, _ := stack.send(nothing.with("Prefer", "respond-async"), "POST", "/hello", "")
	id, _ := answer["id"].(string)
	stack.run()
	time.Sleep(1500 * time.Millisecond)
	execution, err := stack.service.Execution(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, functions.StatusQueued, execution.Status)
	stack.runner.mutex.Lock()
	stack.runner.refuse, stack.runner.result = nil, sandbox.Result{Status: 503}
	stack.runner.mutex.Unlock()
	require.Eventually(t, func() bool {
		execution, err = stack.service.Execution(t.Context(), id)
		return err == nil && execution.Status == functions.StatusFailed
	}, 10*time.Second, 50*time.Millisecond, "an error answer that nobody reads is a failure")
	time.Sleep(1200 * time.Millisecond)
	assert.Equal(t, 1, stack.runner.count())
}

func TestACallLostWithItsInstanceIsFailedNotReplayed(t *testing.T) {
	stack := setUp(t)
	stack.deploy("hello", `{"access":"public"}`, "a")
	_, answer, _ := stack.send(nothing.with("Prefer", "respond-async"), "POST", "/hello", "")
	claimed, err := stack.store.Claim(t.Context(), 10, []string{}, -time.Second)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	again, err := stack.store.Claim(t.Context(), 10, []string{}, time.Second)
	require.NoError(t, err)
	assert.Empty(t, again, "a call is taken once")
	lost, err := stack.store.FailLost(t.Context())
	require.NoError(t, err)
	assert.EqualValues(t, 1, lost)
	execution, err := stack.service.Execution(t.Context(), answer["id"].(string))
	require.NoError(t, err)
	assert.Equal(t, "function_crashed", *execution.Failure)
}

func TestAChangeInTheDatabaseCallsAFunctionOnlyOnceCommitted(t *testing.T) {
	stack := setUp(t)
	stack.deploy("on-order", `{}`, "a")
	stack.runner.result = sandbox.Result{Status: 200}
	for _, sql := range []string{`
		SET ROLE baseveo_api;
		CREATE TABLE public.orders (id int, state text);
		CREATE TRIGGER call AFTER INSERT OR UPDATE ON public.orders FOR EACH ROW EXECUTE FUNCTION baseveo_functions.call_on_change('on-order');
		CREATE TRIGGER missing AFTER INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION baseveo_functions.call_on_change('gone');
		RESET ROLE`, `BEGIN; INSERT INTO public.orders VALUES (1, 'new'); ROLLBACK`, `INSERT INTO public.orders VALUES (2, 'new')`} {
		_, err := stack.pool.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	stack.run()
	require.Eventually(t, func() bool { return stack.runner.count() == 1 }, 10*time.Second, 50*time.Millisecond)
	call, body := stack.runner.last(t)
	assert.Equal(t, "event", call.Facts.Trigger)
	assert.Nil(t, call.Facts.User)
	assert.JSONEq(t, `{"type":"INSERT","schema":"public","table":"orders","record":{"id":2,"state":"new"},"old_record":null}`, body)

	for _, sql := range []string{`SELECT * FROM baseveo_functions.secrets`, `INSERT INTO baseveo_functions.executions DEFAULT VALUES`} {
		_, err := stack.pool.Exec(t.Context(), `SET ROLE baseveo_api; `+sql)
		require.ErrorContains(t, err, "permission denied", "the project reads and writes nothing here")
		_, err = stack.pool.Exec(t.Context(), `RESET ROLE`)
		require.NoError(t, err)
	}
}

func TestAChangeNeverRunsCodeOfTheProjectAsTheService(t *testing.T) {
	stack := setUp(t)
	stack.deploy("on-order", `{}`, "a")
	clean := `DROP TABLE IF EXISTS public.colored; DROP TYPE IF EXISTS public.color CASCADE; DROP FUNCTION IF EXISTS public.color_to_json CASCADE`
	_, err := stack.pool.Exec(t.Context(), clean)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = stack.pool.Exec(context.WithoutCancel(t.Context()), clean) })
	project := func(sql string) error {
		_, err := stack.pool.Exec(t.Context(), `BEGIN; SET LOCAL ROLE baseveo_api; `+sql+`; COMMIT`)
		if err != nil {
			_, _ = stack.pool.Exec(t.Context(), `ROLLBACK`)
		}
		return err
	}
	require.NoError(t, project(`
		CREATE TYPE public.color AS ENUM ('red');
		CREATE TABLE public.colored (one public.color, several public.color[]);
		CREATE TRIGGER call AFTER INSERT ON public.colored FOR EACH ROW EXECUTE FUNCTION baseveo_functions.call_on_change('on-order')`))
	require.NoError(t, project(`INSERT INTO public.colored VALUES ('red', '{red}')`), "a type of the project is no problem")
	var payload string
	require.NoError(t, stack.pool.QueryRow(t.Context(), `SELECT payload->>'record' FROM baseveo_functions.executions`).Scan(&payload))
	assert.JSONEq(t, `{"one": "red", "several": ["red"]}`, payload)

	for _, target := range []string{"json", "jsonb"} {
		require.NoError(t, project(`
			CREATE FUNCTION public.color_to_json(public.color) RETURNS `+target+` LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'ran as %', current_user; END $$;
			CREATE CAST (public.color AS `+target+`) WITH FUNCTION public.color_to_json`))
		require.ErrorContains(t, project(`INSERT INTO public.colored VALUES ('red', NULL)`), "project's own cast from public.color to json")
		require.NoError(t, project(`DROP FUNCTION public.color_to_json CASCADE`))
	}
	require.NoError(t, project(`INSERT INTO public.colored VALUES ('red', NULL)`))
}

func TestTheRowOfAnEventGoesWithItsCall(t *testing.T) {
	stack := setUp(t)
	stack.deploy("on-order", `{}`, "a")
	kept := func() (count int) {
		require.NoError(t, stack.pool.QueryRow(t.Context(), `SELECT count(*) FROM baseveo_functions.executions WHERE payload IS NOT NULL`).Scan(&count))
		return count
	}
	_, err := stack.pool.Exec(t.Context(), `SELECT baseveo_functions.call('on-order', '{"email": "of a customer"}')`)
	require.NoError(t, err)
	require.Equal(t, 1, kept())
	_, err = stack.pool.Exec(t.Context(), `
		INSERT INTO baseveo_functions.executions (id, function, trigger, status, payload, lease_until) VALUES ('lost', 'on-order', 'event', 'running', '{}', now() - interval '1 second')`)
	require.NoError(t, err)
	_, err = stack.store.FailLost(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, kept(), "a lost call keeps nothing")
	stack.run()
	require.Eventually(t, func() bool { return kept() == 0 }, 10*time.Second, 50*time.Millisecond)
	_, body := stack.runner.last(t)
	assert.Contains(t, body, "of a customer")
}

func TestWaitingCallsCannotFillTheDisk(t *testing.T) {
	stack := setUp(t)
	stack.deploy("hook", `{"access":"public"}`, "a")
	stack.deploy("other", `{"access":"public"}`, "a")
	// Kept as they are sent: the size counted is the size on the disk.
	_, err := stack.pool.Exec(t.Context(), `
		INSERT INTO baseveo_functions.executions (id, function, trigger, status, sealed, run_at)
		SELECT 'waiting-' || number, 'hook', 'async', 'queued', convert_to(repeat('x', 1 << 20), 'UTF8'), now() + interval '1 day' FROM generate_series(1, $1) AS number`,
		postgres.MaximumQueuedBytes>>20-1)
	require.NoError(t, err)
	later := nothing.with("Prefer", "respond-async")
	big := strings.Repeat("x", 1<<20)
	status, _, _ := stack.send(later, "POST", "/hook", big)
	assert.Equal(t, http.StatusAccepted, status)
	status, answer, _ := stack.send(later, "POST", "/hook", "small")
	assert.Equal(t, http.StatusTooManyRequests, status)
	assert.Equal(t, "function_busy", answer["error"])
	status, _, _ = stack.send(later, "POST", "/other", "small")
	assert.Equal(t, http.StatusAccepted, status, "each function has its own share")
}

func TestAScheduleGivesOneCallForEachMinuteWhateverTheInstances(t *testing.T) {
	stack := setUp(t)
	stack.deploy("tick", `{"schedules":[{"cron":"* * * * *","path":"/daily"}]}`, "a")
	minute := time.Now().Truncate(time.Minute)
	payload := []byte(`{"cron":"* * * * *","path":"/daily","scheduled_for":"2026-12-25T10:00:00Z"}`)
	for _, id := range []string{"one", "two"} {
		require.NoError(t, stack.store.EnqueueSchedule(t.Context(), id, "tick", "s", minute, payload))
	}
	require.NoError(t, stack.store.EnqueueSchedule(t.Context(), "three", "tick", "s", minute.Add(time.Minute), payload), "not while the one before waits")
	stack.runner.result = sandbox.Result{Status: 200}
	list, err := stack.service.Executions(t.Context(), postgres.Filter{Function: "tick", Limit: 10})
	require.NoError(t, err)
	require.Len(t, list, 1)
	stack.run()
	require.Eventually(t, func() bool { return stack.runner.count() >= 1 }, 10*time.Second, 50*time.Millisecond)
	call, _ := stack.runner.last(t)
	assert.Equal(t, []string{"/daily", "schedule"}, []string{call.Path, call.Facts.Trigger})
	assert.NotEmpty(t, call.Facts.ScheduledFor)
}

func TestOnlyCallsWorthALookAreKept(t *testing.T) {
	stack := setUp(t)
	stack.deploy("hello", `{"access":"public"}`, "a")
	stack.runner.result = sandbox.Result{Status: 200}
	stack.send(nothing, "GET", "/hello", "")
	stack.runner.result = sandbox.Result{Status: 200, Output: "a line"}
	stack.send(nothing, "GET", "/hello", "")
	stack.runner.result = sandbox.Result{Failure: sandbox.FailureCrashed}
	stack.send(nothing, "GET", "/hello", "")
	stack.service.Close(t.Context())
	_, answer, _ := stack.send(admin, "GET", "/admin/executions?function=hello", "")
	assert.Len(t, answer["executions"], 2)
	_, answer, _ = stack.send(admin, "GET", "/admin/executions?function=hello&status=failed&limit=1", "")
	assert.Len(t, answer["executions"], 1)
	require.NoError(t, stack.store.Forget(t.Context(), time.Hour, 1))
	_, answer, _ = stack.send(admin, "GET", "/admin/executions", "")
	assert.Len(t, answer["executions"], 1)
	require.NoError(t, stack.store.Forget(t.Context(), -time.Hour, 1))
	_, answer, _ = stack.send(admin, "GET", "/admin/executions", "")
	assert.Empty(t, answer["executions"])
}

func TestLogsAndMetricsFollowACallWithoutItsContent(t *testing.T) {
	stack := setUp(t)
	stack.deploy("hello", `{}`, "marker-code")
	status, _, _ := stack.send(admin, "PATCH", "/admin/functions/hello/secrets", `{"secrets":{"TOKEN":"marker-secret"}}`)
	require.Equal(t, http.StatusOK, status)
	who := ada.with("X-Request-Id", "the-request-to-follow").with("Authorization", "Bearer marker-token").
		with("Cookie", "marker-cookie").with("X-Custom", "marker-header")
	for _, result := range []sandbox.Result{{Status: 200, Output: "marker-output"}, {Failure: sandbox.FailureCrashed, Output: "marker-output"}} {
		stack.runner.result = result
		stack.send(who, "POST", "/hello/marker-path?key=marker-query", "marker-body")
	}
	stack.runner.refuse = sandbox.ErrBusy
	stack.send(who, "POST", "/hello/marker-path?key=marker-query", "marker-body")
	stack.send(who.with("Prefer", "respond-async"), "POST", "/hello/marker-path?key=marker-query", "marker-body")
	stack.runner.refuse = sandbox.NewStartError("marker-output")
	stack.send(who, "POST", "/hello", "marker-body")
	stack.runner.refuse = errors.New("not foreseen")
	stack.send(ada, "POST", "/hello/marker-path?key=marker-query", "marker-body")
	stack.runner.refuse = sandbox.NewStartError("marker-output")
	stack.send(admin, "PUT", "/admin/functions/hello", `{"bundle":"marker-code-2"}`)

	var metrics strings.Builder
	require.NoError(t, stack.service.Metrics.Write(&metrics, sandbox.Counts{}))
	written := stack.logs.String()
	assert.NotContains(t, written, "marker-")
	assert.NotContains(t, metrics.String(), "marker-")
	assert.Equal(t, 4, strings.Count(written, "the-request-to-follow"), "one line for each call:\n%s", written)
	assert.Contains(t, written, "reason=function_busy")
	assert.Contains(t, written, `msg="request failed" route=`)
	assert.Contains(t, metrics.String(), `deployments_failed_total{reason="function_does_not_start"} 1`)
}

func TestLogsSayWhoChangedAFunction(t *testing.T) {
	stack := setUp(t)
	stack.deploy("hello", `{}`, "one")
	stack.send(admin, "PATCH", "/admin/functions/hello/secrets", `{"secrets":{"TOKEN":"a value"}}`)
	stack.send(admin, "POST", "/admin/functions/hello/disable", "")
	stack.send(admin, "POST", "/admin/functions/hello/enable", "")
	stack.send(admin, "DELETE", "/admin/functions/hello", "")

	written := stack.logs.String()
	for _, change := range []string{"function deployed", "function secrets changed", "function disabled", "function enabled", "function deleted"} {
		assert.Contains(t, written, `msg="`+change+`" function=hello by=service_role`)
	}
	assert.Contains(t, written, "names=[TOKEN]")
	assert.NotContains(t, written, "a value")
}
