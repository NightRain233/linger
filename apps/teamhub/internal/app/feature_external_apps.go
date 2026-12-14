package app

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentauth"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentconnectedapps"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/composio"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/config"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/externalsource"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googleauth"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googlecalendar"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/proactive"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/reminder"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/secretbox"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/typedcard"
)

// registerExternalApps builds connected apps over Composio, or over the
// provider a test injects. The Composio API key can be saved on the Apps page
// after start, so connected apps are built either way; each job and each Agent
// request checks connectionProvidersConfigured when it runs.
func (a *App) registerExternalApps(ctx context.Context, cfg config.ExternalAppsConfig, deps Deps, agentAuthorization *agentauth.Service) error {
	client, err := composio.New(composio.Config{
		BaseURL: cfg.ComposioBaseURL, APIKey: cfg.ComposioAPIKey, EnvironmentKey: cfg.ComposioEnvironmentKey,
		CallbackURL:      composio.OAuthCallbackURL(a.cfg.PublicWebURL),
		HTTPClient:       &http.Client{Timeout: config.ExternalSourceRequestTimeout},
		FetchConcurrency: config.ExternalSourceFetchConcurrency,
		MaxThreadBytes:   config.GmailImportMaxThreadBytes,
		MaxBodyBytes:     config.GmailImportMaxBodyBytes,
		MaxBatchBytes:    config.GmailImportMaxBatchBytes,
		MaxRetryAfter:    cfg.MaxRetryAfter,
	})
	if err != nil {
		return fmt.Errorf("configure Composio external sources: %w", err)
	}
	a.composioClient = client
	var provider externalsource.Provider = client
	if deps.Composio != nil {
		provider = deps.Composio
	}
	sources := externalsource.New(a.pool, provider)
	sources.SetLogger(a.logger)
	sources.SetContextProvider(client)
	sources.SetAppImportLimits(composio.AppImportLimits{
		MaxFieldBytes: config.AppImportMaxFieldBytes, MaxDocumentBytes: config.AppImportMaxDocumentBytes, MaxBatchBytes: config.AppImportMaxBatchBytes,
	})
	keyBox, err := secretBox(cfg.SecretEncryptionKey)
	if err != nil {
		return err
	}
	if err = sources.ConfigureManagedApps(ctx, client, keyBox); err != nil {
		return fmt.Errorf("configure managed connected apps: %w", err)
	}
	// Feishu Mail runs through each owner's lark-cli on their Computer.
	if computer, ok := a.localComputers.(externalsource.FeishuComputer); ok {
		sources.ConfigureFeishu(computer, client, &http.Client{Timeout: config.ExternalSourceRequestTimeout})
	}
	// Native Google OAuth runs directly against Google APIs when configured.
	googleTokens := deps.GoogleTokens
	if googleTokens == nil && strings.TrimSpace(cfg.GoogleOAuthClientID) != "" && strings.TrimSpace(cfg.GoogleOAuthClientSecret) != "" {
		if keyBox == nil {
			a.logger.Warn("google_oauth.disabled_missing_encryption_key")
		} else {
			googleTokens = googleauth.NewBYOSource(googleauth.BYOConfig{
				Pool:          a.pool,
				Box:           keyBox,
				ClientID:      cfg.GoogleOAuthClientID,
				ClientSecret:  cfg.GoogleOAuthClientSecret,
				PublicWebURL:  a.cfg.PublicWebURL,
				HTTPClient:    &http.Client{Timeout: config.ExternalSourceRequestTimeout},
				Logger:        a.logger,
				MaxRetryAfter: cfg.MaxRetryAfter,
			})
		}
	}
	if googleTokens != nil && googleTokens.Configured() {
		googleCalendar := deps.GoogleCalendar
		if googleCalendar == nil {
			googleCalendar = googlecalendar.New(googlecalendar.Config{
				Tokens:        googleTokens,
				HTTPClient:    &http.Client{Timeout: config.ExternalSourceRequestTimeout},
				Logger:        a.logger,
				MaxRetryAfter: cfg.MaxRetryAfter,
			})
		}
		sources.ConfigureGoogle(googleTokens, googleCalendar, a.cfg.PublicWebURL)
	}
	a.externalSources = sources
	a.agentConnectedApps = agentconnectedapps.New(a.pool, agentAuthorization, sources,
		agentconnectedapps.WithNativeToolkits(client, sources.FeishuMailTools(), sources.GoogleCalendarTools()))
	a.agentConnectedApps.SetLogger(a.logger)
	return nil
}

// addExternalAppJobs registers the connected app workers and sweeps, and
// AnotherMe's app listener ones when appListeners is set.
func (a *App) addExternalAppJobs(features *featureSet, appListeners bool) {
	externalsource.AddJobWorkers(features.workers, a.externalSources, a.connectionProvidersConfigured)
	river.AddWorker(features.workers, &connectionAuthorizationSettleWorker{app: a})
	river.AddWorker(features.workers, &profileSetupReminderWorker{app: a})
	features.schedule(a.connectedAppSweeps(features.workers)...)
	if !appListeners {
		return
	}
	// AnotherMe's app listeners feed proactive judgement, not a direct wake.
	reminder.AddListenerJobWorkers(features.workers, a.reminders, a.composioClient, proactive.RouteListenerEvents, a.logger, a.connectionProvidersConfigured)
	// The proactive service is built after the features register.
	addSweepWorker[proactiveListenerSweepArgs](features.workers, func(ctx context.Context) error {
		return a.proactive.SweepListeners(ctx)
	})
	features.schedule(
		sweepSchedule[reminder.SweepArgs](listenerSweepInterval),
		sweepSchedule[proactiveListenerSweepArgs](proactiveListenerSweepInterval),
	)
}

// connectionProvidersConfigured reports whether any connection provider works
// now: Composio, Feishu Mail through owners' Computers, or native Google OAuth.
// Connection lifecycle jobs run while any does.
func (a *App) connectionProvidersConfigured() bool {
	return a.externalSources != nil && a.externalSources.ConnectionProvidersConfigured()
}

// agentConnectedAppKeys lists the keys of the apps with an account granted to
// the Agent, so its instructions name only the sources it can query.
func (a *App) agentConnectedAppKeys(ctx context.Context, tx pgx.Tx, agentActorID, tenantID string) ([]string, error) {
	if a.externalSources == nil {
		return nil, nil
	}
	granted, err := a.externalSources.ListGrantedAgentToolConnectionsInTx(ctx, tx, agentActorID, tenantID, "", "")
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(granted))
	for _, connection := range granted {
		keys = append(keys, connection.AppKey)
	}
	return keys, nil
}

// onboardingConnections reads the Connected App accounts granted to
// AnotherMe for its onboarding status.
func (a *App) onboardingConnections(ctx context.Context, tx pgx.Tx, agentActorID, tenantID string) ([]typedcard.OnboardingConnection, error) {
	if a.externalSources == nil {
		return nil, nil
	}
	granted, err := a.externalSources.ListGrantedAgentToolConnectionsInTx(ctx, tx, agentActorID, tenantID, "", "")
	if err != nil {
		return nil, err
	}
	connections := make([]typedcard.OnboardingConnection, 0, len(granted))
	for _, connection := range granted {
		connections = append(connections, typedcard.OnboardingConnection{
			ID: connection.ID, AppName: connection.DisplayName, AccountLabel: connection.IdentityLabel,
		})
	}
	return connections, nil
}

// secretBox opens the box that seals provider keys saved in the product; nil
// when the deployment sets no TEAMHUB_SECRET_ENCRYPTION_KEY.
func secretBox(encodedKey string) (*secretbox.Box, error) {
	if encodedKey == "" {
		return nil, nil
	}
	return secretbox.New(encodedKey)
}
