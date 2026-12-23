// Copyright IBM Corp. 2021, 2025
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestNewInjectsBearerAndUserAgent(t *testing.T) {
	var gotAuth, gotUA, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()

	c, err := New(srv.URL, "secret-key", "1.2.3")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	resp, err := c.Gen.ApiKeysListApiKeysEndpointWithResponse(context.Background())
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if resp.HTTPResponse.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.HTTPResponse.StatusCode)
	}
	if gotAuth != "Bearer secret-key" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer secret-key")
	}
	if gotUA != "terraform-provider-agentops/1.2.3" {
		t.Errorf("User-Agent = %q, want %q", gotUA, "terraform-provider-agentops/1.2.3")
	}
	if gotPath != "/api/v1/api-keys" {
		t.Errorf("path = %q, want %q", gotPath, "/api/v1/api-keys")
	}
}

func TestCheck(t *testing.T) {
	if err := Check(&http.Response{StatusCode: 204}, nil); err != nil {
		t.Errorf("Check(204) = %v, want nil", err)
	}
	if err := Check(nil, nil); err == nil {
		t.Error("Check(nil) = nil, want error")
	}

	err := Check(&http.Response{StatusCode: 404}, []byte(`{"detail":"nope"}`))
	if err == nil {
		t.Fatal("Check(404) = nil, want error")
	}
	if !IsNotFound(err) {
		t.Errorf("IsNotFound(%v) = false, want true", err)
	}

	apiErr, ok := err.(*APIError)
	if !ok {
		t.Fatalf("error type = %T, want *APIError", err)
	}
	if apiErr.StatusCode != 404 {
		t.Errorf("StatusCode = %d, want 404", apiErr.StatusCode)
	}

	if IsNotFound(Check(&http.Response{StatusCode: 500}, nil)) {
		t.Error("IsNotFound(500) = true, want false")
	}
}

func TestPostSendsAuthAndSurfacesErrors(t *testing.T) {
	var gotAuth, gotUA, gotMethod, gotPath string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotUA, gotMethod, gotPath = r.Header.Get("Authorization"), r.Header.Get("User-Agent"), r.Method, r.URL.Path
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"detail":"archive the agent before deleting it"}`))
	}))
	defer srv.Close()

	c, err := New(srv.URL, "secret-key", "1.2.3")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := c.Post(context.Background(), "/api/v1/hosted-agents/acme/triage/archive"); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/api/v1/hosted-agents/acme/triage/archive" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer secret-key" {
		t.Errorf("Authorization = %q, want %q", gotAuth, "Bearer secret-key")
	}
	if gotUA != "terraform-provider-agentops/1.2.3" {
		t.Errorf("User-Agent = %q, want %q", gotUA, "terraform-provider-agentops/1.2.3")
	}

	status = http.StatusConflict
	err = c.Post(context.Background(), "/api/v1/hosted-agents/acme/triage/archive")
	if !IsConflict(err) {
		t.Fatalf("IsConflict(%v) = false, want true", err)
	}
	// Resources wrap this error before it reaches IsConflict again.
	if !IsConflict(fmt.Errorf("delete refused: %w", err)) {
		t.Error("IsConflict does not see through a wrapped error")
	}
	if IsNotFound(err) {
		t.Error("IsNotFound(409) = true, want false")
	}
}

func TestJSONRoundTripsAndSurfacesErrors(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-key" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("headers = %v", r.Header)
		}
		w.WriteHeader(status)
		_, _ = io.Copy(w, r.Body)
	}))
	defer srv.Close()

	c, err := New(srv.URL, "secret-key", "1.2.3")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	in, out := map[string]bool{"granted": true}, map[string]bool{}
	if err := c.JSON(context.Background(), http.MethodPut, "/api/v1/x", in, &out); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if !out["granted"] {
		t.Errorf("out = %v, want the echoed body", out)
	}

	status = http.StatusConflict
	if err := c.JSON(context.Background(), http.MethodPut, "/api/v1/x", in, &out); !IsConflict(err) {
		t.Errorf("IsConflict(%v) = false, want true", err)
	}
}

func TestJSONSendsPostOnce(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		in           any
		dropResponse bool
		wantAttempts int32
		wantErr      bool
	}{
		{name: "POST with a body, 5xx", method: http.MethodPost, in: map[string]string{"name": "x"}, wantAttempts: 1, wantErr: true},
		{name: "POST without a body, 5xx", method: http.MethodPost, wantAttempts: 1, wantErr: true},
		{name: "POST, response lost", method: http.MethodPost, dropResponse: true, wantAttempts: 1, wantErr: true},
		{name: "PUT is retried", method: http.MethodPut, wantAttempts: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var attempts atomic.Int32
			// Only the first attempt fails, so a retry would show up as a success.
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if attempts.Add(1) > 1 {
					return
				}
				if tc.dropResponse {
					panic(http.ErrAbortHandler)
				}
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer srv.Close()

			c, err := New(srv.URL, "secret-key", "1.2.3")
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			err = c.JSON(context.Background(), tc.method, "/api/v1/x", tc.in, nil)
			if (err != nil) != tc.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got := attempts.Load(); got != tc.wantAttempts {
				t.Errorf("attempts = %d, want %d", got, tc.wantAttempts)
			}
		})
	}
}
