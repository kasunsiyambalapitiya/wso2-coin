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

// Command server runs the Rewards API. main.go is the composition root:
// config, database, handlers, route table, middleware chain and graceful
// shutdown.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/go-sql-driver/mysql"
	"github.com/golang-jwt/jwt/v5"

	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/approvals"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/coins"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/evidence"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/handler"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/hr"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/jobs"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/middleware"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/migrate"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/notifications"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/payout"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/repository"
	"github.com/wso2/wso2-coin/apps/rewards/backend/internal/submit"
	"github.com/wso2/wso2-coin/apps/rewards/backend/migrations"
)

func main() {
	middleware.ConfigureLogger()
	if err := run(); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	if err := loadDotEnv(".env"); err != nil {
		return err
	}
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	logSecuritySettings(cfg)
	warnDecodeOnly(cfg)
	warnMissingRecipients(cfg)
	warnNoProductionHosts(cfg)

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
	repo := repository.New(db)
	installCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	installID, err := loadInstallID(installCtx, repo)
	cancel()
	if err != nil {
		return err
	}

	var keyFunc jwt.Keyfunc
	if cfg.Auth.ValidatorEnabled {
		keyFunc, err = middleware.NewJWKSKeyfunc(ctx, cfg.JWKSEndpoint)
		if err != nil {
			return err
		}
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
	directory := hr.NewDirectory(hrClient, cfg.HRDirectoryTTL)

	// The treasury guard pins the wallet Rewards pays from to REWARDS_TREASURY_WALLET_ADDRESS: no coins move
	// while transaction-service reports another wallet as Rewards' own (it checks lazily, nothing here calls it).
	treasury := payout.NewTreasuryGuard(cfg.TreasuryWallet, coinsClient)
	payer := payout.New(repo, coinsClient, treasury, time.Now)

	// Evidence files are optional: without EVIDENCE_ACCOUNT_URL, uploads answer 503 and claims can still be
	// sent with links only.
	blobs, err := newEvidenceClient(cfg.Evidence, cfg.UpstreamTimeout)
	if err != nil {
		return err
	}

	// Email is optional: without EMAIL_BASE_URL nothing is queued and the outbox job does not run.
	mailer, emailProbe := newEmail(cfg, repo)

	guard := handler.NewAccessGuard(cfg.Access)
	sender := submit.New(submit.Deps{
		Activities: repo, Employees: employees, Directory: directory, Wallets: coinsClient, Claims: repo,
		Recipients: newRecipients(cfg, guard), OrphanTTL: cfg.Evidence.OrphanTTL, MaxWaiting: cfg.MaxWaitingClaims,
	}, cfg.LaunchDate, cfg.ClaimWindowDays, time.Now)
	a := &app{
		health: handler.NewHealthHandler([]handler.Probe{
			handler.ErrProbe("database", db.PingContext),
			handler.ErrProbe("transactionService", coinsClient.Health),
			{Name: "treasury", Check: func(ctx context.Context) string {
				treasury.Allow(ctx)
				return string(treasury.State())
			}},
			handler.ErrProbe("hrEntity", hrClient.Health),
			{Name: "evidence", Check: func(context.Context) string { return blobs.Health() }},
			emailProbe,
		}),
		catalog:   handler.NewCatalogHandler(repo, cfg.LaunchDate, cfg.ClaimWindowDays),
		users:     handler.NewUsersHandler(guard, employees, repo),
		wallets:   handler.NewWalletsHandler(coinsClient),
		evidence:  handler.NewEvidenceHandler(repo, blobs, installID, cfg.Evidence.MaxUploadBytes, cfg.Evidence.OrphanTTL),
		employees: handler.NewEmployeesHandler(directory),
		claims:    handler.NewClaimsHandler(sender, repo, blobs),
		approvals: handler.NewApprovalsHandler(guard, approvals.NewService(repo, employees), repo, blobs),
		admin:     handler.NewAdminCatalogHandler(repo),
		payments:  handler.NewPaymentsHandler(repo, coinsClient, treasury, cfg.TreasuryLowBalance),
	}

	jobsCtx, stopJobs := context.WithCancel(context.WithoutCancel(ctx))
	defer stopJobs()
	blobs.Start(jobsCtx) // fetches and renews the evidence-signing key in the background
	var runner *jobs.Runner
	if cfg.JobsEnabled {
		common := notifications.Common{WebURL: cfg.WebURL, ContactEmail: cfg.PeopleOpsEmail}
		deps := jobDeps{Repo: repo, Blobs: blobs, InstallID: installID, Sender: mailer, Common: common, Payer: payer}
		// There is always a job (the outbox retention and the payments), so there is always a runner.
		jobList := backgroundJobs(cfg, deps)
		// Job locks get their own pool: a job holds its lock connection while it works on the main pool,
		// which may be as small as one connection.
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
		warnJobsDisabled()
		warnEmailJobsDisabled(mailer)
	}

	gin.SetMode(gin.ReleaseMode)
	router := newRouter(routerDeps{
		auth:           middleware.Auth(cfg.Auth, keyFunc),
		guard:          guard,
		limiter:        middleware.NewLimiter(),
		corsOrigins:    cfg.CORSAllowedOrigins,
		app:            a,
		readsPerMinute: cfg.ReadsPerMinute,
		localOnly:      !cfg.Auth.ValidatorEnabled,
	})

	srv := &http.Server{
		Addr:              net.JoinHostPort(cfg.ListenHost, cfg.Port),
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}
	errCh := make(chan error, 1)
	go func() {
		slog.Info("rewards listening", "host", cfg.ListenHost, "port", cfg.Port)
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
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	if runner != nil {
		runner.Stop(shutdownCtx) // within the same deadline
	}
	return err
}

// newRecipients is where the email about a new claim goes: the lead or the organizer by name, a House's address
// when the House has an approver group (the guard's list, so the email and the approver queue agree on who decides
// a House's claims), and the People Operations address otherwise.
func newRecipients(cfg *Config, guard *handler.AccessGuard) approvals.Recipients {
	grouped := map[int]bool{}
	for _, id := range guard.GroupedHouses() {
		grouped[id] = true
	}
	return approvals.Recipients{PeopleOps: cfg.PeopleOpsEmail, HouseEmails: cfg.HouseApproverEmails, GroupedHouses: grouped}
}

// emailTimeoutCap is the longest the email client waits for one send, whatever UPSTREAM_TIMEOUT says. The outbox
// stops starting sends a minute before its batch's lease ends (jobs.outboxLeaseMargin), so the send in flight at
// that cut must end inside the minute, or it can still be going when another replica takes the row. UPSTREAM_TIMEOUT
// has no upper bound, so the client does not take it as it is. A variable only so a test can lower it.
var emailTimeoutCap = 30 * time.Second

// emailTimeout is the email client's timeout: UPSTREAM_TIMEOUT, but at most emailTimeoutCap.
func emailTimeout(upstream time.Duration) time.Duration { return min(upstream, emailTimeoutCap) }

// emailSwitch turns email queueing on and names the People Operations address the repository sends its own
// emails to, the catalog_changed and catalog_removed notices (repository.Store).
type emailSwitch interface {
	EnableEmail()
	SetPeopleOpsEmail(addr string)
}

// newEmail sets up email from the settings. With EMAIL_BASE_URL it gives the repository People Operations' address
// (REWARDS_PEOPLE_OPS_EMAIL, "" when unset), turns queueing on, and returns the sender (the debug redirect around the
// email-service client when EMAIL_DEBUG_RECIPIENTS is set) and a health probe that asks the service. Without it
// nothing is queued and there is no sender, so the outbox job is not built: the probe says not_configured and startup
// logs that once. It calls nothing.
func newEmail(cfg *Config, queue emailSwitch) (notifications.Sender, handler.Probe) {
	if cfg.Email.BaseURL == "" {
		slog.Warn("email is not configured: no email is queued")
		return nil, handler.Probe{Name: "email", Check: func(context.Context) string { return handler.StatusNotConfigured }}
	}
	client := notifications.NewEmailClient(notifications.EmailConfig{
		BaseURL: cfg.Email.BaseURL, TokenURL: cfg.Email.TokenURL, ClientID: cfg.Email.ClientID,
		ClientSecret: cfg.Email.ClientSecret, Scopes: cfg.Email.Scopes, FromAddress: cfg.EmailFromAddress,
		Timeout: emailTimeout(cfg.UpstreamTimeout),
	})
	queue.SetPeopleOpsEmail(cfg.PeopleOpsEmail)
	queue.EnableEmail()
	return notifications.WithDebugRedirect(client, cfg.EmailDebug), handler.ErrProbe("email", client.Health)
}

// newEvidenceClient builds the Blob client from the settings: the disabled client when EVIDENCE_ACCOUNT_URL
// is unset. It calls nothing; Start fetches the first signing key.
// installSource reads the install id (repository.Store).
type installSource interface {
	InstallID(ctx context.Context) (string, error)
}

// loadInstallID reads this database's install id (rw_install), which the migration makes. Every evidence blob
// path starts with claims/{installID}/ and the cleanup job deletes only under it, so the server refuses to start
// without a usable one rather than write or sweep anywhere else.
func loadInstallID(ctx context.Context, src installSource) (string, error) {
	id, err := src.InstallID(ctx)
	if errors.Is(err, repository.ErrNotFound) {
		// CheckCurrent passed, so 0001 is recorded as applied: the database predates the install id, or the
		// row was deleted. make migrate will not run 0001 again.
		return "", errors.New("rw_install has no row: the database was migrated before 0001 made the install id " +
			"(recreate it before the first deploy), or the row was deleted")
	}
	if err != nil {
		return "", fmt.Errorf("read the install id: %w", err)
	}
	if !evidence.ValidInstallID(id) {
		return "", errors.New("rw_install.install_id is not a lower-case UUID")
	}
	return id, nil
}

func newEvidenceClient(ev EvidenceConfig, timeout time.Duration) (*evidence.Client, error) {
	if ev.AccountURL == "" {
		return evidence.Disabled(), nil
	}
	return evidence.New(evidence.Config{
		AccountURL: ev.AccountURL, Container: ev.Container, AccountKey: ev.AccountKey,
		TenantID: ev.TenantID, ClientID: ev.ClientID, ClientSecret: ev.ClientSecret, Timeout: timeout,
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
