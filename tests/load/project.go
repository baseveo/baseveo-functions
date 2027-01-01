package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// code answers 1 KiB of JSON, and says whether its process had already answered.
const code = `let calls = 0
const text = '%s'.padEnd(1000, '.')
export default () => Response.json({ first: calls++ === 0, text })
`

type project struct {
	url, anonKey, serviceKey string
	client                   *http.Client
	deployed                 map[string]bool
}

// answer is one call of a function.
type answer struct {
	status   int
	version  string
	first    bool
	duration time.Duration
}

func newProject(url, anonKey, serviceKey string) (*project, error) {
	if url == "" || anonKey == "" || serviceKey == "" {
		return nil, errors.New("set URL, ANON_KEY and SERVICE_ROLE_KEY to those of the server")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns, transport.MaxIdleConnsPerHost = 0, 2_000
	return &project{
		url: strings.TrimSuffix(url, "/"), anonKey: anonKey, serviceKey: serviceKey, deployed: map[string]bool{},
		client: &http.Client{Transport: transport, Timeout: 30 * time.Second},
	}, nil
}

// received is an answer read to its last byte: the durations include all of it.
type received struct {
	status int
	header http.Header
	body   []byte
}

func (target *project) send(ctx context.Context, method, path string, body any, headers map[string]string) (received, error) {
	var content io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return received{}, fmt.Errorf("encode the body: %w", err)
		}
		content = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, target.url+path, content) // #nosec G704 -- The operator chooses the server.
	if err != nil {
		return received{}, fmt.Errorf("prepare %s: %w", path, err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("apikey", target.anonKey)
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := target.client.Do(request) // #nosec G704 -- Same.
	if err != nil {
		return received{}, err //nolint:wrapcheck // It names the method and the address.
	}
	defer func() { _ = response.Body.Close() }()
	read, err := io.ReadAll(response.Body)
	if err != nil {
		return received{}, fmt.Errorf("read the answer of %s: %w", path, err)
	}
	return received{status: response.StatusCode, header: response.Header, body: read}, nil
}

// must sends a request whose failure ends the run.
func (target *project) must(ctx context.Context, method, path string, body, into any, headers map[string]string) error {
	response, err := target.send(ctx, method, path, body, headers)
	if err != nil {
		return err
	}
	if response.status >= http.StatusMultipleChoices {
		return fmt.Errorf("%s %s answered %d %s", method, path, response.status, response.body)
	}
	if into == nil {
		return nil
	}
	if err := json.Unmarshal(response.body, into); err != nil {
		return fmt.Errorf("read the answer of %s: %w", path, err)
	}
	return nil
}

func (target *project) admin(ctx context.Context, method, path string, body, into any) error {
	return target.must(ctx, method, "/functions/v1/admin/functions/"+path, body, into, map[string]string{"apikey": target.serviceKey})
}

// deploy gives the number of the version it made active. The function has the processes that the
// service gives by default: a small machine allows fewer than the reference one.
func (target *project) deploy(ctx context.Context, name, text string, tcp ...string) (string, error) {
	source := fmt.Sprintf(code, text)
	var made struct {
		ActiveVersion int `json:"active_version"`
	}
	target.deployed[name] = true
	err := target.admin(ctx, http.MethodPut, name, map[string]any{
		"settings": map[string]any{"access": "key", "tcp": tcp}, "bundle": source, "sources": map[string]string{"index.js": source},
	}, &made)
	return strconv.Itoa(made.ActiveVersion), err
}

func (target *project) clean() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for name := range target.deployed {
		if err := target.admin(ctx, http.MethodDelete, name, nil, nil); err != nil {
			fmt.Println("remove this function by hand:", name, err)
		}
	}
}

// call never fails: an answer without status is a connection that failed.
func (target *project) call(ctx context.Context, name string, headers map[string]string) answer {
	begun := time.Now()
	response, err := target.send(ctx, http.MethodPost, "/functions/v1/"+name, nil, headers)
	result := answer{duration: time.Since(begun)}
	if err != nil {
		return result
	}
	var body struct {
		First bool `json:"first"`
	}
	result.status, result.version = response.status, response.header.Get("Baseveo-Function-Version")
	if json.Unmarshal(response.body, &body) == nil {
		result.first = body.First
	}
	return result
}

// signIn creates a user and gives the headers of its calls.
func (target *project) signIn(ctx context.Context) (map[string]string, error) {
	credentials := map[string]string{"email": "load-" + strings.ToLower(rand.Text()) + "@example.com", "password": rand.Text()}
	if err := target.must(ctx, http.MethodPost, "/auth/v1/signup", credentials, nil, nil); err != nil {
		return nil, err
	}
	var session struct {
		AccessToken string `json:"access_token"`
	}
	if err := target.must(ctx, http.MethodPost, "/auth/v1/token?grant_type=password", credentials, &session, nil); err != nil {
		return nil, err
	}
	return map[string]string{"Authorization": "Bearer " + session.AccessToken}, nil
}

func (target *project) versions(ctx context.Context) (map[string]string, error) {
	versions := map[string]string{}
	for name, path := range map[string]string{"gateway": "/healthz", "auth": "/auth/v1/healthz", "functions": "/functions/v1/healthz"} {
		var health struct {
			Version string `json:"version"`
		}
		if err := target.must(ctx, http.MethodGet, path, nil, &health, nil); err != nil {
			return nil, err
		}
		versions[name] = health.Version
	}
	return versions, nil
}
