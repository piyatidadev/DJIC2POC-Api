package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// client calls the C2 HTTP API: the Pilot bind like the H5 page, and the
// admin API when -admin is given.
type client struct {
	base   string
	http   *http.Client
	access string // admin access token
}

func newClient(base string) *client {
	return &client{base: base, http: &http.Client{Timeout: 15 * time.Second}}
}

type apiError struct {
	Status int
	Code   string `json:"code"`
	Msg    string `json:"message"`
}

func (e *apiError) Error() string { return fmt.Sprintf("HTTP %d %s: %s", e.Status, e.Code, e.Msg) }

func (c *client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.access != "" {
		req.Header.Set("Authorization", "Bearer "+c.access)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode >= 300 {
		var e struct {
			Error apiError `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		e.Error.Status = res.StatusCode
		return &e.Error
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (c *client) login(ctx context.Context, user, pass string) error {
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/auth/login", map[string]string{"username": user, "password": pass}, &out); err != nil {
		return fmt.Errorf("admin login: %w", err)
	}
	c.access = out.AccessToken
	return nil
}

func (c *client) createCode(ctx context.Context) (string, error) {
	var out struct {
		Code string `json:"code"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/fleet/enrollments", map[string]bool{"auto_approve": true}, &out); err != nil {
		return "", fmt.Errorf("create pairing code: %w", err)
	}
	return out.Code, nil
}

type bindResult struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	APIHost   string    `json:"api_host"`
	MQTT      struct {
		Host     string `json:"host"`
		Username string `json:"username"`
		Password string `json:"password"`
	} `json:"mqtt"`
	Device struct {
		Status string `json:"status"`
	} `json:"device"`
}

// bind is the H5 page's call. It carries no admin token.
func (c *client) bind(ctx context.Context, code, rcSN, aircraftSN string) (bindResult, error) {
	pilot := &client{base: c.base, http: c.http}
	var out bindResult
	err := pilot.do(ctx, http.MethodPost, "/pilot-api/v1/bind",
		map[string]string{"code": code, "rc_sn": rcSN, "aircraft_sn": aircraftSN}, &out)
	if err != nil {
		return out, fmt.Errorf("bind: %w", err)
	}
	return out, nil
}

// approveIfPending approves a pending device; others are left alone.
func (c *client) approveIfPending(ctx context.Context, sn string) error {
	var d struct {
		Status string `json:"status"`
	}
	for range 10 { // the aircraft row appears once update_topo is handled
		err := c.do(ctx, http.MethodGet, "/api/v1/fleet/devices/"+sn, nil, &d)
		if err == nil {
			break
		}
		var e *apiError
		if !errors.As(err, &e) || e.Status != http.StatusNotFound {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if d.Status != "pending" {
		return nil
	}
	return c.do(ctx, http.MethodPost, "/api/v1/fleet/devices/"+sn+"/approve", map[string]any{}, nil)
}
