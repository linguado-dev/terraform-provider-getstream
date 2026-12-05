package provider

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// The chat SDK (stream-chat-go) has no Video API, so call types go through this small
// client. Like the SDK's STREAM_CHAT_URL, STREAM_VIDEO_URL overrides the base URL (tests).
const (
	defaultVideoBaseURL = "https://video.stream-io-api.com"
	envVideoURL         = "STREAM_VIDEO_URL"
)

type videoClient struct {
	baseURL string
	apiKey  string
	secret  []byte
	http    *http.Client
}

func newVideoClient(apiKey, apiSecret string) *videoClient {
	base := defaultVideoBaseURL
	if v := os.Getenv(envVideoURL); strings.HasPrefix(v, "http") {
		base = strings.TrimRight(v, "/")
	}
	return &videoClient{baseURL: base, apiKey: apiKey, secret: []byte(apiSecret), http: &http.Client{Timeout: 30 * time.Second}}
}

// videoAPIError is a non-2xx answer from the Video API.
type videoAPIError struct {
	StatusCode int    `json:"StatusCode"`
	Code       int    `json:"code"`
	Message    string `json:"message"`
}

func (e *videoAPIError) Error() string {
	return fmt.Sprintf("GetStream video API: HTTP %d (code %d): %s", e.StatusCode, e.Code, e.Message)
}

// notFound: the Video API answers a missing call type with 400 "... does not exist", not 404.
func (e *videoAPIError) notFound() bool {
	return e.StatusCode == http.StatusNotFound ||
		(e.StatusCode == http.StatusBadRequest && strings.Contains(e.Message, "does not exist"))
}

// callTypeResponse is the part of a call type this provider reads.
type callTypeResponse struct {
	Name                 string              `json:"name"`
	Settings             map[string]any      `json:"settings"`
	NotificationSettings map[string]any      `json:"notification_settings"`
	Grants               map[string][]string `json:"grants"`
}

// serverToken is the server-side JWT ({"server": true}, HS256) that Stream accepts.
func (c *videoClient) serverToken() string {
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc.EncodeToString([]byte(`{"server":true}`))
	mac := hmac.New(sha256.New, c.secret)
	mac.Write([]byte(signing))
	return signing + "." + enc.EncodeToString(mac.Sum(nil))
}

func (c *videoClient) do(ctx context.Context, method, path string, body, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	u := c.baseURL + "/api/v2/video" + path + "?api_key=" + url.QueryEscape(c.apiKey)
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		// The URL carries the API key; don't echo it.
		return fmt.Errorf("GetStream video API %s %s: invalid request (check %s)", method, path, envVideoURL)
	}
	req.Header.Set("Authorization", c.serverToken())
	req.Header.Set("stream-auth-type", "jwt")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		// Never surface the URL: it carries the API key.
		if ue, ok := err.(*url.Error); ok {
			return fmt.Errorf("GetStream video API %s %s: %w", method, path, ue.Err)
		}
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		apiErr := &videoAPIError{}
		if json.Unmarshal(raw, apiErr) != nil || apiErr.Message == "" {
			apiErr.Message = strings.TrimSpace(string(raw))
		}
		apiErr.StatusCode = resp.StatusCode
		return apiErr
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func callTypePath(name string) string { return "/calltypes/" + url.PathEscape(name) }

// complete rejects a 2xx answer without the call type in it: an empty base would make
// an update merge into nothing and reset the categories it sends.
func (r *callTypeResponse) complete(op string) (*callTypeResponse, error) {
	if r.Name == "" || r.Settings == nil {
		return nil, fmt.Errorf("GetStream video API %s: response has no call type (name or settings missing)", op)
	}
	return r, nil
}

func (c *videoClient) getCallType(ctx context.Context, name string) (*callTypeResponse, error) {
	var out callTypeResponse
	if err := c.do(ctx, http.MethodGet, callTypePath(name), nil, &out); err != nil {
		return nil, err
	}
	return out.complete("get " + name)
}

func (c *videoClient) createCallType(ctx context.Context, name string) (*callTypeResponse, error) {
	var out callTypeResponse
	if err := c.do(ctx, http.MethodPost, "/calltypes", map[string]any{"name": name}, &out); err != nil {
		return nil, err
	}
	return out.complete("create " + name)
}

// updateCallType sends only the non-nil parts. The API replaces each settings
// category (and each grants role) it receives wholesale, so callers send merged ones.
func (c *videoClient) updateCallType(ctx context.Context, name string, settings, notification map[string]any, grants map[string][]string) (*callTypeResponse, error) {
	body := map[string]any{}
	if settings != nil {
		body["settings"] = settings
	}
	if notification != nil {
		body["notification_settings"] = notification
	}
	if grants != nil {
		body["grants"] = grants
	}
	var out callTypeResponse
	if err := c.do(ctx, http.MethodPut, callTypePath(name), body, &out); err != nil {
		return nil, err
	}
	return out.complete("update " + name)
}

func (c *videoClient) deleteCallType(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, callTypePath(name), nil, nil)
}
