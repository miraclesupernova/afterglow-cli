package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// apiClient calls the public /v1 API with a secret or restricted key.
type apiClient struct {
	base *url.URL
	key  string
	http *http.Client
}

// apiError is the API's error envelope.
type apiError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *apiError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// code is the API error code of err, or "".
func code(err error) string {
	if e, ok := errors.AsType[*apiError](err); ok {
		return e.Code
	}
	return ""
}

func newAPIClient(base, key string, hc *http.Client) (*apiClient, error) {
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("the API URL %q must be an http or https URL with a host", base)
	}
	if u.Scheme == "http" && !loopback(u.Hostname()) {
		return nil, fmt.Errorf("the API URL %q must use https, or the API key would travel unencrypted", base)
	}
	if key == "" {
		return nil, errors.New("no API key. Set AFTERGLOW_API_KEY to a secret key, or to a restricted key with releases:write")
	}
	return &apiClient{base: u, key: key, http: hc}, nil
}

// loopback reports whether host is this machine, the only place plain http
// is allowed (a local API while developing).
func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// do sends method path with body as JSON (nil for none) and decodes the
// response into out (nil to discard it).
func (c *apiClient) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.String()+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		var env struct {
			Error apiError `json:"error"`
		}
		_ = json.Unmarshal(data, &env)
		env.Error.Status = res.StatusCode
		return &env.Error
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

// JSON types for the API responses the CLI reads.

type artifactJSON struct {
	ID       string `json:"id"`
	Platform string `json:"platform"`
	Arch     string `json:"arch"`
	FileName string `json:"file_name"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	State    string `json:"state"`
	Failure  string `json:"failure"`
	Sparkle  string `json:"sparkle_signature"`
}

type releaseJSON struct {
	ID        string         `json:"id"`
	Version   string         `json:"version"`
	State     string         `json:"state"`
	Public    bool           `json:"public"`
	Artifacts []artifactJSON `json:"artifacts"`
}

type uploadJSON struct {
	UploadID string `json:"upload_id"`
	PartSize int64  `json:"part_size"`
	Parts    []struct {
		Number int    `json:"number"`
		URL    string `json:"url"`
	} `json:"parts"`
}

type uploadAnswer struct {
	Artifact artifactJSON `json:"artifact"`
	Upload   uploadJSON   `json:"upload"`
}
