// Package vultr rents Cloud Compute and Cloud GPU instances from Vultr.
//
// No SDK: the API is REST with a bearer token, and this makes five calls.
package vultr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const DefaultAPIURL = "https://api.vultr.com/v2"

// APIError is a non-2xx from the API, carrying the status so callers can
// branch and Vultr's own message, which is usually the whole diagnosis.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
}

// IsNotFound reports whether Vultr said the thing does not exist.
func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

// IsAuthError reports Vultr rejecting the caller rather than the request: a
// bad key, or a key whose access control list does not include the address
// the call came from. No other plan or region would fare better. Only 401:
// Vultr answers 403 for a single plan the account has no access to.
func IsAuthError(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized
}

// IsCapacityError reports Vultr refusing to rent right now, rather than a
// real fault: a shortage must not read like an outage.
//
// The status alone is not enough. A plan with no stock in a region is a 400
// or a 503 with a plain message, but 400 also covers a genuinely bad request,
// which must not be mistaken for a market condition.
func IsCapacityError(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.Status == http.StatusServiceUnavailable {
		return true
	}
	if apiErr.Status != http.StatusBadRequest {
		return false
	}
	message := strings.ToLower(apiErr.Message)
	for _, hint := range []string{"not available", "out of stock", "no available", "sold out", "capacity", "quota", "limit"} {
		if strings.Contains(message, hint) {
			return true
		}
	}
	return false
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
	return &client{apiURL: strings.TrimRight(apiURL, "/"), token: token, http: &http.Client{Timeout: 30 * time.Second}}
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
			Error string `json:"error"`
		}
		message := strings.TrimSpace(string(raw))
		if json.Unmarshal(raw, &failure) == nil && failure.Error != "" {
			message = failure.Error
		}
		if len(message) > 200 {
			message = message[:200]
		}
		return &APIError{Status: resp.StatusCode, Message: message}
	}
	// A 204, or any empty body, is success with nothing to decode.
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s %s, decoding response, %w", method, path, err)
	}
	return nil
}

// getAll reads every page of a list endpoint, following meta.links.next, and
// calls add with each page's raw body.
//
// Not optional: an account with more than one page of instances would
// otherwise hide the rest from every cleanup path, leaving machines running
// and billing with nothing tracking them.
func (c *client) getAll(ctx context.Context, path string, query url.Values, add func(page []byte) error) error {
	cursor := ""
	for {
		q := url.Values{"per_page": {"500"}}
		for k, v := range query {
			q[k] = v
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var page json.RawMessage
		if err := c.do(ctx, http.MethodGet, path, q, nil, &page); err != nil {
			return err
		}
		if err := add(page); err != nil {
			return fmt.Errorf("GET %s, decoding page, %w", path, err)
		}
		var meta struct {
			Meta struct {
				Links struct {
					Next string `json:"next"`
				} `json:"links"`
			} `json:"meta"`
		}
		_ = json.Unmarshal(page, &meta)
		if cursor = meta.Meta.Links.Next; cursor == "" {
			return nil
		}
	}
}
