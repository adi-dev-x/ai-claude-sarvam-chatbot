// Package backend calls an app's task backend: the endpoints its tools are defined on in
// the app config. The chatbot has no database access, so every figure comes from the
// backend and its business rules apply.
package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"aichatbot/internal/appconfig"
)

// ErrNoHealthCheck is returned by Ping when the backend has no health endpoint configured.
var ErrNoHealthCheck = errors.New("no health_endpoint configured")

type Client struct {
	app  string // the app name, for error messages
	cfg  appconfig.Backend
	http *http.Client
}

func NewClient(app string, cfg appconfig.Backend) *Client {
	return &Client{
		app:  app,
		cfg:  cfg,
		http: &http.Client{Timeout: 30 * time.Second},
	}
}

// Call sends input to endpoint and returns the result as raw JSON. For GET and DELETE the
// input object's fields become query parameters; other methods send it as a JSON body.
func (c *Client) Call(ctx context.Context, method, endpoint string, input json.RawMessage) (json.RawMessage, error) {
	// appconfig normalises PathPrefix to "/" or "/a/b/".
	target := c.cfg.BaseURL + c.cfg.PathPrefix + strings.TrimLeft(endpoint, "/")

	var body io.Reader
	if method == http.MethodGet || method == http.MethodDelete {
		params, err := queryParams(input)
		if err != nil {
			return nil, err
		}
		if len(params) > 0 {
			target += "?" + params.Encode()
		}
	} else {
		if len(bytes.TrimSpace(input)) == 0 {
			input = json.RawMessage("{}")
		}
		body = bytes.NewReader(input)
	}

	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.cfg.AuthHeader != "" {
		req.Header.Set(c.cfg.AuthHeader, c.cfg.APIKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s backend unreachable: %w", c.app, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("%s backend returned %d: %s", c.app, resp.StatusCode, truncate(strings.TrimSpace(string(data)), 300))
	}
	if c.cfg.DataField == "" {
		return data, nil
	}

	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, fmt.Errorf("%s backend returned an unreadable body", c.app)
	}
	result, ok := envelope[c.cfg.DataField]
	if !ok {
		return nil, fmt.Errorf("%s backend response has no %q field", c.app, c.cfg.DataField)
	}
	return result, nil
}

// Ping checks that the backend answers its health endpoint with this client's key.
func (c *Client) Ping(ctx context.Context) error {
	if c.cfg.HealthEndpoint == "" {
		return ErrNoHealthCheck
	}
	_, err := c.Call(ctx, http.MethodGet, c.cfg.HealthEndpoint, nil)
	return err
}

// queryParams turns a JSON object into query parameters. Null fields are left out, arrays
// become repeated parameters, and nested objects are sent as JSON text.
func queryParams(input json.RawMessage) (url.Values, error) {
	if len(bytes.TrimSpace(input)) == 0 {
		return nil, nil
	}
	var fields map[string]any
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()
	if err := decoder.Decode(&fields); err != nil {
		return nil, fmt.Errorf("tool input must be a JSON object: %w", err)
	}

	params := url.Values{}
	for name, value := range fields {
		if items, ok := value.([]any); ok {
			for _, item := range items {
				params.Add(name, queryValue(item))
			}
			continue
		}
		if value != nil {
			params.Set(name, queryValue(value))
		}
	}
	return params, nil
}

func queryValue(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case bool:
		return strconv.FormatBool(v)
	case nil:
		return ""
	default:
		text, _ := json.Marshal(v)
		return string(text)
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
