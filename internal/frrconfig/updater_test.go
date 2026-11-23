// SPDX-License-Identifier:Apache-2.0

package frrconfig

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestUpdaterForSocket(t *testing.T) {
	tmpfile, err := os.CreateTemp("", "config")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer func() {
		if err := os.Remove(tmpfile.Name()); err != nil {
			t.Fatalf("failed to remove temp file: %v", err)
		}
	}()

	// Create a temporary socket
	socketPath := "/tmp/test_socket"
	defer func() {
		_ = os.Remove(socketPath)
	}()

	// Create a unix socket server
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("failed to create unix socket: %v", err)
	}
	defer func() {
		_ = listener.Close()
	}()

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST request, got %s", r.Method)
		}
		w.WriteHeader(http.StatusOK)
	})

	server := &http.Server{Handler: handler}
	go func() {
		_ = server.Serve(listener)
	}()
	defer func() {
		_ = server.Close()
	}()

	updater := UpdaterForSocket(socketPath, tmpfile.Name())

	err = updater(context.Background(), "test config")
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}

	content, err := os.ReadFile(tmpfile.Name())
	if err != nil {
		t.Fatalf("failed to read temp file: %v", err)
	}
	expectedContent := "test config"
	if string(content) != expectedContent {
		t.Errorf("expected content %q, got %q", expectedContent, string(content))
	}
}

func TestConfiguredSRv6Source(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{"configured", `{"parameters":{"encapsulation":{"sourceAddress":{"configured":"2001:db8::1"}}}}`, "2001:db8::1", http.StatusOK},
		{"cleared", `{"parameters":{"encapsulation":{"sourceAddress":{"configured":"::"}}}}`, "::", http.StatusOK},
		{"missing", "{}", "", http.StatusOK},
		{"malformed", "{", "", http.StatusOK},
		{"unavailable", "", "", http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "opr-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.RemoveAll(dir); err != nil {
					t.Error(err)
				}
			})
			path := filepath.Join(dir, "r.sock")
			listener, err := net.Listen("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/srv6-source" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})}
			go func() {
				if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
					t.Error(err)
				}
			}()
			t.Cleanup(func() {
				if err := server.Close(); err != nil {
					t.Error(err)
				}
			})
			ip, err := ConfiguredSRv6Source(t.Context(), path)
			if tc.want == "" {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil || ip.String() != tc.want {
				t.Fatalf("got %s, %v", ip, err)
			}
		})
	}
}
