package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// Client is an HTTP client for the minidock daemon. The transport and base URL
// are platform-specific (unix socket on Linux, TCP otherwise); see dial_*.go.
type Client struct {
	http *http.Client
	base string
}

// NewClient returns a client wired to the local daemon.
func NewClient() *Client {
	tr, base := transport()
	return &Client{http: &http.Client{Transport: tr}, base: base}
}

// Endpoint returns a human-readable label for where the daemon is expected.
func (c *Client) Endpoint() string { return endpointLabel() }

// do performs a request and returns the response. On a non-2xx status it reads
// the ErrorResponse and returns it as an error (closing the body). On success
// the caller owns resp.Body and must close it.
func (c *Client) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, c.connErr(err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		var e ErrorResponse
		_ = json.NewDecoder(resp.Body).Decode(&e)
		msg := e.Message
		if msg == "" {
			msg = resp.Status
		}
		return nil, fmt.Errorf("%s", msg)
	}
	return resp, nil
}

func (c *Client) connErr(err error) error {
	return fmt.Errorf("cannot connect to the minidock daemon at %s.\n"+
		"Is 'minidockd' running? Start it (Linux/WSL2) with:  sudo minidockd\n"+
		"  (underlying error: %v)", endpointLabel(), err)
}

// decodeInto runs a request and decodes a JSON response into out.
func (c *Client) decodeInto(ctx context.Context, method, path string, body, out any) error {
	resp, err := c.do(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ----- pings & version ------------------------------------------------------

func (c *Client) Ping(ctx context.Context) error {
	return c.decodeInto(ctx, http.MethodGet, "/_ping", nil, nil)
}

func (c *Client) Version(ctx context.Context) (VersionResponse, error) {
	var v VersionResponse
	err := c.decodeInto(ctx, http.MethodGet, "/version", nil, &v)
	return v, err
}

// ----- images ---------------------------------------------------------------

func (c *Client) ImageList(ctx context.Context) ([]ImageSummary, error) {
	var out []ImageSummary
	err := c.decodeInto(ctx, http.MethodGet, "/images/json", nil, &out)
	return out, err
}

func (c *Client) ImageImport(ctx context.Context, req ImageImportRequest) (ImageSummary, error) {
	var out ImageSummary
	err := c.decodeInto(ctx, http.MethodPost, "/images/import", req, &out)
	return out, err
}

func (c *Client) ImageBuild(ctx context.Context, req ImageBuildRequest) (BuildResponse, error) {
	var out BuildResponse
	err := c.decodeInto(ctx, http.MethodPost, "/images/build", req, &out)
	return out, err
}

func (c *Client) ImageRemove(ctx context.Context, ref string) error {
	return c.decodeInto(ctx, http.MethodPost, "/images/remove", ImageRemoveRequest{Ref: ref}, nil)
}

// ----- containers -----------------------------------------------------------

func (c *Client) ContainerCreate(ctx context.Context, req ContainerCreateRequest) (string, error) {
	var out IDResponse
	err := c.decodeInto(ctx, http.MethodPost, "/containers/create", req, &out)
	return out.ID, err
}

func (c *Client) ContainerStart(ctx context.Context, id string) error {
	return c.decodeInto(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil)
}

func (c *Client) ContainerStop(ctx context.Context, id string, timeoutSeconds int) error {
	return c.decodeInto(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/stop",
		StopRequest{TimeoutSeconds: timeoutSeconds}, nil)
}

func (c *Client) ContainerKill(ctx context.Context, id, signal string) error {
	return c.decodeInto(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/kill",
		KillRequest{Signal: signal}, nil)
}

func (c *Client) ContainerList(ctx context.Context) ([]ContainerSummary, error) {
	var out []ContainerSummary
	err := c.decodeInto(ctx, http.MethodGet, "/containers/json", nil, &out)
	return out, err
}

func (c *Client) ContainerInspect(ctx context.Context, id string) (ContainerInspect, error) {
	var out ContainerInspect
	err := c.decodeInto(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, &out)
	return out, err
}

func (c *Client) ContainerRemove(ctx context.Context, id string) error {
	return c.decodeInto(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/remove", nil, nil)
}

// ContainerLogs returns a stream of the container's output. The caller must
// close it. With follow=true the stream stays open until the container stops.
func (c *Client) ContainerLogs(ctx context.Context, id string, follow bool) (io.ReadCloser, error) {
	path := "/containers/" + url.PathEscape(id) + "/logs"
	if follow {
		path += "?follow=1"
	}
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// ContainerExec runs a command inside a running container and returns its
// combined output stream. The caller must close it.
func (c *Client) ContainerExec(ctx context.Context, id string, cmd []string) (io.ReadCloser, error) {
	resp, err := c.do(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/exec", ExecRequest{Cmd: cmd})
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}
