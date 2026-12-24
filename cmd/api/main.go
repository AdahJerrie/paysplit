// Command api is the PaySplit backend: the HTTP server, the transfer worker
// and the reconciliation sweep in one process. It is the only place adapters
// are constructed and wired together.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/access"
	"paysplit/internal/audit"
	"paysplit/internal/catalog"
	"paysplit/internal/config"
	"paysplit/internal/dashboard"
	"paysplit/internal/digest"
	"paysplit/internal/email"
	"paysplit/internal/export"
	"paysplit/internal/history"
	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/money"
	"paysplit/internal/notifications"
	"paysplit/internal/platform/auth"
	"paysplit/internal/platform/bytid"
	"paysplit/internal/platform/hibp"
	"paysplit/internal/platform/postgres"
	"paysplit/internal/platform/resend"
	"paysplit/internal/profile"
	"paysplit/internal/reconcile"
	"paysplit/internal/runnow"
	"paysplit/internal/salaryacct"
	"paysplit/internal/secret"
	"paysplit/internal/split"
	"paysplit/internal/sweep"
	"paysplit/internal/transactions"
	"paysplit/internal/walletmove"
	"paysplit/internal/webhook"
	"paysplit/internal/worker"
)

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("stopped", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	cipher, err := secret.FromEnv(os.Getenv)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("database unreachable: %w", err)
	}

	rl, err := buildRail(cfg)
	if err != nil {
		return err
	}
	payments, parser := rl.Payments, rl.Parser
	log.Info("payment provider", "provider", rl.Name, "mode", rl.Mode)

	clock := systemClock{}
	splitSvc := split.NewService(postgres.NewSplitStore(pool), clock).
		WithLimits(money.Kobo(cfg.MaxTransferKobo), money.Kobo(cfg.MaxDailyTransferKobo))
	tracker := &kyc.Tracker{Profiles: postgres.NewKYCStore(pool)}
	webhookSvc := webhook.NewService(parser, postgres.NewWebhookStore(pool), postgres.NewActiveRulesSource(pool), splitSvc, clock).
		WithEligibility(tracker)

	users := postgres.NewUserDirectory(pool)
	transfers := &worker.TransferHandler{
		Payments:      payments,
		Beneficiaries: postgres.NewBeneficiaryResolver(pool, cipher),
		Settler:       splitSvc,
		Notifier:      postgres.NewInAppNotifier(pool),
	}
	outbox := &worker.Worker{
		Queue:    postgres.NewOutboxQueue(pool),
		Handlers: map[string]worker.Handler{split.TopicTransfer: transfers.Handle},
	}
	notices := postgres.NewNoticeStore(pool)
	if cfg.EmailEnabled() {
		mailer, err := resend.NewClient(resend.Config{APIKey: cfg.ResendAPIKey, From: cfg.EmailFrom})
		if err != nil {
			return err
		}
		mails := &email.Handler{Users: users, Sender: mailer, BaseURL: cfg.AppBaseURL, Opener: cipher, Prefs: notices, Details: notices}
		outbox.Handlers[split.TopicEmail] = mails.Handle
	} else {
		log.Warn("email is not configured: verification and reset emails will wait in the outbox")
	}
	sweeper := &reconcile.Reconciler{
		Store: postgres.NewReconcileStore(pool), Payments: payments, Settler: splitSvc, MinAge: cfg.ReconcileMinAge,
		OnSweep: func(r reconcile.Report, err error) {
			if err != nil {
				log.Error("reconciliation sweep failed", "error", err)
				return
			}
			if r.Checked > 0 || r.IssuesRaised > 0 || r.Errors > 0 { // quiet when there is nothing to do
				log.Info("reconciliation sweep", "report", fmt.Sprintf("%+v", r))
			}
		},
	}

	catchUp := &sweep.Sweeper{
		Store: postgres.NewSweepStore(pool), Rules: postgres.NewActiveRulesSource(pool),
		Eligibility: tracker, Splitter: splitSvc, Clock: clock,
		OnSweep: func(r sweep.Report, err error) {
			if err != nil {
				log.Error("missed-run sweep", "error", err)
			}
			if r.Split > 0 || err != nil {
				log.Info("missed-run sweep", "report", fmt.Sprintf("%+v", r))
			}
		},
	}

	idStore := postgres.NewIdentityStore(pool)
	idSvc := &identity.Service{
		OnBurst: func(scope, userID string) {
			log.Error("failed sign-ins are piling up", "alert", "signin_burst", "scope", scope, "user_id", userID)
		}, Store: idStore, Hasher: auth.NewArgon2id(), Limiter: idStore, Sealer: cipher,
		Devices: notices,
		DevicesFailed: func(userID string, err error) {
			log.Warn("could not record a sign-in network", "user_id", userID, "error", err.Error())
		},
	}
	if cfg.PasswordBreachCheck {
		breaches, err := hibp.New(cfg.HIBPBaseURL, nil)
		if err != nil {
			return err
		}
		idSvc.Breaches = breaches
		// An outage there quietly weakens registration, so it is logged rather
		// than passed over.
		idSvc.BreachLog = func(err error) { log.Warn("password breach check unavailable", "error", err.Error()) }
	}
	auditor := access.StoreAuditor{Store: idStore}
	catSvc := &catalog.Service{
		Store: postgres.NewCatalogStore(pool), Cipher: cipher, Names: rl.Names,
		MaxWallets: cfg.MaxWallets, MaxBeneficiaries: cfg.MaxBeneficiaries,
		Guard: access.Guard{KYC: tracker, Audit: auditor}, Audit: audit.Recorder{Sink: auditor},
		AuditFailed: func(a audit.Action, err error) {
			log.Error("audit write failed", "action", string(a), "error", err.Error())
		},
	}

	var verification httpapi.KYC // stays a nil interface when Bytid is not configured
	if cfg.BytidAPIKey != "" {
		vendor, err := bytid.NewClient(bytid.Config{BaseURL: cfg.BytidBaseURL, APIKey: cfg.BytidAPIKey})
		if err != nil {
			return err
		}
		flow := &kyc.Flow{
			Service: kyc.NewService(vendor), Tracker: tracker, Names: users, Vault: postgres.NewIdentifierVault(pool),
			Cipher: cipher, Limiter: idStore, Audit: audit.Recorder{Sink: auditor},
			Identifiers: postgres.NewIdentifierVault(pool), Notifier: notices,
			NotifyFailed: func(userID string, err error) {
				log.Error("could not write the verification notice", "user_id", userID, "error", err.Error())
			},
			AuditFailed: func(a audit.Action, err error) {
				log.Error("audit write failed", "action", string(a), "error", err.Error())
			},
		}
		if cfg.APIPublicURL != "" {
			flow.Liveness = vendor
			flow.Sessions = postgres.NewLivenessSessionStore(pool)
			flow.ReturnURL = cfg.APIPublicURL + "/kyc/liveness/return"
		} else {
			log.Warn("API_PUBLIC_URL is not set: the real liveness check is off (only the sandbox shortcut can finish verification)")
		}
		verification = flow
	} else {
		log.Warn("BYTID_API_KEY is not set: identity verification endpoints are off")
	}
	if cfg.KYCSandboxApprove {
		log.Warn("KYC_SANDBOX_APPROVE is on: users can skip the liveness check (sandbox only)")
	}

	salary := &salaryacct.Service{
		Gate: access.Guard{KYC: tracker, Audit: auditor}, Provider: rl.Salary, ProviderName: rl.Name,
		Store: postgres.NewSalaryStore(pool).ForProvider(rl.Name),
		Vault: postgres.NewIdentifierVault(pool), Cipher: cipher, Customers: users, Audit: audit.Recorder{Sink: auditor},
		AuditFailed: func(a audit.Action, err error) {
			log.Error("audit write failed", "action", string(a), "error", err.Error())
		},
	}
	dashSalary := dashboard.Salary(salary)
	profileSvc := &profile.Service{Store: postgres.NewProfileStore(pool)}
	historySvc := &history.Service{Store: postgres.NewHistoryStore(pool)}
	dashSvc := &dashboard.Service{
		Profiles: profileSvc, Salary: dashSalary, Balances: postgres.NewHistoryStore(pool), Recent: historySvc, KYC: tracker,
		Unread: postgres.NewNotificationStore(pool), NextStep: access.NextStep, Clock: clock,
	}

	txSvc := &transactions.Service{Store: postgres.NewTransactionStore(pool)}
	noteSvc := &notifications.Service{Store: postgres.NewNotificationStore(pool)}
	exportSvc := &export.Service{
		Users: users, Profiles: profileSvc, Verification: tracker, Salary: dashSalary, Catalog: catSvc,
		Transactions: txSvc, Notifications: noteSvc, Clock: clock, Audit: audit.Recorder{Sink: auditor},
		AuditFailed: func(a audit.Action, err error) {
			log.Error("audit write failed", "action", string(a), "error", err.Error())
		},
	}

	srv := &http.Server{
		Addr: net.JoinHostPort("", cfg.Port),
		Handler: httpapi.New(httpapi.Deps{
			DB: pool, Webhook: webhookSvc, WebhookProvider: rl.Name, WebhookSignatureHeader: rl.WebhookSignatureHeader, Log: log, Identity: idSvc, Catalog: catSvc,
			Gate: access.Guard{KYC: tracker, Audit: auditor},
			KYC:  verification, KYCSandbox: cfg.KYCSandboxApprove, KYCReturnURL: cfg.KYCReturnURL, Salary: salary, History: historySvc,
			Dashboard: dashSvc, Profiles: profileSvc,
			Transactions:  txSvc,
			Notifications: noteSvc,
			Export:        exportSvc,
			RunNow:        &runnow.Service{Gate: access.Guard{KYC: tracker, Audit: auditor}, Credits: postgres.NewHistoryStore(pool), Rules: postgres.NewActiveRulesSource(pool), Splitter: splitSvc, Audit: audit.Recorder{Sink: auditor}}, CookieSecure: cfg.CookieSecure, CrossSiteCookie: cfg.CookieSameSite == "none", SessionTTL: idSvc.Config.SessionTTL,
			WalletMove: &walletmove.Service{
				Guard: access.Guard{KYC: tracker, Audit: auditor}, Store: postgres.NewWalletMoveStore(pool), Audit: audit.Recorder{Sink: auditor},
				AuditFailed: func(a audit.Action, err error) {
					log.Error("audit write failed", "action", string(a), "error", err.Error())
				},
			},
			Edge: httpapi.Edge{
				AllowedOrigins: cfg.AllowedOrigins, PerMinute: cfg.RateLimitPerMin, StrictPerMinute: cfg.AuthRateLimitPerMin,
				TrustedProxyHops: cfg.TrustedProxyHops,
			},
		}),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	errc := make(chan error, 4)
	go func() { errc <- fmt.Errorf("transfer worker: %w", outbox.Run(ctx, 2*time.Second)) }()
	go func() { errc <- fmt.Errorf("reconciliation: %w", sweeper.Run(ctx, cfg.ReconcileEvery)) }()
	go func() { errc <- fmt.Errorf("missed-run sweep: %w", catchUp.Run(ctx, time.Minute)) }()
	if cfg.EmailEnabled() {
		// The monthly summary and the salary reminder are emails, so there is
		// nothing to queue while email is off.
		periodic := &digest.Service{Store: postgres.NewDigestStore(pool)}
		go periodic.Run(ctx, time.Hour, func(err error) { log.Error("periodic emails failed", "error", err.Error()) })
	}
	go func() {
		log.Info("listening", "addr", srv.Addr)
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			errc <- fmt.Errorf("http server: %w", err)
		}
	}()

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-errc:
		stop()
		if !errors.Is(err, context.Canceled) {
			log.Error("a component stopped", "error", err)
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}
