/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.

	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/openperouter/openperouter/internal/buildversion"
	"github.com/openperouter/openperouter/internal/frr/liveness"
	"github.com/openperouter/openperouter/internal/frr/vtysh"
	"github.com/openperouter/openperouter/internal/frrconfig"
	"github.com/openperouter/openperouter/internal/logging"
)

type Args struct {
	bindAddress     string
	frrConfigPath   string
	logLevel        string
	unixSocket      string
	watchfrrPidFile string
	vtyshTimeout    time.Duration
}

const defaultWatchFRRPidFile = "/var/run/frr/watchfrr.pid"

func main() {
	args := Args{}
	flag.StringVar(&args.bindAddress, "bindaddress", "0.0.0.0:9080", "The address the reloader endpoint binds to. ")
	flag.StringVar(&args.unixSocket, "unixsocket", "", "Unix socket path to listen on")
	flag.StringVar(&args.logLevel, "loglevel", "info", "The log level of the process")
	flag.StringVar(&args.frrConfigPath, "frrconfig", "/etc/frr/frr.conf", "The path the frr configuration is at")
	flag.DurationVar(&args.vtyshTimeout, "vtysh-timeout", vtysh.DefaultTimeout,
		"Timeout for vtysh commands used in health checks")
	flag.StringVar(&args.watchfrrPidFile, "watchfrr-pid-file",
		defaultWatchFRRPidFile, "The path of the watchfrr pid file")
	flag.Parse()

	_, err := logging.New(args.logLevel)
	if err != nil {
		fmt.Println("failed to init logger", err)
	}

	if args.unixSocket == "" {
		fmt.Println("error: unixsocket parameter is required")
		os.Exit(1)
	}

	slog.Info("version", "version", buildversion.Version())
	slog.Info("arguments", "args", fmt.Sprintf("%+v", args))
	slog.Info("listening", "address", args.bindAddress)

	if err := serveReload(args); err != nil {
		log.Fatal(err)
	}
}

func serveReload(args Args) error {
	if err := removeFile(args.unixSocket); err != nil {
		return fmt.Errorf("failed to remove unix socket %s: %w", args.unixSocket, err)
	}

	listener, err := net.Listen("unix", args.unixSocket)
	if err != nil {
		return fmt.Errorf("failed to listen on unix socket %s: %w", args.unixSocket, err)
	}

	var reloadMu sync.Mutex
	serialize := func(handler http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			reloadMu.Lock()
			defer reloadMu.Unlock()
			handler(w, r)
		}
	}
	zebra := vtysh.NewDaemonCLIWithTimeout(args.vtyshTimeout, "zebra")
	unixServer := newServer(
		[]handlerConfig{
			{pattern: "/", handler: serialize(reloadHandler(args.frrConfigPath))},
			{pattern: "/srv6-source", handler: serialize(srv6SourceHandler(zebra))},
		},
	)

	watchfrrCli := vtysh.NewDaemonCLIWithTimeout(args.vtyshTimeout, "watchfrr")
	healthServer := newServer(
		[]handlerConfig{
			{
				pattern: "/healthz",
				handler: health(func() error {
					return liveness.WatchFRR(args.watchfrrPidFile,
						watchfrrCli,
						liveness.ProcessAlive,
					)
				}),
			},
			{
				pattern: "/readyz",
				handler: health(func() error {
					return liveness.WatchFRRReady(args.watchfrrPidFile,
						watchfrrCli,
						liveness.ProcessAlive,
					)
				}),
			},
		},
		withEndpoint(args.bindAddress),
	)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	serverErr := make(chan error, 1)
	go func() {
		slog.Info("starting reloader server", "socket", args.unixSocket)
		if err := unixServer.Serve(listener); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
	}()

	go func() {
		slog.Info("starting health server", "address", args.bindAddress)
		if err := healthServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
	}()

	select {
	case <-ctx.Done():
		slog.Info("received signal, shutting down gracefully")

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := unixServer.Shutdown(shutdownCtx); err != nil {
			slog.Error("error during unix server shutdown", "error", err)
		}
		if err := healthServer.Shutdown(shutdownCtx); err != nil {
			slog.Error("error during health server shutdown", "error", err)
		}

		if err := removeFile(args.unixSocket); err != nil {
			slog.Error("failed to remove unix socket", "socket", args.unixSocket, "error", err)
			return err
		}
		return nil
	case err := <-serverErr:
		return err
	}
}

func removeFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		slog.Info("file already removed", "file", path)
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to remove file %s: %w", path, err)
	}

	slog.Info("removed file", "file", path)
	return nil
}

var updateConfig = frrconfig.Update

func reloadHandler(frrConfigPath string) func(w http.ResponseWriter, req *http.Request) {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "invalid method", http.StatusBadRequest)
			return
		}
		slog.Info("reload handler", "event", "received request")
		err := updateConfig(frrConfigPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		slog.Info("reload handler", "event", "reload successful")
	}
}

func srv6SourceHandler(zebra vtysh.Cli) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "invalid method", http.StatusMethodNotAllowed)
			return
		}
		result, err := zebra("show segment-routing srv6 manager json")
		if err != nil {
			http.Error(w, "read zebra SRv6 manager", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(result))
	}
}

func health(handler liveness.CheckFn) func(w http.ResponseWriter, req *http.Request) {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			http.Error(w, "invalid method", http.StatusMethodNotAllowed)
			return
		}

		if err := handler(); err != nil {
			slog.Error("health check failed", "error", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
		_, err := w.Write([]byte("ok"))
		if err != nil {
			slog.Info("health check write failed", "error", err)
		}
	}
}

type handlerConfig struct {
	pattern string
	handler func(http.ResponseWriter, *http.Request)
}

type serverOption func(*http.Server)

func newServer(handlers []handlerConfig, opts ...serverOption) *http.Server {
	const defaultTimeout = 1 * time.Second

	mux := http.NewServeMux()
	for _, h := range handlers {
		mux.HandleFunc(h.pattern, h.handler)
	}

	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: defaultTimeout,
	}

	for _, opt := range opts {
		opt(server)
	}
	return server
}

func withEndpoint(addr string) serverOption {
	return func(server *http.Server) {
		server.Addr = addr
	}
}
