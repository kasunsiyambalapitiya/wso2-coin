// Copyright (c) 2026 WSO2 LLC. (https://www.wso2.com).
//
// WSO2 LLC. licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

// Command server runs the Swag Store API. main.go is the composition root:
// config, database, upstream clients, handlers, route table, middleware chain,
// jobs and graceful shutdown.
package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // STORE_TIMEZONE must load even on an image without zoneinfo

	"github.com/gin-gonic/gin"
	_ "github.com/go-sql-driver/mysql"
	"github.com/golang-jwt/jwt/v5"

	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/assets"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/checkout"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/coins"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/handler"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/hr"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/jobs"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/middleware"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/migrate"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/swag-store/backend/migrations"
)

func main() {
	middleware.ConfigureLogger()
	if err := run(); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

// warnLiveEmail logs once, at startup, that emails go to their real recipients: email is configured and
// EMAIL_DEBUG_RECIPIENTS is unset, as it is in production only. A set list is never empty here: loadConfig refuses
// one with no address.
func warnLiveEmail(cfg *Config) {
	if cfg.Email.BaseURL != "" && len(cfg.EmailDebug) == 0 {
		slog.Warn("EMAIL_DEBUG_RECIPIENTS is unset: emails go to their real recipients (set it in every non-production environment)")
	}
}

func run() error {
	if err := loadDotEnv(".env"); err != nil {
		return err
	}
	cfg, err := loadConfig(os.LookupEnv)
	if err != nil {
		return err
	}
	if !cfg.Auth.ValidatorEnabled {
		slog.Warn("AUTH_TOKEN_VALIDATOR_ENABLED=false: tokens are decoded without a signature check (local only)")
	}
	warnLiveEmail(cfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := openDB(ctx, cfg)
	if err != nil {
		return err
	}
	defer db.Close()

	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = migrate.CheckCurrent(checkCtx, db, migrations.FS)
	cancel()
	if err != nil {
		return err
	}

	coinsClient := coins.NewClient(coins.Config{
		BaseURL: cfg.TransactionService.BaseURL, TokenURL: cfg.TransactionService.TokenURL,
		ClientID: cfg.TransactionService.ClientID, ClientSecret: cfg.TransactionService.ClientSecret,
		Scopes: cfg.TransactionService.Scopes, Timeout: cfg.UpstreamTimeout,
	})
	hrClient := hr.NewClient(hr.Config{
		BaseURL: cfg.HR.BaseURL, TokenURL: cfg.HR.TokenURL, ClientID: cfg.HR.ClientID,
		ClientSecret: cfg.HR.ClientSecret, Scopes: cfg.HR.Scopes, Timeout: cfg.UpstreamTimeout,
	})
	employees := hr.NewCache(hrClient, cfg.HRCacheTTL)
	treasury := checkout.NewTreasuryGuard(cfg.TreasuryWallet, coinsClient)

	var keyFunc jwt.Keyfunc
	if cfg.Auth.ValidatorEnabled {
		keyFunc, err = middleware.NewJWKSKeyfunc(ctx, cfg.JWKSEndpoint)
		if err != nil {
			return err
		}
	}

	repo := repository.New(db)
	svc := checkout.NewService(repo, coinsClient, employees, treasury)

	// Email is optional: without EMAIL_BASE_URL the outbox rows wait.
	var sender notifications.Sender
	emailProbe := handler.Probe{Name: "email", Check: func(context.Context) string { return handler.StatusNotConfigured }}
	if cfg.Email.BaseURL != "" {
		emailClient := newEmailClient(cfg)
		sender = notifications.WithDebugRedirect(emailClient, cfg.EmailDebug)
		emailProbe = handler.ErrProbe("email", emailClient.Health)
	}

	// Photos are optional: without ASSETS_ACCOUNT_URL, uploads answer 503 and
	// every photo URL is null.
	photos := assets.Disabled()
	if cfg.Assets.AccountURL != "" {
		if photos, err = assets.New(cfg.Assets); err != nil {
			return err
		}
	}
	guard := handler.NewAccessGuard(cfg.Access)
	listCache := handler.NewListCache()
	a := &app{
		health: handler.NewHealthHandler([]handler.Probe{
			handler.ErrProbe("database", db.PingContext),
			handler.ErrProbe("transactionService", coinsClient.Health),
			{Name: "treasury", Check: func(ctx context.Context) string {
				treasury.Allow(ctx)
				return string(treasury.State())
			}},
			handler.ErrProbe("hrEntity", hrClient.Health),
			emailProbe,
			{Name: "assets", Check: func(context.Context) string { return photos.Health() }},
		}),
		users:        handler.NewUsersHandler(guard, employees),
		wallets:      handler.NewWalletsHandler(coinsClient),
		catalog:      handler.NewCatalogHandler(repo, listCache, cfg.LowStockThreshold, photos),
		cart:         handler.NewCartHandler(repo, cfg.LowStockThreshold, photos),
		offices:      handler.NewOfficesHandler(repo, hrClient, employees),
		orders:       handler.NewOrdersHandler(svc, repo),
		alerts:       handler.NewAlertsHandler(repo),
		admin:        handler.NewAdminHandler(guard, repo, cfg.LowStockThreshold, cfg.Timezone),
		adminCatalog: handler.NewAdminCatalogHandler(repo, listCache, photos, cfg.MaxUploadBytes),
		adminOrders:  handler.NewAdminOrdersHandler(repo),
		reports:      handler.NewAdminReportsHandler(repo),
	}

	jobsCtx, stopJobs := context.WithCancel(context.WithoutCancel(ctx))
	defer stopJobs()
	photos.Start(jobsCtx) // fetches and renews the photo-signing key in the background
	var runner *jobs.Runner
	if cfg.JobsEnabled {
		common := notifications.Common{StoreURL: cfg.WebURL, ContactEmail: cfg.ContactEmail, Timezone: cfg.Timezone}
		jobList := backgroundJobs(cfg, repo, svc, coinsClient, sender, common, photos)
		// Job locks get their own pool: a job holds its lock connection while
		// it works on the main pool, which may be as small as one connection.
		lockDB, err := openDB(ctx, cfg)
		if err != nil {
			return err
		}
		defer lockDB.Close()
		lockDB.SetMaxOpenConns(len(jobList))
		repo.UseLockPool(lockDB)
		runner = jobs.NewRunner(repo)
		runner.Start(jobsCtx, jobList)
	} else {
		slog.Warn("JOBS_ENABLED=false: background jobs are off on this replica")
	}

	gin.SetMode(gin.ReleaseMode)
	router := newRouter(routerDeps{
		auth:        middleware.Auth(cfg.Auth, keyFunc),
		guard:       guard,
		limiter:     middleware.NewLimiter(),
		corsOrigins: cfg.CORSAllowedOrigins,
		app:         a,
	})

	srv := &http.Server{
		Addr:              net.JoinHostPort("", cfg.Port),
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}
	errCh := make(chan error, 1)
	go func() {
		slog.Info("swag store listening", "port", cfg.Port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	stopJobs() // no new job runs; the ones in progress go on
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownDrain)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	if runner != nil {
		// Within the same deadline, then a short grace for the writes a cancelled run still lands (the mark of a
		// delivered email and the hand-back of the rows it did not try). The deferred closes of the databases run
		// after this returns, so no write meets a closed pool. The drain above and that grace stay under the pod's
		// 30 s (TestShutdownFitsThePodGrace).
		runner.Stop(shutdownCtx)
	}
	return err
}

// shutdownDrain is how long a shutdown waits for requests in flight and job runs to finish, before Runner.Stop cancels
// the runs and waits jobs.StopGrace for their last writes. Together they stay under the 30 s a pod is given
// (TestShutdownFitsThePodGrace).
const shutdownDrain = 15 * time.Second

// emailTimeoutCap is the longest the email client waits for one send, whatever UPSTREAM_TIMEOUT says. The outbox
// stops starting sends a minute before its batch's lease ends (jobs.OutboxLeaseMargin), so the send in flight at that
// cut must end inside the minute, or it can still be going when another replica takes the row. UPSTREAM_TIMEOUT has no
// upper bound, so the client does not take it as it is. A variable only so a test can lower it.
var emailTimeoutCap = 30 * time.Second

// emailTimeout is the email client's timeout: UPSTREAM_TIMEOUT, but at most emailTimeoutCap.
func emailTimeout(upstream time.Duration) time.Duration { return min(upstream, emailTimeoutCap) }

// newEmailClient builds the email-service client from the settings. It calls nothing.
func newEmailClient(cfg *Config) *notifications.EmailClient {
	return notifications.NewEmailClient(notifications.EmailConfig{
		BaseURL: cfg.Email.BaseURL, TokenURL: cfg.Email.TokenURL, ClientID: cfg.Email.ClientID,
		ClientSecret: cfg.Email.ClientSecret, Scopes: cfg.Email.Scopes, FromAddress: cfg.EmailFromAddress,
		Timeout: emailTimeout(cfg.UpstreamTimeout),
	})
}

func openDB(ctx context.Context, cfg *Config) (*sql.DB, error) {
	db, err := sql.Open("mysql", cfg.DatabaseDSN)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(cfg.DBMaxOpenConns)
	db.SetMaxIdleConns(max(1, cfg.DBMaxOpenConns/2))
	db.SetConnMaxLifetime(5 * time.Minute)
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, errors.New("database unreachable: " + err.Error())
	}
	return db, nil
}
