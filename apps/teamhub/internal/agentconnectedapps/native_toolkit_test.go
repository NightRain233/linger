package agentconnectedapps

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/composio"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/externalsource"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googleauth"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googlecalendar"
)

type fakeNativeDraftToolkit struct {
	toolkit        string
	ownedSlugs     map[string]bool
	draftCalls     int
	lastUpstreamID string
	savedDraftID   string
}

func (f *fakeNativeDraftToolkit) Toolkit() string       { return f.toolkit }
func (f *fakeNativeDraftToolkit) Owns(slug string) bool { return f.ownedSlugs[slug] }
func (f *fakeNativeDraftToolkit) GetTool(_ context.Context, slug, version string) (composio.Tool, error) {
	t := tool(slug, f.toolkit)
	t.Version = version
	return t, nil
}
func (f *fakeNativeDraftToolkit) ExecuteTool(context.Context, string, string, string, map[string]any) (composio.ToolExecution, error) {
	return composio.ToolExecution{Successful: true, Data: map[string]any{"source": "feishu_native"}}, nil
}
func (f *fakeNativeDraftToolkit) ConnectionStatus(context.Context, string) (composio.ConnectionStatus, error) {
	return composio.ConnectionActive, nil
}
func (f *fakeNativeDraftToolkit) SaveDraftRaw(_ context.Context, upstreamID, _ string, _ []byte) (string, error) {
	f.draftCalls++
	f.lastUpstreamID = upstreamID
	return f.savedDraftID, nil
}

type fakeScopedNativeToolkit struct {
	toolkit        string
	ownedSlugs     map[string]bool
	ownedUpstreams map[string]bool
	ownershipErr   error
	status         composio.ConnectionStatus
	statusErr      error
	executeErr     error
	searchCalls    int
	getToolCalls   int
	executeCalls   int
	statusCalls    int
}

func (f *fakeScopedNativeToolkit) Toolkit() string       { return f.toolkit }
func (f *fakeScopedNativeToolkit) Owns(slug string) bool { return f.ownedSlugs[slug] }
func (f *fakeScopedNativeToolkit) OwnsUpstream(_ context.Context, upstreamID string) (bool, error) {
	if f.ownershipErr != nil {
		return false, f.ownershipErr
	}
	return f.ownedUpstreams[upstreamID], nil
}
func (f *fakeScopedNativeToolkit) GetTool(_ context.Context, slug, version string) (composio.Tool, error) {
	f.getToolCalls++
	t := tool(slug, f.toolkit)
	t.Version = version
	t.Description = "native:" + slug
	return t, nil
}
func (f *fakeScopedNativeToolkit) SearchTools(_ context.Context, _ composio.ToolSearchRequest) ([]composio.Tool, error) {
	f.searchCalls++
	t := tool(externalsource.GoogleCalendarEventsList, f.toolkit)
	t.Version = externalsource.GoogleCalendarToolVersion
	t.Description = "native-search"
	return []composio.Tool{t}, nil
}
func (f *fakeScopedNativeToolkit) ExecuteTool(_ context.Context, upstreamID, slug, _ string, _ map[string]any) (composio.ToolExecution, error) {
	f.executeCalls++
	if f.executeErr != nil {
		return composio.ToolExecution{}, f.executeErr
	}
	return composio.ToolExecution{Successful: true, Data: map[string]any{"backend": "native", "upstream": upstreamID, "slug": slug}}, nil
}
func (f *fakeScopedNativeToolkit) ConnectionStatus(context.Context, string) (composio.ConnectionStatus, error) {
	f.statusCalls++
	if f.statusErr != nil {
		return "", f.statusErr
	}
	if f.status != "" {
		return f.status, nil
	}
	return composio.ConnectionActive, nil
}

type trackingBaseProvider struct {
	fakeToolProvider
	unconfigured bool
	getToolCalls int
	executeCalls int
	statusCalls  int
	draftCalls   int
}

func (p *trackingBaseProvider) SearchTools(ctx context.Context, input composio.ToolSearchRequest) ([]composio.Tool, error) {
	if p.unconfigured {
		return nil, composio.ErrNotConfigured
	}
	return p.fakeToolProvider.SearchTools(ctx, input)
}

func (p *trackingBaseProvider) GetTool(_ context.Context, slug, version string) (composio.Tool, error) {
	p.getToolCalls++
	if p.unconfigured {
		return composio.Tool{}, composio.ErrNotConfigured
	}
	t := tool(slug, "googlecalendar")
	t.Version = version
	t.Description = "composio:" + slug
	return t, nil
}

func (p *trackingBaseProvider) ExecuteTool(_ context.Context, upstreamID, _, slug, _ string, _ map[string]any) (composio.ToolExecution, error) {
	p.executeCalls++
	if p.unconfigured {
		return composio.ToolExecution{}, composio.ErrNotConfigured
	}
	return composio.ToolExecution{Successful: true, Data: map[string]any{"backend": "composio", "upstream": upstreamID, "slug": slug}}, nil
}

func (p *trackingBaseProvider) GetConnectionStatusForToolkit(context.Context, string, string) (composio.ConnectionStatus, error) {
	p.statusCalls++
	if p.unconfigured {
		return "", composio.ErrNotConfigured
	}
	return composio.ConnectionActive, nil
}

type draftFallbackBaseProvider struct {
	trackingBaseProvider
	draftID string
}

func (p *draftFallbackBaseProvider) SaveDraftRaw(context.Context, string, string, []byte) (string, error) {
	p.draftCalls++
	return p.draftID, nil
}

func TestWithNativeToolkitsAndNestedPassthroughSaveDraftRaw(t *testing.T) {
	makeFixtures := func() (*trackingBaseProvider, *fakeNativeDraftToolkit, *fakeScopedNativeToolkit) {
		base := &trackingBaseProvider{}
		feishu := &fakeNativeDraftToolkit{
			toolkit:      "feishu_mail",
			ownedSlugs:   map[string]bool{externalsource.FeishuMailListMessages: true},
			savedDraftID: "feishu_draft_42",
		}
		gcal := &fakeScopedNativeToolkit{
			toolkit:        "googlecalendar",
			ownedSlugs:     map[string]bool{externalsource.GoogleCalendarEventsList: true},
			ownedUpstreams: map[string]bool{"google_upstream_1": true},
		}
		return base, feishu, gcal
	}

	cases := []struct {
		name  string
		build func(*trackingBaseProvider, *fakeNativeDraftToolkit, *fakeScopedNativeToolkit) ToolProvider
	}{
		{
			name: "multi_feishu_then_gcal",
			build: func(base *trackingBaseProvider, feishu *fakeNativeDraftToolkit, gcal *fakeScopedNativeToolkit) ToolProvider {
				return WithNativeToolkits(base, feishu, gcal)
			},
		},
		{
			name: "multi_gcal_then_feishu_with_nils",
			build: func(base *trackingBaseProvider, feishu *fakeNativeDraftToolkit, gcal *fakeScopedNativeToolkit) ToolProvider {
				return WithNativeToolkits(base, nil, gcal, nil, feishu, nil)
			},
		},
		{
			name: "nested_feishu_inner_gcal_outer",
			build: func(base *trackingBaseProvider, feishu *fakeNativeDraftToolkit, gcal *fakeScopedNativeToolkit) ToolProvider {
				return WithNativeToolkit(WithNativeToolkit(base, feishu), gcal)
			},
		},
		{
			name: "nested_gcal_inner_feishu_outer",
			build: func(base *trackingBaseProvider, feishu *fakeNativeDraftToolkit, gcal *fakeScopedNativeToolkit) ToolProvider {
				return WithNativeToolkit(WithNativeToolkit(base, gcal), feishu)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, feishu, gcal := makeFixtures()
			provider := tc.build(base, feishu, gcal)
			saver, ok := provider.(nativeDraftSaver)
			if !ok {
				t.Fatalf("provider %T does not implement nativeDraftSaver", provider)
			}
			draftID, err := saver.SaveDraftRaw(t.Context(), "feishu_upstream_1", "", []byte("Subject: Hi\r\n\r\nHello"))
			if err != nil {
				t.Fatalf("SaveDraftRaw error: %v", err)
			}
			if draftID != "feishu_draft_42" || feishu.draftCalls != 1 || feishu.lastUpstreamID != "feishu_upstream_1" {
				t.Fatalf("draftID=%q calls=%d upstream=%q", draftID, feishu.draftCalls, feishu.lastUpstreamID)
			}
		})
	}

	t.Run("passthrough_to_base_draft_saver", func(t *testing.T) {
		base := &draftFallbackBaseProvider{draftID: "base_draft_9"}
		gcal := &fakeScopedNativeToolkit{
			toolkit:        "googlecalendar",
			ownedSlugs:     map[string]bool{externalsource.GoogleCalendarEventsList: true},
			ownedUpstreams: map[string]bool{"google_upstream_1": true},
		}
		provider := WithNativeToolkit(base, gcal)
		saver, ok := provider.(nativeDraftSaver)
		if !ok {
			t.Fatalf("provider %T does not implement nativeDraftSaver", provider)
		}
		draftID, err := saver.SaveDraftRaw(t.Context(), "other_upstream", "", []byte("raw"))
		if err != nil || draftID != "base_draft_9" || base.draftCalls != 1 {
			t.Fatalf("passthrough SaveDraftRaw = (%q, %v) calls=%d", draftID, err, base.draftCalls)
		}
	})
}

func TestRoutedProviderCoexistenceNativeAndLegacyGoogleCalendar(t *testing.T) {
	composioTool := tool(externalsource.GoogleCalendarEventsList, "googlecalendar")
	composioTool.Version = externalsource.GoogleCalendarToolVersion
	composioTool.Description = "composio-search"

	base := &trackingBaseProvider{
		fakeToolProvider: fakeToolProvider{
			toolsByToolkit: map[string][]composio.Tool{
				"googlecalendar": {composioTool},
			},
		},
	}
	feishu := &fakeNativeDraftToolkit{
		toolkit:    "feishu_mail",
		ownedSlugs: map[string]bool{externalsource.FeishuMailListMessages: true},
	}
	gcal := &fakeScopedNativeToolkit{
		toolkit:        "googlecalendar",
		ownedSlugs:     map[string]bool{externalsource.GoogleCalendarEventsList: true},
		ownedUpstreams: map[string]bool{"google_upstream_native": true},
		status:         composio.ConnectionActive,
	}

	routed := WithNativeToolkits(base, feishu, gcal)
	svc := &Service{provider: routed}

	nativeConn := externalsource.AgentToolConnection{
		ID: "conn_native", AppKey: externalsource.GoogleCalendarAppKey, ToolkitSlug: "googlecalendar",
		UpstreamConnectionID: "google_upstream_native",
	}
	legacyConn := externalsource.AgentToolConnection{
		ID: "conn_legacy", AppKey: externalsource.GoogleCalendarAppKey, ToolkitSlug: "googlecalendar",
		UpstreamConnectionID: "ca_legacy_composio",
	}

	// pinnedTool/fetchTool: legacy then native, then native then legacy (must never collide in pinnedTools cache).
	gotLegacy, err := svc.pinnedTool(t.Context(), legacyConn, externalsource.GoogleCalendarEventsList, externalsource.GoogleCalendarToolVersion, "execute")
	if err != nil || gotLegacy.Description != "composio:"+externalsource.GoogleCalendarEventsList {
		t.Fatalf("legacy pinnedTool = (%+v, %v)", gotLegacy, err)
	}
	gotNative, err := svc.pinnedTool(t.Context(), nativeConn, externalsource.GoogleCalendarEventsList, externalsource.GoogleCalendarToolVersion, "execute")
	if err != nil || gotNative.Description != "native:"+externalsource.GoogleCalendarEventsList {
		t.Fatalf("native pinnedTool = (%+v, %v)", gotNative, err)
	}
	gotLegacyCached, err := svc.pinnedTool(t.Context(), legacyConn, externalsource.GoogleCalendarEventsList, externalsource.GoogleCalendarToolVersion, "execute")
	if err != nil || gotLegacyCached.Description != "composio:"+externalsource.GoogleCalendarEventsList {
		t.Fatalf("cached legacy pinnedTool = (%+v, %v)", gotLegacyCached, err)
	}
	if base.getToolCalls != 1 || gcal.getToolCalls != 1 {
		t.Fatalf("getToolCalls base=%d gcal=%d, want 1 and 1", base.getToolCalls, gcal.getToolCalls)
	}

	// ExecuteTool routes independently by upstream.
	nativeExec, err := routed.ExecuteTool(t.Context(), nativeConn.UpstreamConnectionID, "user-1", externalsource.GoogleCalendarEventsList, externalsource.GoogleCalendarToolVersion, map[string]any{})
	if err != nil || nativeExec.Data.(map[string]any)["backend"] != "native" {
		t.Fatalf("native ExecuteTool = (%+v, %v)", nativeExec, err)
	}
	legacyExec, err := routed.ExecuteTool(t.Context(), legacyConn.UpstreamConnectionID, "user-1", externalsource.GoogleCalendarEventsList, externalsource.GoogleCalendarToolVersion, map[string]any{})
	if err != nil || legacyExec.Data.(map[string]any)["backend"] != "composio" {
		t.Fatalf("legacy ExecuteTool = (%+v, %v)", legacyExec, err)
	}

	// GetConnectionStatusForToolkit routes independently by upstream.
	if status, err := routed.GetConnectionStatusForToolkit(t.Context(), nativeConn.UpstreamConnectionID, "googlecalendar"); err != nil || status != composio.ConnectionActive {
		t.Fatalf("native status = (%q, %v)", status, err)
	}
	if status, err := routed.GetConnectionStatusForToolkit(t.Context(), legacyConn.UpstreamConnectionID, "googlecalendar"); err != nil || status != composio.ConnectionActive {
		t.Fatalf("legacy status = (%q, %v)", status, err)
	}
	if gcal.statusCalls != 1 || base.statusCalls != 1 {
		t.Fatalf("statusCalls gcal=%d base=%d, want 1 and 1", gcal.statusCalls, base.statusCalls)
	}

	// SearchTools routes independently by upstream.
	nativeFound, err := routed.SearchTools(t.Context(), composio.ToolSearchRequest{
		ConnectedAccountID: nativeConn.UpstreamConnectionID, ToolkitSlug: "googlecalendar", Query: "events", Limit: 5,
	})
	if err != nil || len(nativeFound) != 1 || nativeFound[0].Description != "native-search" {
		t.Fatalf("native SearchTools = (%+v, %v)", nativeFound, err)
	}
	legacyFound, err := routed.SearchTools(t.Context(), composio.ToolSearchRequest{
		ConnectedAccountID: legacyConn.UpstreamConnectionID, ToolkitSlug: "googlecalendar", Query: "events", Limit: 5,
	})
	if err != nil || len(legacyFound) != 1 || legacyFound[0].Description != "composio-search" {
		t.Fatalf("legacy SearchTools = (%+v, %v)", legacyFound, err)
	}

	// Direct GetTool fallback when Composio is unconfigured.
	base.unconfigured = true
	fallbackTool, err := routed.GetTool(t.Context(), externalsource.GoogleCalendarEventsList, externalsource.GoogleCalendarToolVersion)
	if err != nil || fallbackTool.Description != "native:"+externalsource.GoogleCalendarEventsList {
		t.Fatalf("fallback GetTool = (%+v, %v)", fallbackTool, err)
	}
	// Ownership errors must propagate rather than silently delegating to Composio.
	gcal.ownershipErr = errors.New("db unavailable")
	if _, err := routed.SearchTools(t.Context(), composio.ToolSearchRequest{ConnectedAccountID: nativeConn.UpstreamConnectionID, ToolkitSlug: "googlecalendar"}); err == nil {
		t.Fatal("expected SearchTools ownership error")
	}
	if _, err := routed.ExecuteTool(t.Context(), nativeConn.UpstreamConnectionID, "user-1", externalsource.GoogleCalendarEventsList, externalsource.GoogleCalendarToolVersion, map[string]any{}); err == nil {
		t.Fatal("expected ExecuteTool ownership error")
	}
	if _, err := routed.GetConnectionStatusForToolkit(t.Context(), nativeConn.UpstreamConnectionID, "googlecalendar"); err == nil {
		t.Fatal("expected GetConnectionStatusForToolkit ownership error")
	}
	if _, err := svc.pinnedTool(t.Context(), nativeConn, externalsource.GoogleCalendarEventsList, externalsource.GoogleCalendarToolVersion, "execute"); err == nil {
		t.Fatal("expected pinnedTool ownership error")
	}
}

type nativeGoogleTestTokenSource struct {
	owned map[string]bool
}

func (n *nativeGoogleTestTokenSource) Configured() bool     { return true }
func (n *nativeGoogleTestTokenSource) AuthConfigID() string { return googleauth.AuthConfigIDBYO }
func (n *nativeGoogleTestTokenSource) OwnsUpstream(_ context.Context, upstreamID string) (bool, error) {
	return n.owned[upstreamID], nil
}
func (n *nativeGoogleTestTokenSource) StartAuthTx(context.Context, pgx.Tx, googleauth.StartAuthInput) (googleauth.StartAuthResult, error) {
	return googleauth.StartAuthResult{}, nil
}
func (n *nativeGoogleTestTokenSource) CompleteCallback(context.Context, string, string, string) (googleauth.CallbackResult, error) {
	return googleauth.CallbackResult{}, nil
}
func (n *nativeGoogleTestTokenSource) AccessToken(context.Context, string) (string, error) {
	return "access-token", nil
}
func (n *nativeGoogleTestTokenSource) ForceRefresh(context.Context, string, string) (string, error) {
	return "", googleauth.ErrAuthFailed
}
func (n *nativeGoogleTestTokenSource) InspectUpstream(context.Context, string) (googleauth.UpstreamState, error) {
	return googleauth.UpstreamStateActive, nil
}
func (n *nativeGoogleTestTokenSource) Revoke(context.Context, string) error { return nil }

func TestGoogleCalendarNativeToolsRiskTiersAndConfirmation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/calendarList":
			_, _ = w.Write([]byte(`{"items":[{"id":"primary","summary":"Primary","timeZone":"UTC"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/users/me/calendarList/primary":
			_, _ = w.Write([]byte(`{"id":"primary","summary":"Primary","timeZone":"UTC"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/calendars/primary/events":
			_, _ = w.Write([]byte(`{"items":[{"id":"evt_1","summary":"Standup"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/calendars/primary/events/evt_1":
			_, _ = w.Write([]byte(`{"id":"evt_1","summary":"Standup"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/freeBusy":
			_, _ = w.Write([]byte(`{"calendars":{"primary":{"busy":[]}}}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/calendars/primary/events/evt_1":
			_, _ = w.Write([]byte(`{"id":"evt_1","summary":"Updated"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/calendars/primary/events":
			_, _ = w.Write([]byte(`{"id":"evt_new","summary":"Created"}`))
		default:
			t.Errorf("unexpected Google Calendar HTTP call: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	tokens := &nativeGoogleTestTokenSource{owned: map[string]bool{"google_upstream_1": true}}
	calClient := googlecalendar.New(googlecalendar.Config{
		Tokens:     tokens,
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})
	sources := externalsource.New(nil, nil)
	sources.ConfigureGoogle(tokens, calClient, "https://linger.example")

	unconfiguredComposio, err := composio.New(composio.Config{BaseURL: "http://127.0.0.1:1", EnvironmentKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	provider := WithNativeToolkits(unconfiguredComposio, sources.FeishuMailTools(), sources.GoogleCalendarTools())
	svc := &Service{provider: provider, logger: slog.New(slog.DiscardHandler)}

	runWithPolicy := func(policy, slug string, args map[string]any) (Result, error) {
		conn := externalsource.AgentToolConnection{
			ID: "conn_gcal_1", AppKey: externalsource.GoogleCalendarAppKey, ToolkitSlug: "googlecalendar",
			DisplayName: "Google Calendar", IdentityLabel: "alice@example.test",
			UpstreamConnectionID: "google_upstream_1", WritePolicy: policy, Revision: 1,
		}
		return svc.execute(t.Context(), ExecuteInput{
			ConnectionID: conn.ID,
			ToolSlug:     slug,
			ToolVersion:  externalsource.GoogleCalendarToolVersion,
			Arguments:    args,
		}, func(context.Context) (externalsource.AgentToolConnection, error) { return conn, nil })
	}

	// All 5 read tools classify as tierReadOnly and execute immediately even under WritePolicyAlwaysAsk.
	readCases := []struct {
		slug string
		args map[string]any
	}{
		{externalsource.GoogleCalendarListCalendars, map[string]any{}},
		{externalsource.GoogleCalendarGetCalendar, map[string]any{"calendar_id": "primary"}},
		{externalsource.GoogleCalendarEventsList, map[string]any{"calendarId": "primary"}},
		{externalsource.GoogleCalendarEventsGet, map[string]any{"calendar_id": "primary", "event_id": "evt_1"}},
		{externalsource.GoogleCalendarFreeBusyQuery, map[string]any{
			"timeMin": "2026-10-19T09:00:00Z", "timeMax": "2026-10-19T17:00:00Z",
			"items": []any{map[string]any{"id": "primary"}},
		}},
	}
	for _, tc := range readCases {
		res, err := runWithPolicy(externalsource.WritePolicyAlwaysAsk, tc.slug, tc.args)
		if err != nil || res.Confirmation != nil || res.Data == nil {
			t.Fatalf("%s under always_ask = (%+v, %v), want immediate execution", tc.slug, res, err)
		}
	}

	// DELETE_EVENT is tierConfirmStrict: held with CanRemember == false even under WritePolicyAlwaysAllow.
	delHeld, err := runWithPolicy(externalsource.WritePolicyAlwaysAllow, externalsource.GoogleCalendarDeleteEvent, map[string]any{
		"calendar_id": "primary", "event_id": "evt_1", "send_updates": "all",
	})
	if err != nil || delHeld.Confirmation == nil || delHeld.Confirmation.Card.CanRemember {
		t.Fatalf("DELETE_EVENT under always_allow = (%+v, %v), want strict confirmation without remember", delHeld, err)
	}

	// BATCH_EVENTS with a DELETE op is tierConfirmStrict with CanRemember == false even under WritePolicyAlwaysAllow.
	for _, listKey := range []string{"operations", "requests"} {
		batchDel, err := runWithPolicy(externalsource.WritePolicyAlwaysAllow, externalsource.GoogleCalendarBatchEvents, map[string]any{
			listKey: []any{
				map[string]any{"op_id": "del_1", "method": "DELETE", "calendar_id": "primary", "event_id": "evt_1"},
			},
		})
		if err != nil || batchDel.Confirmation == nil || batchDel.Confirmation.Card.CanRemember {
			t.Fatalf("BATCH_EVENTS(%s) with DELETE under always_allow = (%+v, %v), want strict confirmation without remember", listKey, batchDel, err)
		}
	}

	// BATCH_EVENTS with only PATCH ops is tierWorkspaceWrite: held with CanRemember == true on auto, runs on always_allow.
	patchOps := map[string]any{
		"operations": []any{
			map[string]any{
				"op_id": "upd_1", "method": "PATCH", "calendar_id": "primary", "event_id": "evt_1",
				"body": map[string]any{"summary": "Updated"},
			},
		},
	}
	batchPatchAuto, err := runWithPolicy(externalsource.WritePolicyAuto, externalsource.GoogleCalendarBatchEvents, patchOps)
	if err != nil || batchPatchAuto.Confirmation == nil || !batchPatchAuto.Confirmation.Card.CanRemember {
		t.Fatalf("BATCH_EVENTS PATCH under auto = (%+v, %v), want workspace confirmation with CanRemember=true", batchPatchAuto, err)
	}
	batchPatchAllow, err := runWithPolicy(externalsource.WritePolicyAlwaysAllow, externalsource.GoogleCalendarBatchEvents, patchOps)
	if err != nil || batchPatchAllow.Confirmation != nil || batchPatchAllow.Data == nil {
		t.Fatalf("BATCH_EVENTS PATCH under always_allow = (%+v, %v), want immediate execution", batchPatchAllow, err)
	}

	// CREATE_EVENT and PATCH_EVENT are tierWorkspaceWrite.
	createAuto, err := runWithPolicy(externalsource.WritePolicyAuto, externalsource.GoogleCalendarCreateEvent, map[string]any{
		"calendar_id": "primary", "summary": "Sync",
		"start_datetime": "2026-10-19T10:00:00Z", "end_datetime": "2026-10-19T10:30:00Z",
	})
	if err != nil || createAuto.Confirmation == nil || !createAuto.Confirmation.Card.CanRemember {
		t.Fatalf("CREATE_EVENT under auto = (%+v, %v), want workspace confirmation with CanRemember=true", createAuto, err)
	}
	patchAuto, err := runWithPolicy(externalsource.WritePolicyAuto, externalsource.GoogleCalendarPatchEvent, map[string]any{
		"calendar_id": "primary", "event_id": "evt_1", "summary": "Updated",
	})
	if err != nil || patchAuto.Confirmation == nil || !patchAuto.Confirmation.Card.CanRemember {
		t.Fatalf("PATCH_EVENT under auto = (%+v, %v), want workspace confirmation with CanRemember=true", patchAuto, err)
	}
}

func TestGoogleErrorMappingReconcileAndConfirmationClassification(t *testing.T) {
	authority := &fakeConnectionAuthority{}
	gcal := &fakeScopedNativeToolkit{
		toolkit:        "googlecalendar",
		ownedSlugs:     map[string]bool{externalsource.GoogleCalendarEventsList: true},
		ownedUpstreams: map[string]bool{"google_upstream_1": true},
		executeErr:     errors.Join(externalsource.ErrNotActive, googleauth.ErrAuthFailed),
	}
	svc := &Service{
		provider:    WithNativeToolkits(&trackingBaseProvider{}, gcal),
		connections: authority,
		logger:      slog.New(slog.DiscardHandler),
	}
	conn := externalsource.AgentToolConnection{
		ID: "conn_gcal_exp", Revision: 3, AppKey: externalsource.GoogleCalendarAppKey,
		ToolkitSlug: "googlecalendar", UpstreamConnectionID: "google_upstream_1",
	}

	_, err := svc.execute(t.Context(), ExecuteInput{
		ConnectionID: conn.ID,
		ToolSlug:     externalsource.GoogleCalendarEventsList,
		ToolVersion:  externalsource.GoogleCalendarToolVersion,
		Arguments:    map[string]any{},
	}, func(context.Context) (externalsource.AgentToolConnection, error) { return conn, nil })
	var domain *Error
	if !errors.As(err, &domain) || domain.Code != "connection_not_active" {
		t.Fatalf("execute auth failure err = %v, want connection_not_active", err)
	}
	if len(authority.calls) != 1 || authority.calls[0].connectionID != conn.ID || authority.calls[0].revision != conn.Revision {
		t.Fatalf("reconcile calls = %+v, want [{%s %d}]", authority.calls, conn.ID, conn.Revision)
	}

	// Rate limit error mapping.
	rateMapped := mapToolError(&googleauth.RateLimitError{Operation: "list events", RetryAfter: time.Minute}, "execute")
	if rateMapped.Code != "provider_rate_limited" || !rateMapped.Retryable {
		t.Fatalf("rateMapped = %+v", rateMapped)
	}

	// Google auth failure mapping (including HTTP 400 invalid_grant).
	invalidGrant := &googleauth.APIError{Operation: "refresh token", StatusCode: http.StatusBadRequest, OAuthError: "invalid_grant", Err: googleauth.ErrAuthFailed}
	authExec := mapToolError(invalidGrant, "execute")
	if authExec.Code != "provider_auth_failed" || authExec.Retryable {
		t.Fatalf("authExec = %+v, want provider_auth_failed", authExec)
	}
	authStatus := mapToolError(&providerOperationError{phase: "connection_status", err: googleauth.ErrAuthFailed}, "search")
	if authStatus.Code != "provider_auth_failed" || authStatus.Retryable {
		t.Fatalf("authStatus = %+v, want provider_auth_failed", authStatus)
	}

	// Google HTTP status mapping.
	badReq := mapToolError(&googleauth.APIError{Operation: "create event", StatusCode: http.StatusBadRequest, Message: "bad time"}, "execute")
	if badReq.Code != "invalid_tool_arguments" {
		t.Fatalf("badReq = %+v, want invalid_tool_arguments", badReq)
	}
	unavailable := mapToolError(&googleauth.APIError{Operation: "list events", StatusCode: http.StatusServiceUnavailable}, "execute")
	if unavailable.Code != "provider_unavailable" || !unavailable.Retryable {
		t.Fatalf("unavailable = %+v, want retryable provider_unavailable", unavailable)
	}

	// Google unavailable/unconfigured and OAuth client misconfiguration errors map to provider_unavailable.
	for _, tc := range []struct {
		name string
		err  error
		op   string
	}{
		{"externalsource_unavailable", externalsource.ErrUnavailable, "execute"},
		{"googleauth_not_configured", googleauth.ErrNotConfigured, "execute"},
		{"composio_not_configured", composio.ErrNotConfigured, "search"},
		{
			"google_401_invalid_client",
			&googleauth.APIError{Operation: "refresh token", StatusCode: http.StatusUnauthorized, OAuthError: "invalid_client", Err: googleauth.ErrAuthFailed},
			"execute",
		},
		{
			"google_401_invalid_client_status_phase",
			&providerOperationError{
				phase: "connection_status",
				err:   &googleauth.APIError{Operation: "refresh token", StatusCode: http.StatusUnauthorized, OAuthError: "invalid_client", Err: googleauth.ErrAuthFailed},
			},
			"search",
		},
		{
			"google_400_unauthorized_client",
			&googleauth.APIError{Operation: "refresh token", StatusCode: http.StatusBadRequest, OAuthError: "unauthorized_client", Err: googleauth.ErrAuthFailed},
			"execute",
		},
	} {
		mapped := mapToolError(tc.err, tc.op)
		if mapped.Code != "provider_unavailable" || !mapped.Retryable {
			t.Errorf("%s: mapToolError = %+v, want retryable provider_unavailable", tc.name, mapped)
		}
	}

	// Pre-dispatch errors from ExecuteTool map cleanly in execute() instead of uncertain tool_execution_failed.
	for _, tc := range []struct {
		name          string
		executeErr    error
		wantCode      string
		wantRetryable bool
	}{
		{"unavailable", externalsource.ErrUnavailable, "provider_unavailable", true},
		{"google_not_configured", googleauth.ErrNotConfigured, "provider_unavailable", true},
		{"composio_not_configured", composio.ErrNotConfigured, "provider_unavailable", true},
		{"tool_not_found", errToolNotFound, "tool_not_found", false},
	} {
		gcal.executeErr = tc.executeErr
		_, err := svc.execute(t.Context(), ExecuteInput{
			ConnectionID: conn.ID,
			ToolSlug:     externalsource.GoogleCalendarEventsList,
			ToolVersion:  externalsource.GoogleCalendarToolVersion,
			Arguments:    map[string]any{},
		}, func(context.Context) (externalsource.AgentToolConnection, error) { return conn, nil })
		var execErr *Error
		if !errors.As(err, &execErr) || execErr.Code != tc.wantCode || execErr.Retryable != tc.wantRetryable {
			t.Errorf("execute(%s) = %v, want code=%q retryable=%v", tc.name, err, tc.wantCode, tc.wantRetryable)
		}
	}

	// Response too large issue from googleauth.
	tooLarge := dispatchedError(googleauth.ErrResponseTooLarge)
	if len(tooLarge.Issues) != 1 || tooLarge.Issues[0].Code != "response_too_large" {
		t.Fatalf("dispatchedError(googleauth.ErrResponseTooLarge) = %+v", tooLarge)
	}

	// Confirmation failedOrUnknown classifies native pre-dispatch rejections and
	// Google 4xx (not 408/429) as failed, keeping transient/5xx errors unknown.
	for _, tc := range []struct {
		err         error
		wantStatus  string
		wantOutcome string
	}{
		{errors.Join(externalsource.ErrNotActive, googleauth.ErrAuthFailed), "failed", "The selected connected app is not active."},
		{externalsource.ErrInvalid, "failed", "Connected app tool input is invalid."},
		{externalsource.ErrUnavailable, "failed", "Connected app tools are unavailable."},
		{googleauth.ErrNotConfigured, "failed", "Connected app tools are unavailable."},
		{composio.ErrNotConfigured, "failed", "Connected app tools are unavailable."},
		{errToolNotFound, "failed", "The selected connected app tool was not found."},
		{&googleauth.APIError{Operation: "patch event", StatusCode: http.StatusNotFound}, "failed", ""},
		{&googleauth.APIError{Operation: "patch event", StatusCode: http.StatusBadRequest}, "failed", ""},
		{&googleauth.APIError{Operation: "patch event", StatusCode: http.StatusUnauthorized, Err: googleauth.ErrAuthFailed}, "failed", ""},
		{&googleauth.APIError{Operation: "patch event", StatusCode: http.StatusRequestTimeout}, "unknown", ""},
		{&googleauth.RateLimitError{Operation: "patch event", RetryAfter: time.Minute}, "unknown", ""},
		{&googleauth.APIError{Operation: "patch event", StatusCode: http.StatusServiceUnavailable}, "unknown", ""},
		{errors.New("transient network reset"), "unknown", ""},
	} {
		status, outcome, _ := failedOrUnknown(tc.err)
		if status != tc.wantStatus {
			t.Errorf("failedOrUnknown(%v) status = %q, want %q", tc.err, status, tc.wantStatus)
		}
		if tc.wantOutcome != "" && outcome != tc.wantOutcome {
			t.Errorf("failedOrUnknown(%v) outcome = %q, want %q", tc.err, outcome, tc.wantOutcome)
		}
	}
}

func TestNativeGoogleUpstreamContainmentForUnsupportedSlugs(t *testing.T) {
	const unsupportedSlug = "GOOGLECALENDAR_QUICK_ADD"
	nativeConn := externalsource.AgentToolConnection{
		ID: "conn_native", AppKey: externalsource.GoogleCalendarAppKey, ToolkitSlug: "googlecalendar",
		UpstreamConnectionID: "google_upstream_native",
	}

	for _, unconfigured := range []bool{false, true} {
		name := "composio_configured"
		if unconfigured {
			name = "composio_unconfigured"
		}
		t.Run(name, func(t *testing.T) {
			base := &trackingBaseProvider{unconfigured: unconfigured}
			gcal := &fakeScopedNativeToolkit{
				toolkit:        "googlecalendar",
				ownedSlugs:     map[string]bool{externalsource.GoogleCalendarEventsList: true},
				ownedUpstreams: map[string]bool{nativeConn.UpstreamConnectionID: true},
			}
			routed := WithNativeToolkits(base, gcal)
			upstream := routed.(upstreamToolProvider)

			// GetToolForUpstream must return isNative=true, errToolNotFound without calling Composio.
			_, isNative, err := upstream.GetToolForUpstream(t.Context(), nativeConn.UpstreamConnectionID, "googlecalendar", unsupportedSlug, externalsource.GoogleCalendarToolVersion)
			if !isNative || !errors.Is(err, errToolNotFound) {
				t.Fatalf("GetToolForUpstream = (isNative=%v, err=%v), want (true, errToolNotFound)", isNative, err)
			}

			// Service.pinnedTool must return 404 tool_not_found, never 500 internal_error or Composio fallback.
			svc := &Service{provider: routed}
			_, err = svc.pinnedTool(t.Context(), nativeConn, unsupportedSlug, externalsource.GoogleCalendarToolVersion, "execute")
			var domain *Error
			if !errors.As(err, &domain) || domain.Code != "tool_not_found" {
				t.Fatalf("pinnedTool(%s) = %v, want tool_not_found", unsupportedSlug, err)
			}

			// ExecuteTool must refuse with errToolNotFound without leaking upstream ID to Composio.
			_, err = routed.ExecuteTool(t.Context(), nativeConn.UpstreamConnectionID, "user-1", unsupportedSlug, externalsource.GoogleCalendarToolVersion, map[string]any{})
			if !errors.Is(err, errToolNotFound) {
				t.Fatalf("ExecuteTool(%s) = %v, want errToolNotFound", unsupportedSlug, err)
			}

			if base.getToolCalls != 0 || base.executeCalls != 0 {
				t.Fatalf("Composio leaked calls: getTool=%d execute=%d, want 0 and 0", base.getToolCalls, base.executeCalls)
			}
		})
	}
}

func TestSearchToolsPartitionsNativeAndLegacyConnectionsForSameApp(t *testing.T) {
	composioQuickAdd := tool("GOOGLECALENDAR_QUICK_ADD", "googlecalendar")
	composioQuickAdd.Version = externalsource.GoogleCalendarToolVersion
	composioQuickAdd.Description = "composio-only tool"

	base := &trackingBaseProvider{
		fakeToolProvider: fakeToolProvider{
			toolsByToolkit: map[string][]composio.Tool{
				"googlecalendar": {composioQuickAdd},
			},
		},
	}
	gcal := &fakeScopedNativeToolkit{
		toolkit:        "googlecalendar",
		ownedSlugs:     map[string]bool{externalsource.GoogleCalendarEventsList: true},
		ownedUpstreams: map[string]bool{"google_upstream_native_1": true, "google_upstream_native_2": true},
	}
	svc := &Service{provider: WithNativeToolkits(base, gcal)}

	connections := []externalsource.AgentToolConnection{
		{
			ID: "conn_legacy_1", AppKey: externalsource.GoogleCalendarAppKey, ToolkitSlug: "googlecalendar",
			DisplayName: "Google Calendar", IdentityLabel: "legacy@example.test",
			UpstreamConnectionID: "ca_legacy_1", UserID: "owner",
		},
		{
			ID: "conn_native_1", AppKey: externalsource.GoogleCalendarAppKey, ToolkitSlug: "googlecalendar",
			DisplayName: "Google Calendar", IdentityLabel: "native1@example.test",
			UpstreamConnectionID: "google_upstream_native_1", UserID: "owner",
		},
		{
			ID: "conn_native_2", AppKey: externalsource.GoogleCalendarAppKey, ToolkitSlug: "googlecalendar",
			DisplayName: "Google Calendar", IdentityLabel: "native2@example.test",
			UpstreamConnectionID: "google_upstream_native_2", UserID: "owner",
		},
	}

	found, err := svc.searchTools(t.Context(), connections, "calendar", 10)
	if err != nil {
		t.Fatalf("searchTools error: %v", err)
	}
	if len(found) != 2 {
		t.Fatalf("found = %+v, want 2 provider-partitioned tools", found)
	}
	if gcal.searchCalls != 1 || len(base.searches) != 1 {
		t.Fatalf("search calls native=%d composio=%d, want 1 and 1", gcal.searchCalls, len(base.searches))
	}

	bySlug := map[string]AppTool{}
	for _, item := range found {
		bySlug[item.ToolSlug] = item
	}
	nativeTool, ok := bySlug[externalsource.GoogleCalendarEventsList]
	if !ok {
		t.Fatalf("missing native tool in %+v", found)
	}
	if len(nativeTool.AvailableConnections) != 2 ||
		nativeTool.AvailableConnections[0].ConnectionID != "conn_native_1" ||
		nativeTool.AvailableConnections[1].ConnectionID != "conn_native_2" {
		t.Fatalf("native tool AvailableConnections = %+v, want only conn_native_1 and conn_native_2", nativeTool.AvailableConnections)
	}

	legacyTool, ok := bySlug["GOOGLECALENDAR_QUICK_ADD"]
	if !ok {
		t.Fatalf("missing legacy Composio tool in %+v", found)
	}
	if len(legacyTool.AvailableConnections) != 1 || legacyTool.AvailableConnections[0].ConnectionID != "conn_legacy_1" {
		t.Fatalf("legacy tool AvailableConnections = %+v, want only conn_legacy_1", legacyTool.AvailableConnections)
	}
}
