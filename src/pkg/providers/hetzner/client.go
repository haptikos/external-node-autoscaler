package hetzner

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
)

const DefaultAPIURL = "https://api.hetzner.cloud/v1"

// APIError is a non-2xx response with Hetzner's error code and message.
type APIError struct {
	Status int
	// Code is Hetzner's machine-readable reason ("resource_unavailable").
	// Branch on it, not on Status: 403 covers both a quota and a bad token.
	Code    string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

func apiError(err error) *APIError {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	return nil
}

func isNotFound(err error) bool {
	apiErr := apiError(err)
	return apiErr != nil && (apiErr.Status == http.StatusNotFound || apiErr.Code == "not_found")
}

type client struct {
	apiURL string
	token  string
	http   *http.Client
}

func newClient(apiURL, token string) *client {
	if apiURL == "" {
		apiURL = DefaultAPIURL
	}
	return &client{apiURL: strings.TrimRight(apiURL, "/"), token: token, http: &http.Client{Timeout: 60 * time.Second}}
}

// do sends one request and decodes the response into out, if given.
func (c *client) do(ctx context.Context, method, path string, query url.Values, payload, out any) error {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	target := c.apiURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s, %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("%s %s, reading response, %w", method, path, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var failure struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		apiErr := &APIError{Status: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
		if json.Unmarshal(raw, &failure) == nil && failure.Error.Code != "" {
			apiErr.Code, apiErr.Message = failure.Error.Code, failure.Error.Message
		}
		if len(apiErr.Message) > 300 {
			apiErr.Message = apiErr.Message[:300]
		}
		return apiErr
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s %s, decoding response, %w", method, path, err)
	}
	return nil
}

// getAll calls add with every page of a list endpoint; a missed page would
// hide machines from cleanup.
func (c *client) getAll(ctx context.Context, path string, query url.Values, add func(page []byte) error) error {
	for page := 1; ; {
		q := url.Values{"per_page": {"50"}, "page": {strconv.Itoa(page)}}
		for k, v := range query {
			q[k] = v
		}
		var raw json.RawMessage
		if err := c.do(ctx, http.MethodGet, path, q, nil, &raw); err != nil {
			return err
		}
		if err := add(raw); err != nil {
			return fmt.Errorf("GET %s, decoding page, %w", path, err)
		}
		var meta struct {
			Meta struct {
				Pagination struct {
					NextPage *int `json:"next_page"`
				} `json:"pagination"`
			} `json:"meta"`
		}
		_ = json.Unmarshal(raw, &meta)
		next := meta.Meta.Pagination.NextPage
		if next == nil || *next <= page {
			return nil
		}
		page = *next
	}
}
