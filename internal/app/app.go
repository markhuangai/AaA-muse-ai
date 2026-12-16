package app

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/markhuangai/AaA-muse-ai/internal/auth"
	"github.com/markhuangai/AaA-muse-ai/internal/config"
	"github.com/markhuangai/AaA-muse-ai/internal/diagnostics"
	"github.com/markhuangai/AaA-muse-ai/internal/httpapi"
	"github.com/markhuangai/AaA-muse-ai/internal/media"
	"github.com/markhuangai/AaA-muse-ai/internal/service"
	"github.com/markhuangai/AaA-muse-ai/internal/sqlite"
)

type Repository interface {
	service.WorkerRepository
	service.InferenceRepository
	service.PortalBrowserRepository
	Bootstrap(context.Context) error
	Ping(context.Context) error
	Close()
}
type Dependencies struct {
	DatabasePath   string
	MediaDir       string
	ReadFile       func(string) ([]byte, error)
	LookupEnv      func(string) (string, bool)
	Random         io.Reader
	Now            func() time.Time
	Sleep          func(context.Context, time.Duration) error
	Wait           func(context.Context, time.Duration) error
	Files          diagnostics.Files
	mounts         mountFilesystem
	PortalAssets   fs.FS
	ClientKeyFile  func(string, func(string) (string, bool), config.Config) *config.ClientKeyFile
	OpenDB         func(context.Context, string) (Repository, error)
	Listen         func(string, string) (net.Listener, error)
	Stdout, Stderr io.Writer
}

func Production(stdout, stderr io.Writer) Dependencies {
	return Dependencies{DatabasePath: sqlite.Path, MediaDir: "/var/lib/aaa-muse-ai/media", ReadFile: os.ReadFile, LookupEnv: os.LookupEnv, Random: rand.Reader, Now: time.Now, Sleep: sleep, Wait: sleep, Files: diagnostics.OSFiles{}, mounts: osMountFilesystem{}, PortalAssets: os.DirFS("/usr/share/aaa-muse-ai/portal"), ClientKeyFile: config.NewClientKeyFile, OpenDB: func(ctx context.Context, u string) (Repository, error) {
		repo, err := sqlite.Open(ctx, u)
		if err != nil {
			return nil, err
		}
		return repo, nil
	}, Listen: net.Listen, Stdout: stdout, Stderr: stderr}
}
func sleep(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func Run(ctx context.Context, args []string, build service.Build, d Dependencies) (exitCode int) {
	build = build.Normalized()
	operation := fmt.Sprintf("startup-%d", d.Now().UnixNano())
	var stderrMu sync.Mutex
	fatal := func(event, cause string, attrs []any) {
		stderrMu.Lock()
		defer stderrMu.Unlock()
		emergency(d.Stderr, event, cause, append([]any{"operation_id", operation, "revision", build.Revision, "version", build.Version}, attrs...))
	}
	flags := flag.NewFlagSet("aaa-muse-ai", flag.ContinueOnError)
	if !build.Valid() {
		fatal("build.rejected", "invalid_release_metadata", nil)
		return 1
	}
	if len(args) > 0 && args[0] == "prepare-mounts" {
		paths := []string{filepath.Dir(d.DatabasePath), d.MediaDir, config.Defaults().Diagnostics.Directory}
		return runMountPreparation(args[1:], build.Revision, config.DefaultPath, paths, d)
	}
	if len(args) > 0 && args[0] == "serve" {
		if len(args) != 1 {
			fatal("config.rejected", "invalid_arguments", nil)
			return 1
		}
		if os.Geteuid() != 0 {
			fatal("mounts.prepare_failed", "root_bootstrap_required", []any{"stage", "check_identity", "target", filepath.Dir(config.DefaultPath),
				"reason", "root_bootstrap_required", "expected", 0, "observed", os.Geteuid(), "corrective_action", mountCorrection("root_bootstrap_required")})
			return 1
		}
		mounts := composeMounts{
			roots: [4]mountTarget{
				{path: filepath.Dir(config.DefaultPath), mode: 0700},
				{path: filepath.Dir(d.DatabasePath), mode: 0700},
				{path: d.MediaDir, mode: 0700},
				{path: config.Defaults().Diagnostics.Directory, mode: 0700},
			},
			configFile: filepath.Base(config.DefaultPath),
			database:   filepath.Base(d.DatabasePath),
		}
		bootstrap := slog.New(slog.NewJSONHandler(d.Stdout, nil)).With("operation_id", operation, "revision", build.Revision, "version", build.Version)
		lock, ok := mounts.prepare(ctx, bootstrap, fatal, dropComposeRoot)
		if !ok {
			return 1
		}
		defer lock.Close()
		args = args[1:]
	}
	flags.SetOutput(io.Discard)
	path := flags.String("config", config.DefaultPath, "Configuration path")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		fatal("config.rejected", "invalid_arguments", nil)
		return 1
	}
	c, err := config.Load(d.ReadFile, d.LookupEnv, *path)
	if err != nil {
		var ce *config.Error
		_ = errors.As(err, &ce)
		attrs := []any{}
		if ce != nil {
			attrs = []any{"field", ce.Field, "reason", ce.Reason, "line", ce.Line, "column", ce.Column}
			if ce.Reason == "read_failed" {
				expectedPath := "custom"
				if *path == config.DefaultPath {
					expectedPath = config.DefaultPath
				}
				attrs = append(attrs, "config_path", expectedPath, "read_cause", fileErrorReason(err))
			}
		}
		fatal("config.rejected", "startup_stopped", attrs)
		return 1
	}
	generated, err := auth.ManagementKey(&c, d.Random)
	if err != nil {
		fatal("config.rejected", "key_generation_failed", nil)
		return 1
	}
	instance, err := auth.ID(d.Random)
	if err != nil {
		fatal("startup.failed", "identifier_generation_failed", nil)
		return 1
	}
	store, err := diagnostics.Open(d.Files, c.Diagnostics.Directory, instance, d.Now, time.Duration(c.Diagnostics.RetentionDays)*24*time.Hour, c.Diagnostics.MaxBytes)
	if err != nil {
		fatal("diagnostics.capture_failed", diagnostics.Cause(err), []any{"instance_id", instance})
		return 1
	}
	failed := make(chan struct{})
	var failOnce sync.Once
	failCapture := func(err error) {
		failOnce.Do(func() {
			fatal("diagnostics.capture_failed", diagnostics.Cause(err), []any{"instance_id", instance})
			close(failed)
		})
	}
	defer func() {
		if err := store.Close(); err != nil {
			failCapture(err)
			exitCode = 1
		}
	}()
	store.StartMaintenance(250*time.Millisecond, failCapture)
	current := func() *config.Config { return &c }
	var clientKeys *config.ClientKeyFile
	if d.ClientKeyFile != nil {
		clientKeys = d.ClientKeyFile(*path, d.LookupEnv, c)
		current = clientKeys.Current
	}
	redactor := diagnostics.NewLiveRedactor(current)
	logger := diagnostics.NewLogger(d.Stdout, store, level(c.Diagnostics.Level), redactor, d.Now, failCapture).With("instance_id", instance, "revision", build.Revision, "dirty", build.Dirty)
	startup := logger.With("operation_id", operation)
	startup.Info("config.loaded", "configuration", c, "management_key_source", map[bool]string{true: "generated", false: "configured"}[generated])
	select {
	case <-failed:
		return 1
	default:
	}
	repo, err := connect(ctx, d, startup)
	if err != nil {
		return 1
	}
	defer repo.Close()
	oauthStore, oauthStoreAvailable := repo.(*sqlite.Repository)
	if oauthStoreAvailable {
		if err := service.ValidateOAuthCredentialNamespaces(ctx, startup, oauthStore, &c); err != nil {
			return 1
		}
	}
	authority := auth.NewWithConfiguration(current)
	portal := service.NewPortal(authority, d.Random, d.Now)
	if err = portal.ConfigureBrowser(ctx, startup, repo, string(c.Portal.Password)); err != nil {
		return 1
	}
	broker := service.NewBroker(repo, d.Random, d.Now, d.Wait)
	if d.MediaDir != "" {
		broker.Media = media.New(d.MediaDir)
		if err = broker.Media.PrepareNamespace(); err != nil {
			startup.Error("media.namespace_rejected", "configured_media_directory", d.MediaDir, "cause", err.Error(),
				"corrective_action", "mount a separate private major-1 media directory; do not clear the old installation")
			return 1
		}
	}
	if err = broker.EnableUpdates(ctx, startup, instance, build.UpdateTarget()); err != nil {
		return 1
	}
	if err = broker.Recover(ctx, startup); err != nil {
		return 1
	}
	select {
	case <-failed:
		return 1
	default:
	}
	if err := broker.CleanupMedia(ctx, startup); err != nil {
		startup.Error("media.cleanup_failed", "stage", "startup", "cause", err.Error())
		return 1
	}
	listener, err := d.Listen("tcp", c.Server.Listen)
	if err != nil {
		startup.Error("server.listen_failed", "cause", "listen_failed", "listen", c.Server.Listen)
		return 1
	}
	defer listener.Close()
	select {
	case <-failed:
		return 1
	default:
	}
	if generated {
		if _, err = fmt.Fprintln(d.Stdout, "MANAGEMENT_KEY="+string(c.Management.Key)); err != nil {
			fatal("startup.failed", "key_output_failed", []any{"instance_id", instance})
			return 1
		}
	}
	svc := service.New(repo, c, build, instance, d.Now, logger)
	svc.UseConfiguration(current)
	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	handler := &httpapi.Handler{Service: svc, Workers: service.NewWorkers(repo, authority, d.Random, d.Now), Broker: broker, Authority: authority, Exporter: store, Logger: logger, Redactor: redactor, ClientKeys: clientKeys, Random: d.Random, Now: d.Now, Failed: failed}
	if oauthStoreAvailable {
		handler.CheckOAuthCredential = func(ctx context.Context, value string) (bool, error) {
			return service.OAuthCredentialCollision(ctx, oauthStore, value)
		}
	}
	origin := c.MCPOAuth.Origin
	if oauthStoreAvailable && clientKeys != nil {
		// Retire previously linked credentials on observed key changes even
		// while the OAuth routes and tool metadata are disabled.
		oauth := service.NewOAuth(origin, oauthStore, clientKeys, d.Random)
		if err := oauth.Observe(ctx, startup); err != nil {
			startup.Error("oauth.failed", "phase", "startup", "cause", "key_reconciliation_failed")
			return 1
		}
		handler.ObserveOAuthKeys = oauth.Observe
		if origin != "" {
			handler.EnableOAuth(origin, oauth)
			startup.Info("oauth.configured", "issuer", origin, "audience", origin+"/mcp", "idle_hours", 720)
		}
	} else if origin != "" {
		startup.Error("oauth.failed", "phase", "startup", "cause", "oauth_dependencies_unavailable")
		return 1
	}
	handler.InitMCP()
	handler.Portal = portal
	handler.Assets = d.PortalAssets
	startup.Info("portal.configured", "effective_settings", service.PortalSettings(), "bearer_session_scope", "process_memory",
		"browser_session_scope", "shared_sqlite", "browser_storage", "http_only_cookie")
	handler.Setup = service.NewSetup(handler.Workers, svc.Build().WorkerPackage)
	server := &http.Server{Handler: handler, BaseContext: func(net.Listener) context.Context { return serveCtx }, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 * 1024, ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelError)}
	brokerDone := make(chan struct{})
	go func() { defer close(brokerDone); broker.Run(serveCtx, logger) }()
	result := make(chan error, 1)
	go func() { result <- server.Serve(listener) }()
	startup.Info("server.started", "listen", c.Server.Listen, "schema_version", sqlite.SchemaVersion)
	code := 0
	select {
	case <-ctx.Done():
	case <-failed:
		code = 1
	case err = <-result:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server.failed", "cause", "serve_failed")
			code = 1
		}
	}
	cancelServe()
	stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err = server.Shutdown(stop); err != nil {
		_ = server.Close()
		logger.Error("server.shutdown_failed", "cause", "shutdown_timeout")
		code = 1
	}
	select {
	case <-brokerDone:
	case <-stop.Done():
		logger.Error("inference.shutdown_failed", "cause", "shutdown_timeout")
		code = 1
	}
	logger.Info("server.stopped", "exit_code", code)
	select {
	case <-failed:
		return 1
	default:
	}
	return code
}

func connect(ctx context.Context, d Dependencies, logger *slog.Logger) (Repository, error) {
	logger = logger.With("database_engine", "sqlite", "sqlite_version", sqlite.EngineVersion, "database_file", filepath.Base(d.DatabasePath))
	for attempt := 1; attempt <= 3; attempt++ {
		started := d.Now()
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		repo, err := d.OpenDB(bounded, d.DatabasePath)
		if err == nil {
			err = repo.Bootstrap(bounded)
		}
		cancel()
		if err == nil {
			logger.Info("db.connected", "attempt", attempt, "schema_version", sqlite.SchemaVersion, "journal_mode", "wal", "synchronous", "full", "foreign_keys", true, "busy_timeout_ms", sqlite.BusyTimeoutMS, "duration_ms", d.Now().Sub(started).Milliseconds())
			return repo, nil
		}
		if repo != nil {
			repo.Close()
		}
		failure := sqlite.Classify(err)
		logger.Debug("db.exchange_failed", "attempt", attempt, "cause", failure.Reason, "sqlite_code", failure.Code, "phase", failure.Phase, "transaction_outcome", failure.Outcome, "detail", failure.Detail(), "expected", failure.Expected, "observed", failure.Observed, "duration_ms", d.Now().Sub(started).Milliseconds())
		retry := failure.Reason == "database_busy" || failure.Reason == "database_unavailable" || failure.Reason == "database_operation_failed"
		if !retry || attempt == 3 || ctx.Err() != nil {
			event := "db.connect_failed"
			if failure.Reason == "fresh_store_required" {
				logger.Error("db.fresh_store_required", "configured_database", d.DatabasePath, "observed", failure.Observed,
					"corrective_action", "Keep this legacy installation and its files unchanged. Use a separate major-1 configuration, database directory, and media mount.")
			}
			if failure.Reason == "schema_version_incompatible" || failure.Reason == "migration_checksum_mismatch" || failure.Reason == "database_schema_unrecognized" || failure.Reason == "fresh_store_required" {
				event = "db.migration_failed"
			}
			logger.Error(event, "cause", failure.Reason, "attempt", attempt, "sqlite_code", failure.Code, "phase", failure.Phase, "transaction_outcome", failure.Outcome, "expected", failure.Expected, "observed", failure.Observed, "duration_ms", d.Now().Sub(started).Milliseconds(), "outcome", "startup_stopped")
			return nil, err
		}
		delay := time.Duration(attempt) * time.Second
		logger.Warn("db.retry_scheduled", "cause", failure.Reason, "sqlite_code", failure.Code, "phase", failure.Phase, "attempt", attempt, "delay_ms", delay.Milliseconds(), "duration_ms", d.Now().Sub(started).Milliseconds())
		if err = d.Sleep(ctx, delay); err != nil {
			logger.Error("db.connect_failed", "cause", "startup_cancelled", "attempt", attempt, "outcome", "startup_stopped")
			return nil, err
		}
	}
	return nil, errors.New("database_startup_failed")
}

func level(value string) slog.Level {
	switch value {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
func emergency(out io.Writer, event, cause string, attrs []any) {
	slog.New(slog.NewJSONHandler(out, nil)).Error(event, append([]any{"cause", cause, "outcome", "stopped"}, attrs...)...)
}
