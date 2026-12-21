package platform

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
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
	Run func(ctx context.Context, env Env) error
}

// Env is what a running program is given. Main cleans it up after Run returns.
type Env struct {
	Config
	Pool    *pgxpool.Pool
	Metrics *prometheus.Registry
}

// Main runs the program and exits the process if it fails. Called with the
// argument "healthcheck", it checks an instance that is already running.
func Main(p Program) {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := p.main(); err != nil {
		slog.Error(p.Name+" failed", "error", err)
		os.Exit(1)
	}
}

func (p Program) main() error {
	cfg, err := LoadConfig(p.HTTPAddr)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		return CheckHealth(ctx, cfg.HTTPAddr)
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

	pool, err := OpenPostgres(ctx, cfg.DatabaseURL, p.Migrations)
	if err != nil {
		return err
	}
	defer pool.Close()

	metrics := prometheus.NewRegistry()
	metrics.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return p.Run(ctx, Env{Config: cfg, Pool: pool, Metrics: metrics})
}
