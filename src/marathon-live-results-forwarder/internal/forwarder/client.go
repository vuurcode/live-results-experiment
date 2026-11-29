package forwarder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const requestTimeout = 10 * time.Second

// errKey means the server refuses the API key; trying again is of no use.
var errKey = errors.New("the web server refuses the API key")

// errBatch means the server will never take this batch.
var errBatch = errors.New("the web server refuses the messages")

type batch struct {
	Sender   string   `json:"sender"`
	Session  string   `json:"session"`
	Messages []string `json:"messages"`
	End      bool     `json:"end,omitempty"`
}

type reply struct {
	CompetitionID string `json:"competitionId"`
	Server        string `json:"server"` // identifies the running server
}

type client struct {
	http      *http.Client
	url, key  string
	userAgent string
}

func newClient(base, key string) *client {
	return &client{
		url: base + "/api/marathon-live-results", key: key, userAgent: "marathon-live-results-forwarder",
		// a redirect is not followed, so that the key goes to the configured server only
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

// check asks whether the server receives marathons and takes the key.
func (c *client) check(ctx context.Context) (reply, error) {
	r, _, err := c.do(ctx, http.MethodGet, nil)
	return r, err
}

// send posts a batch; sent is the size of the request body in bytes.
func (c *client) send(ctx context.Context, b batch) (r reply, sent int, err error) {
	if b.Messages == nil {
		b.Messages = []string{}
	}
	body, err := json.Marshal(b)
	if err != nil {
		return reply{}, 0, err
	}
	return c.do(ctx, http.MethodPost, body)
}

func (c *client) do(ctx context.Context, method string, body []byte) (reply, int, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.url, bytes.NewReader(body))
	if err != nil {
		return reply{}, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("User-Agent", c.userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return reply{}, 0, fmt.Errorf("cannot reach the web server: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	text, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	switch resp.StatusCode {
	case http.StatusOK:
		var r reply
		if err := json.Unmarshal(text, &r); err != nil || r.Server == "" {
			return reply{}, 0, errors.New("the web server does not answer as expected")
		}
		return r, len(body), nil
	case http.StatusUnauthorized: // not 403, which a firewall or proxy in between can answer for a while
		return reply{}, 0, errKey
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return reply{}, 0, errBatch
	case http.StatusNotFound:
		return reply{}, 0, errors.New("the web server does not receive marathons")
	default:
		return reply{}, 0, fmt.Errorf("the web server answers %d %s", resp.StatusCode, strings.TrimSpace(firstLine(text)))
	}
}

func firstLine(b []byte) string {
	line, _, _ := strings.Cut(string(b), "\n")
	return line[:min(len(line), 120)]
}
