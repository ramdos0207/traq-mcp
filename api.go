package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type object = map[string]any

type client struct {
	fileHost                 string
	events                   *inbox
	origin, token, botID, me string
	http                     *http.Client
	users                    cache[user]
	channels                 cache[channel]
	stamps                   cache[stamp]
	groups                   cache[group]
}

var uuid = regexp.MustCompile("(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

func newAPI(origin, token, botID string) (*client, error) {
	if origin == "" {
		origin = "https://q.trap.jp"
	}
	origin = strings.TrimSuffix(origin, "/")
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || origin != "https://"+u.Host {
		return nil, errors.New("TRAQ_ORIGIN must be an HTTPS origin without a path")
	}
	if token == "" || strings.ContainsAny(token, " \r\n\t") {
		return nil, errors.New("set TRAQ_BOT_TOKEN to the Bot access token")
	}
	if botID != "" && !uuid.MatchString(botID) {
		return nil, errors.New("invalid TRAQ_BOT_ID")
	}
	return &client{origin: origin, token: token, botID: botID, http: &http.Client{
		Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// Paths are assembled from fixed routes and validated IDs only. Never pass an
// input URL, incoming authorization header or upstream response body to errors.
func (c *client) request(ctx context.Context, method, path string, q url.Values, body io.Reader, kind string) (*http.Response, error) {
	return c.requestRange(ctx, method, path, q, body, kind, "")
}

func (c *client) requestRange(ctx context.Context, method, path string, q url.Values, body io.Reader, kind, byteRange string) (*http.Response, error) {
	address := c.origin + "/api/v3" + path
	if len(q) > 0 {
		address += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return nil, errors.New("cannot construct traQ request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("User-Agent", "traq-mcp/"+version)
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
		req.Header.Set("Accept-Encoding", "identity")
	}
	if kind != "" {
		req.Header.Set("Content-Type", kind)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("traQ unavailable or timed out; check whether writes succeeded before retrying")
	}
	if resp.StatusCode == http.StatusFound && method == "GET" && uuid.MatchString(strings.TrimPrefix(path, "/files/")) {
		resp.Body.Close()
		resp, err = c.downloadRedirect(ctx, resp, byteRange)
		if err != nil {
			return nil, err
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		hint := http.StatusText(resp.StatusCode)
		switch resp.StatusCode {
		case 400:
			hint = "check parameters, archived channel, duplicate nonce or existing pin"
		case 401:
			hint = "Bot token expired or invalid"
		case 403:
			hint = "Bot lacks permission for this operation"
		case 404:
			hint = "not found or inaccessible to this Bot"
		case 429:
			hint = "rate limited; wait before retrying"
		case 503:
			hint = "traQ service temporarily unavailable; for search try list_messages"
		}
		return nil, fmt.Errorf("traQ %s %s: %d %s", method, path, resp.StatusCode, hint)
	}
	return resp, nil
}

func bounded(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, errors.New("incomplete traQ response")
	}
	if int64(len(b)) > max {
		return nil, errors.New("traQ response exceeds size limit")
	}
	return b, nil
}

func decode(resp *http.Response, out any) error {
	defer resp.Body.Close()
	if resp.StatusCode == 204 {
		return nil
	}
	data, err := bounded(resp.Body, 24<<20)
	if err != nil {
		return err
	}
	if len(data) > 0 && json.Unmarshal(data, out) != nil {
		return errors.New("unexpected traQ response format")
	}
	return nil
}

func (c *client) get(ctx context.Context, path string, q url.Values, out any) error {
	resp, err := c.request(ctx, "GET", path, q, nil, "")
	if err != nil {
		return err
	}
	return decode(resp, out)
}

func (c *client) fetch(ctx context.Context, path string, q url.Values) (any, error) {
	var result any
	err := c.get(ctx, path, q, &result)
	return result, err
}

func (c *client) change(ctx context.Context, method, path string, q url.Values, payload any) (any, error) {
	var body io.Reader
	var kind string
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
		kind = "application/json"
	}
	resp, err := c.request(ctx, method, path, q, body, kind)
	if err != nil {
		return nil, err
	}
	var result any = object{"ok": true}
	err = decode(resp, &result)
	return result, err
}

func (c *client) refID(kind, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if u, err := url.Parse(ref); err == nil && u.IsAbs() && u.Scheme+"://"+u.Host == c.origin {
		path := strings.TrimPrefix(u.Path, "/api/v3/")
		path = strings.TrimPrefix(path, "/")
		if s, ok := strings.CutPrefix(path, kind+"/"); ok {
			ref = strings.TrimSuffix(s, "/")
		}
	}
	if !uuid.MatchString(ref) {
		return "", fmt.Errorf("expected a %s UUID or matching traQ URL", kind)
	}
	return strings.ToLower(ref), nil
}
