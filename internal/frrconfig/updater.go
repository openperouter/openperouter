// SPDX-License-Identifier:Apache-2.0

package frrconfig

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"
)

func UpdaterForSocket(socketPath, configFile string) func(context.Context, string) error {
	return func(ctx context.Context, config string) error {
		updaterClient := func(ctx context.Context) error {
			client := socketClient(socketPath)

			slog.InfoContext(ctx, "updater requesting update", "socket", socketPath)
			defer slog.InfoContext(ctx, "updater update requested")

			res, err := client.Post("http://unix/", "", nil)
			if err != nil {
				return fmt.Errorf("failed to reload against socket %s: %w", socketPath, err)
			}
			defer func() {
				if err := res.Body.Close(); err != nil {
					slog.ErrorContext(ctx, "failed to close res body", "error", err)
				}
			}()
			if res.StatusCode != http.StatusOK {
				return fmt.Errorf("failed to reload against socket %s, status %d", socketPath, res.StatusCode)
			}
			return nil
		}

		slog.InfoContext(ctx, "updater writing frr file", "file", configFile)
		err := os.WriteFile(configFile, []byte(config), 0600)
		if err != nil {
			return fmt.Errorf("failed to write the config to %s", configFile)
		}
		return updaterClient(ctx)
	}
}

// ConfiguredSRv6Source reads Zebra's accepted source from the private reloader socket.
func ConfiguredSRv6Source(ctx context.Context, socket string) (net.IP, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/srv6-source", nil)
	if err != nil {
		return nil, err
	}
	client := socketClient(socket)
	defer client.CloseIdleConnections()
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := res.Body.Close(); err != nil {
			slog.Error("close Zebra source response", "err", err)
		}
	}()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read zebra SRv6 source: %s", res.Status)
	}
	return ParseConfiguredSRv6Source(res.Body)
}

// ParseConfiguredSRv6Source reads the source from Zebra's SRv6 manager JSON.
func ParseConfiguredSRv6Source(r io.Reader) (net.IP, error) {
	var reply struct {
		Parameters struct {
			Encapsulation struct {
				SourceAddress struct{ Configured string }
			}
		}
	}
	if err := json.NewDecoder(r).Decode(&reply); err != nil {
		return nil, err
	}
	value := reply.Parameters.Encapsulation.SourceAddress.Configured
	ip := net.ParseIP(value)
	if ip == nil || ip.To4() != nil {
		return nil, fmt.Errorf("invalid configured SRv6 source %q", value)
	}
	return ip, nil
}

func socketClient(path string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}}
}
