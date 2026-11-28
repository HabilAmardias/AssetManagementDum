package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"assetregister/internal/controller"
	"assetregister/internal/model"
	"golang.org/x/term"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(os.Args[1:], logger); err != nil {
		var problem *model.Problem
		if errors.As(err, &problem) {
			logger.Error(problem.Message)
		} else {
			// Avoid logging connection strings or values in database errors.
			logger.Error("command failed", "error_type", fmt.Sprintf("%T", err))
		}
		os.Exit(1)
	}
}

func run(args []string, logger *slog.Logger) error {
	if len(args) == 0 {
		return &model.Problem{Message: "Usage: asset-manager migrate | bootstrap | recover-admin | serve | retain-audit"}
	}
	dsn := os.Getenv("ASSET_DATABASE_URL")
	if dsn == "" {
		return &model.Problem{Message: "Set ASSET_DATABASE_URL to a PostgreSQL connection string."}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	store, err := model.Open(pingCtx, dsn)
	cancel()
	if err != nil {
		return &model.Problem{Message: "Could not connect to PostgreSQL. Check ASSET_DATABASE_URL and database availability."}
	}
	defer store.Close()
	command := args[0]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	switch command {
	case "migrate", "retain-audit":
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		if command == "retain-audit" {
			return store.RetainAudit(ctx)
		}
		return store.Migrate(ctx)
	case "bootstrap":
		company := flags.String("company", "", "Company name")
		username := flags.String("username", "", "Administrator username")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		password, err := bootstrapPassword()
		if err != nil {
			return err
		}
		if err := store.Bootstrap(ctx, *company, *username, password); err != nil {
			return err
		}
		logger.Info("Administrator created. Sign in and choose a new password.")
		return nil
	case "recover-admin":
		username := flags.String("username", "", "Existing administrator username")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *username == "" {
			return &model.Problem{Message: "Specify an existing administrator with --username."}
		}
		password, err := bootstrapPassword()
		if err != nil {
			return err
		}
		if err := store.RecoverAdmin(ctx, *username, password); err != nil {
			return err
		}
		logger.Info("Administrator recovery credential issued. Sign in within 24 hours and choose a new password.")
		return nil
	case "serve":
		listen := flags.String("listen", "127.0.0.1:8080", "Loopback HTTP listener")
		local := flags.Bool("local-http", false, "Enable cookie transport over loopback HTTP for development")
		proxy := flags.Bool("trust-proxy", false, "Trust the immediate loopback reverse proxy for client addresses")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		host, _, err := net.SplitHostPort(*listen)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			return &model.Problem{Message: "Choose an IPv4 or IPv6 loopback listen address."}
		}
		handler, err := controller.New(store, controller.Config{SecureCookie: !*local, TrustProxy: *proxy}, logger)
		if err != nil {
			return err
		}
		return serve(ctx, *listen, handler, logger)
	default:
		return &model.Problem{Message: "Unknown command. Use migrate, bootstrap, recover-admin, serve or retain-audit."}
	}
}

func bootstrapPassword() (string, error) {
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, "Temporary administrator password: ")
		password, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		return string(password), err
	}
	password, err := bufio.NewReader(io.LimitReader(os.Stdin, 513)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSuffix(strings.TrimSuffix(password, "\n"), "\r"), nil
}

func serve(ctx context.Context, address string, handler http.Handler, logger *slog.Logger) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 * 1024}
	go func() {
		<-ctx.Done()
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(stopCtx)
	}()
	logger.Info("Web and API listening", "local_url", "http://"+listener.Addr().String())
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
