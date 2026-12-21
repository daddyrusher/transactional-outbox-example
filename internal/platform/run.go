package platform

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Program describes one of the executables.
type Program struct {
	Name       string
	HTTPAddr   string // default, see [Config]
	Migrations fs.FS
	// Run does the work until ctx is cancelled by SIGINT or SIGTERM.
	Run func(ctx context.Context, rt Runtime) error
}

// Runtime is what a running program is given. Main cleans it up afterwards.
type Runtime struct {
	Config
	Pool    *pgxpool.Pool
	Metrics *prometheus.Registry
}

// Main runs the program and exits the process if it fails. An argument selects
// something else to do: "migrate" updates the database schema, "healthcheck"
// checks an instance that is already running.
func Main(p Program) {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := p.main(); err != nil {
		slog.Error(p.Name+" failed", "error", err)
		os.Exit(1)
	}
}

func (p Program) main() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	switch command := strings.Join(os.Args[1:], " "); command {
	case "":
		return p.serve(ctx)
	case "migrate":
		return p.migrate(ctx)
	case "healthcheck":
		return CheckHealth(ctx, httpAddr(p.HTTPAddr))
	default:
		return fmt.Errorf("unknown command %q", command)
	}
}

func (p Program) migrate(ctx context.Context) error {
	var env Env
	url := env.Require("DATABASE_URL")
	if err := env.Err(); err != nil {
		return err
	}
	pool, err := OpenPostgres(ctx, url, 0)
	if err != nil {
		return err
	}
	defer pool.Close()
	return Migrate(ctx, pool, p.Migrations)
}

func (p Program) serve(ctx context.Context) error {
	cfg, err := LoadConfig(p.HTTPAddr)
	if err != nil {
		return err
	}

	stopTracing, err := SetupTracing(ctx, p.Name)
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := stopTracing(ctx); err != nil {
			slog.ErrorContext(ctx, "stop tracing", "error", err)
		}
	}()

	pool, err := OpenPostgres(ctx, cfg.DatabaseURL, 0)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := CheckSchema(ctx, pool, p.Migrations); err != nil {
		return fmt.Errorf("check schema: %w", err)
	}

	metrics := prometheus.NewRegistry()
	metrics.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return p.Run(ctx, Runtime{Config: cfg, Pool: pool, Metrics: metrics})
}
