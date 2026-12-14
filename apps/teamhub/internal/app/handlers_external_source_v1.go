package app

import (
	"context"
	"errors"
	"html"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/composio"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/externalsource"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/feishu"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googleauth"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/mobilegateway"
	httpapi "github.com/simplexai-labs/linger/contracts-go/teamhubpublic"
)

func (a *App) listExternalApps(c *gin.Context) {
	apps := a.externalSources.ListApps()
	response := httpapi.ExternalAppList{
		Apps: make([]httpapi.ExternalApp, 0, len(apps)), ProviderConfigured: a.externalSources.ProviderConfigured(),
		ProviderKey: externalProviderKeyModel(a.externalSources.ManagedKey()),
	}
	for _, item := range apps {
		capabilities := make([]httpapi.ExternalAppCapability, 0, len(item.Capabilities))
		for _, capability := range item.Capabilities {
			capabilities = append(capabilities, httpapi.ExternalAppCapability(capability))
		}
		response.Apps = append(response.Apps, httpapi.ExternalApp{
			Key: item.Key, DisplayName: item.DisplayName,
			Description: item.Description, Availability: httpapi.ExternalAppAvailability(item.Availability),
			Capabilities: capabilities, AllowsMultipleConnections: item.AllowsMultipleConnections,
			SupportsReauthorization: &item.SupportsReauthorization,
		})
		if item.LogoURL != "" {
			response.Apps[len(response.Apps)-1].LogoUrl = &item.LogoURL
		}
	}
	c.JSON(http.StatusOK, response)
}

// saveExternalProviderKey lets a deployment without COMPOSIO_API_KEY save one.
// Any signed-in Human may save it; the key is never echoed or logged.
func (a *App) saveExternalProviderKey(c *gin.Context) {
	var request httpapi.SaveExternalProviderKeyRequest
	if decodeJSON(c, &request) != nil {
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "Composio API key request is invalid")
		return
	}
	err := a.externalSources.SaveManagedKey(c.Request.Context(), request.ApiKey)
	switch {
	case errors.Is(err, externalsource.ErrInvalid):
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "Composio API key is invalid")
	case errors.Is(err, externalsource.ErrManagedKeyRejected):
		a.writeError(c, http.StatusBadRequest, "COMPOSIO_KEY_REJECTED", "Composio rejected this API key")
	case errors.Is(err, externalsource.ErrManagedKeyFromEnvironment):
		a.writeError(c, http.StatusConflict, "COMPOSIO_KEY_FROM_ENVIRONMENT", "This deployment sets the Composio API key")
	case errors.Is(err, externalsource.ErrManagedKeyStorageMissing):
		a.writeError(c, http.StatusServiceUnavailable, "COMPOSIO_KEY_STORAGE_UNAVAILABLE", "This deployment cannot store a Composio API key")
	case errors.Is(err, externalsource.ErrUnavailable):
		a.writeError(c, http.StatusServiceUnavailable, "EXTERNAL_SOURCE_UNAVAILABLE", "Composio could not be reached; try again")
	case err != nil:
		a.internalError(c, "save Composio API key", err)
	default:
		// The Agents waiting for a key can now ask for their apps. A failure
		// leaves those cards for the user to decline; it never fails the save.
		if a.typedCards != nil {
			if err := a.typedCards.SettleProviderKeys(c.Request.Context()); err != nil {
				a.logger.Error("settle Composio key cards", "error", err)
			}
		}
		c.JSON(http.StatusOK, externalProviderKeyModel(a.externalSources.ManagedKey()))
	}
}

func externalProviderKeyModel(status externalsource.ManagedKeyStatus) httpapi.ExternalProviderKeyStatus {
	return httpapi.ExternalProviderKeyStatus{Source: httpapi.ExternalProviderKeyStatusSource(status.Source), CanSave: status.CanSave}
}

func (a *App) checkFeishuMailSetup(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	err := a.externalSources.CheckFeishuConnect(c.Request.Context(), currentPrincipal(c).Session.AccountID)
	if a.writeFeishuConnectError(c, err) || a.writeExternalSourceError(c, "check Feishu Mail setup", err) {
		return
	}
	c.Status(http.StatusNoContent)
}

func (a *App) createExternalConnection(c *gin.Context) {
	var request httpapi.CreateExternalConnectionRequest
	if decodeJSON(c, &request) != nil {
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "External application connection request is invalid")
		return
	}
	ctx, err := externalConnectionAuthContext(c.Request.Context(), request.DesktopCallbackUrl)
	if err != nil {
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "Desktop authorization callback is invalid")
		return
	}
	connection, err := a.externalSources.CreateConnection(ctx, currentPrincipal(c).Session.AccountID, request.AppKey)
	if a.writeFeishuConnectError(c, err) {
		return
	}
	if errors.Is(err, externalsource.ErrManagedKeyForbidden) {
		a.writeError(c, http.StatusForbidden, "COMPOSIO_CONNECTION_FORBIDDEN", "Composio denied this connection. Check the API key's permissions and confirm this app is available in your Composio project. If the key lacks Write All access, create a new key with Read All and Write All, then update it in Security.")
		return
	}
	if errors.Is(err, externalsource.ErrManagedKeyRejected) {
		a.writeError(c, http.StatusConflict, "COMPOSIO_KEY_REJECTED", "Composio rejected the configured API key")
		return
	}
	if errors.Is(err, externalsource.ErrUnavailable) {
		a.writeError(c, http.StatusServiceUnavailable, "APP_CONNECTION_UNAVAILABLE", "This application is not available for connection")
		return
	}
	if a.writeExternalSourceError(c, "create external connection", err) {
		return
	}
	c.JSON(http.StatusCreated, externalConnectionModel(connection, true))
}

// completeExternalConnectionAuthorization makes the checks of a returning OAuth
// popup due. A named upstream outside this account's pending authorizations is
// not found; the callback itself never counts as success.
func (a *App) completeExternalConnectionAuthorization(c *gin.Context) {
	var request httpapi.CompleteExternalConnectionAuthorizationRequest
	if decodeJSON(c, &request) != nil {
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "Authorization completion request is invalid")
		return
	}
	upstreamID := ""
	if request.ConnectedAccountId != nil {
		upstreamID = *request.ConnectedAccountId
	}
	err := a.externalSources.CompleteConnectionAuthorization(c.Request.Context(), currentPrincipal(c).Session.AccountID, upstreamID)
	if a.writeExternalSourceError(c, "complete external connection authorization", err) {
		return
	}
	c.Status(http.StatusNoContent)
}

func (a *App) listExternalConnections(c *gin.Context) {
	connections, err := a.externalSources.ListConnections(c.Request.Context(), currentPrincipal(c).Session.AccountID)
	if a.writeExternalSourceError(c, "list external connections", err) {
		return
	}
	response := httpapi.ExternalConnectionList{Connections: make([]httpapi.ExternalConnection, 0, len(connections))}
	for _, connection := range connections {
		response.Connections = append(response.Connections, externalConnectionModel(connection, false))
	}
	c.JSON(http.StatusOK, response)
}

func (a *App) listExternalConnectionAgentAccess(c *gin.Context) {
	access, err := a.externalSources.ListAgentConnectionAccess(
		c.Request.Context(), currentPrincipal(c).Session.AccountID, c.Param("externalConnectionId"),
	)
	if a.writeExternalSourceError(c, "list external connection Agent grants", err) {
		return
	}
	response := httpapi.ExternalConnectionAgentAccessList{
		Agents: make([]httpapi.ExternalConnectionAgentAccess, 0, len(access)),
	}
	for _, item := range access {
		response.Agents = append(response.Agents, externalConnectionAgentAccessModel(item))
	}
	c.JSON(http.StatusOK, response)
}

func (a *App) setExternalConnectionAgentAccess(c *gin.Context) {
	var request httpapi.SetExternalConnectionAgentAccessRequest
	if decodeJSON(c, &request) != nil {
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "External connection Agent grant request is invalid")
		return
	}
	writePolicy := ""
	if request.WritePolicy != nil {
		writePolicy = string(*request.WritePolicy)
	}
	requireActive := request.RequireActive != nil && *request.RequireActive
	access, err := a.externalSources.SetAgentConnectionAccessWithPolicy(
		c.Request.Context(), currentPrincipal(c).Session.AccountID,
		c.Param("externalConnectionId"), c.Param("agentActorId"), request.Granted, writePolicy, requireActive,
	)
	if a.writeExternalSourceError(c, "set external connection Agent grant", err) {
		return
	}
	c.JSON(http.StatusOK, externalConnectionAgentAccessModel(access))
}

// setExternalConnectionAutoReminders turns AnotherMe's listener for one
// connection on or off together with its listener Routines, so the change
// takes effect before the next poll or sweep.
func (a *App) setExternalConnectionAutoReminders(c *gin.Context) {
	var request httpapi.SetExternalConnectionAutoRemindersRequest
	if decodeJSON(c, &request) != nil {
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "External connection auto reminders request is invalid")
		return
	}
	ctx, accountID, connectionID := c.Request.Context(), currentPrincipal(c).Session.AccountID, c.Param("externalConnectionId")
	err := a.externalSources.SetAutoReminders(ctx, accountID, connectionID, request.Enabled)
	if a.writeExternalSourceError(c, "set external connection auto reminders", err) {
		return
	}
	connection, err := a.externalSources.GetConnection(ctx, accountID, connectionID)
	if a.writeExternalSourceError(c, "get external connection", err) {
		return
	}
	c.JSON(http.StatusOK, externalConnectionModel(connection, false))
}

func externalConnectionAgentAccessModel(access externalsource.AgentConnectionAccess) httpapi.ExternalConnectionAgentAccess {
	policy := access.WritePolicy
	if policy == "" {
		policy = externalsource.WritePolicyAuto
	}
	return httpapi.ExternalConnectionAgentAccess{
		AgentActorId: access.AgentActorID, AgentManagementId: access.AgentManagementID,
		AgentDisplayName: access.AgentDisplayName, TenantId: access.TenantID,
		Granted: access.Granted, WritePolicy: httpapi.ExternalConnectionWritePolicy(policy), Revision: access.Revision,
	}
}

func (a *App) createExternalConnectionStatusCheck(c *gin.Context) {
	var request httpapi.ExternalConnectionStatusCheckRequest
	if decodeJSON(c, &request) != nil {
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "Status check request is invalid")
		return
	}
	connection, err := a.externalSources.CreateStatusCheck(c.Request.Context(), currentPrincipal(c).Session.AccountID, c.Param("externalConnectionId"), request.ExpectedRevision)
	if a.writeExternalSourceError(c, "create external connection status check", err) {
		return
	}
	c.JSON(http.StatusAccepted, externalConnectionModel(connection, connection.Status == "pending"))
}

func (a *App) createExternalConnectionReauthorization(c *gin.Context) {
	var request httpapi.CreateExternalConnectionReauthorizationRequest
	if decodeJSON(c, &request) != nil {
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "Reauthorization request is invalid")
		return
	}
	ctx, err := externalConnectionAuthContext(c.Request.Context(), request.DesktopCallbackUrl)
	if err != nil {
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "Desktop authorization callback is invalid")
		return
	}
	connection, err := a.externalSources.CreateReauthorization(ctx, currentPrincipal(c).Session.AccountID, c.Param("externalConnectionId"), request.ExpectedRevision)
	if a.writeFeishuConnectError(c, err) || a.writeExternalSourceError(c, "create external connection reauthorization", err) {
		return
	}
	c.JSON(http.StatusAccepted, externalConnectionModel(connection, connection.Status == "pending"))
}

// writeFeishuConnectError answers a Feishu Mail authorization that could not
// start on the owner's Computer, with what the owner can do about it.
func (a *App) writeFeishuConnectError(c *gin.Context, err error) bool {
	var notEnabled *externalsource.FeishuScopesNotEnabledError
	var computer *feishu.ComputerError
	switch {
	case errors.As(err, &notEnabled):
		// The Web turns the details into steps: open the app's permissions
		// page, add each scope, publish a version, connect again.
		details := make([]httpapi.ErrorDetail, 0, len(notEnabled.Scopes)+1)
		for _, scope := range notEnabled.Scopes {
			details = append(details, httpapi.ErrorDetail{Field: "scope", Reason: scope})
		}
		if notEnabled.PermissionsURL != "" {
			details = append(details, httpapi.ErrorDetail{Field: "permissions_url", Reason: notEnabled.PermissionsURL})
		}
		a.writeErrorWithDetails(c, http.StatusConflict, "FEISHU_SCOPES_NOT_ENABLED", "The Feishu app your lark-cli uses does not enable these mail permissions: "+strings.Join(notEnabled.Scopes, ", ")+". Enable them as user permissions in its developer console, publish a new version, and connect again.", details)
	case errors.As(err, &computer) && computer.Status == feishu.StatusComputerOffline:
		a.writeError(c, http.StatusConflict, "FEISHU_COMPUTER_OFFLINE", "Feishu Mail runs through lark-cli on the Computer that runs your Another Me, and that Computer is offline. Start it and connect again.")
	case errors.As(err, &computer) && computer.Status == feishu.StatusNotInstalled:
		// The Web shows the commands from the details as copyable steps.
		a.writeErrorWithDetails(c, http.StatusConflict, "LARK_CLI_NOT_INSTALLED", "Install lark-cli on the Computer that runs your Another Me, set it up there, and connect again.",
			[]httpapi.ErrorDetail{{Field: "command", Reason: feishu.InstallCommand}})
	case errors.As(err, &computer) && computer.Status == feishu.StatusNotConfigured:
		a.writeErrorWithDetails(c, http.StatusConflict, "LARK_CLI_NOT_CONFIGURED", "lark-cli on the Computer that runs your Another Me is not set up with a Feishu app yet. Set it up there and connect again.",
			[]httpapi.ErrorDetail{{Field: "command", Reason: feishu.SetupCommand}})
	case errors.As(err, &computer):
		// The Human sees only that the Computer could not; the log keeps why.
		a.logger.Warn("feishu_mail.connect_computer_failed", "status", computer.Status, "detail", computer.Detail)
		a.writeError(c, http.StatusServiceUnavailable, "FEISHU_COMPUTER_UNAVAILABLE", "The Computer that runs your Another Me could not start the Feishu login. Check it is online and connect again.")
	default:
		return false
	}
	return true
}

func externalConnectionAuthContext(ctx context.Context, desktopCallbackURL *string) (context.Context, error) {
	ctx, err := composio.WithDesktopOAuthCallback(ctx, desktopCallbackURL)
	if err != nil {
		return nil, err
	}
	if _, ok := mobilegateway.PhoneSession(ctx); ok {
		ctx = composio.WithoutLoopbackOAuthCallback(ctx)
	}
	return ctx, nil
}

func (a *App) disconnectExternalConnection(c *gin.Context) {
	var request httpapi.DisconnectExternalConnectionRequest
	if decodeJSON(c, &request) != nil {
		a.writeError(c, http.StatusBadRequest, "INVALID_REQUEST", "Disconnect request is invalid")
		return
	}
	connection, err := a.externalSources.Disconnect(c.Request.Context(), currentPrincipal(c).Session.AccountID, c.Param("externalConnectionId"), request.ExpectedRevision)
	if a.writeExternalSourceError(c, "disconnect external connection", err) {
		return
	}
	c.JSON(http.StatusAccepted, externalConnectionModel(connection, false))
}

func (a *App) completeGoogleOAuthCallback(c *gin.Context) {
	params := contractParams[httpapi.CompleteGoogleOAuthCallbackParams](c)
	var state, code, oauthError string
	if params.State != nil {
		state = *params.State
	}
	if params.Code != nil {
		code = *params.Code
	}
	if params.Error != nil {
		oauthError = *params.Error
	}

	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Content-Type-Options", "nosniff")

	if a.externalSources == nil {
		writeGoogleOAuthCallbackHTML(c, http.StatusServiceUnavailable, "Google authorization unavailable", "Google authorization is not configured on this Linger deployment. Return to Linger.")
		return
	}

	result, err := a.externalSources.CompleteGoogleOAuthCallback(c.Request.Context(), state, code, oauthError)
	if err == nil {
		if target, ok := trustedPostAuthRedirectURL(a.cfg.PublicWebURL, result.PostAuthRedirectURL, result.UpstreamID); ok {
			c.Redirect(http.StatusFound, target)
			return
		}
		writeGoogleOAuthCallbackHTML(c, http.StatusOK, "Authorization complete", "Your Google account is connected. Return to Linger. You can close this tab.")
		return
	}

	switch {
	case errors.Is(err, externalsource.ErrUnavailable), errors.Is(err, googleauth.ErrNotConfigured):
		writeGoogleOAuthCallbackHTML(c, http.StatusServiceUnavailable, "Google authorization unavailable", "Google authorization is not configured on this Linger deployment. Return to Linger.")
	case errors.Is(err, googleauth.ErrStateConsumed):
		writeGoogleOAuthCallbackHTML(c, http.StatusConflict, "Authorization link already used", "This authorization link has already been used. Return to Linger and start a new connection.")
	case errors.Is(err, googleauth.ErrStateInvalid), errors.Is(err, googleauth.ErrStateExpired):
		writeGoogleOAuthCallbackHTML(c, http.StatusBadRequest, "Authorization link expired", "This authorization link is invalid or has expired. Return to Linger and try again.")
	case errors.Is(err, googleauth.ErrAccessDenied), result.AccessDenied:
		if target, ok := trustedPostAuthRedirectURL(a.cfg.PublicWebURL, result.PostAuthRedirectURL, result.UpstreamID); ok {
			c.Redirect(http.StatusFound, target)
			return
		}
		writeGoogleOAuthCallbackHTML(c, http.StatusOK, "Authorization canceled", "Authorization was canceled. Return to Linger. You can close this tab.")
	case errors.Is(err, googleauth.ErrInsufficientScopes):
		writeGoogleOAuthCallbackHTML(c, http.StatusBadRequest, "Permissions required", "Required Google permissions were not granted. Return to Linger and approve all requested permissions.")
	case errors.Is(err, googleauth.ErrMissingRefreshToken):
		writeGoogleOAuthCallbackHTML(c, http.StatusBadRequest, "Authorization incomplete", "Google did not issue offline access credentials. Return to Linger and try connecting again.")
	case oauthError != "", result.ErrorCode == "missing_code":
		writeGoogleOAuthCallbackHTML(c, http.StatusBadRequest, "Authorization failed", "Google authorization could not be completed. Return to Linger and try again.")
	default:
		if a.logger != nil {
			a.logger.Warn("google_oauth.callback_failed", "error_code", result.ErrorCode)
		}
		writeGoogleOAuthCallbackHTML(c, http.StatusBadGateway, "Authorization failed", "Could not complete authorization with Google. Return to Linger and try again.")
	}
}

func trustedPostAuthRedirectURL(publicWebURL, rawURL, upstreamID string) (string, bool) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return "", false
	}
	trusted := false
	if origin, originErr := url.Parse(strings.TrimSpace(publicWebURL)); originErr == nil &&
		(origin.Scheme == "http" || origin.Scheme == "https") &&
		origin.Host != "" &&
		strings.EqualFold(parsed.Scheme, origin.Scheme) &&
		strings.EqualFold(parsed.Host, origin.Host) {
		trusted = true
	} else if _, desktopErr := composio.WithDesktopOAuthCallback(context.Background(), &trimmed); desktopErr == nil {
		trusted = true
	}
	if !trusted {
		return "", false
	}
	if upstreamID != "" {
		query := parsed.Query()
		query.Set("connected_account_id", upstreamID)
		parsed.RawQuery = query.Encode()
	}
	return parsed.String(), true
}

func writeGoogleOAuthCallbackHTML(c *gin.Context, statusCode int, title, message string) {
	c.Header("Content-Security-Policy", "default-src 'none'")
	body := "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\"><title>" +
		html.EscapeString(title) +
		"</title></head><body><h1>" +
		html.EscapeString(title) +
		"</h1><p>" +
		html.EscapeString(message) +
		"</p></body></html>"
	c.Data(statusCode, "text/html; charset=utf-8", []byte(body))
}
