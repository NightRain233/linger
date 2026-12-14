package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentconnectedapps"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentcredential"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/document"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/voicelive"
	"github.com/simplexai-labs/linger/contracts-go/teamhubinternal"
)

var voiceLiveMailApps = []string{"gmail", "outlook", "feishu_mail"}

// voiceLiveAppSession is the Agent credential and one connected account.
type voiceLiveAppSession struct {
	principal  agentcredential.Principal
	token      string
	connection agentconnectedapps.ConnectedApp
}

// voiceLiveApp picks the account a call uses; output is what the live model
// is told instead when none, or more than one, fits.
func (s *Service) voiceLiveApp(ctx context.Context, session voicelive.Session, appKeys []string, account string) (voiceLiveAppSession, string, error) {
	principal, token, err := s.voiceLiveAgent(ctx, session)
	if errors.Is(err, errVoiceLiveAgentUnavailable) {
		return voiceLiveAppSession{}, voicelive.ErrorOutput("agent_unavailable"), nil
	}
	if err != nil {
		return voiceLiveAppSession{}, "", err
	}
	apps, err := s.agentConnectedApps.List(ctx, token)
	if err != nil {
		return voiceLiveAppSession{}, "", err
	}
	matched, output := selectVoiceLiveConnectedApp(apps, appKeys, account)
	if output != "" {
		return voiceLiveAppSession{}, output, nil
	}
	return voiceLiveAppSession{principal: principal, token: token, connection: matched}, "", nil
}

// selectVoiceLiveConnectedApp resolves one connected account for appKeys and an
// optional account hint. Passing an app key (for example "gmail") narrows to
// that app rather than falsely reporting app_not_connected, and an unmatched
// account hint when at least one requested app is connected returns
// choose_account with the real connected account identities.
func selectVoiceLiveConnectedApp(apps []agentconnectedapps.ConnectedApp, appKeys []string, account string) (agentconnectedapps.ConnectedApp, string) {
	connected := make([]agentconnectedapps.ConnectedApp, 0, len(apps))
	for _, app := range apps {
		if slices.Contains(appKeys, app.AppKey) {
			connected = append(connected, app)
		}
	}
	if len(connected) == 0 {
		return agentconnectedapps.ConnectedApp{}, voicelive.Output(map[string]any{
			"error":  "app_not_connected",
			"apps":   appKeys,
			"detail": "None of these apps are connected for this Agent; ask the user to connect one in Settings.",
		})
	}
	trimmed := strings.TrimSpace(account)
	matches := connected
	unmatchedAccount := false
	if trimmed != "" {
		if requestedKey, ok := matchVoiceLiveAppKey(appKeys, trimmed); ok {
			matches = filterConnectedAppsByKey(connected, requestedKey)
			if len(matches) == 0 {
				return agentconnectedapps.ConnectedApp{}, voicelive.Output(map[string]any{
					"error":  "app_not_connected",
					"apps":   []string{requestedKey},
					"detail": "That app is not connected for this Agent; ask the user to connect it in Settings.",
				})
			}
		} else {
			matches = filterConnectedAppsByIdentity(connected, trimmed)
			if len(matches) == 0 {
				matches = filterConnectedAppsByDisplayName(connected, trimmed)
			}
			if len(matches) == 0 {
				matches = connected
				unmatchedAccount = true
			}
		}
	}
	if len(matches) == 1 && !unmatchedAccount {
		return matches[0], ""
	}
	accounts := make([]string, 0, len(matches))
	for _, app := range matches {
		accounts = append(accounts, app.Identity)
	}
	detail := "Multiple accounts are connected; ask which one and call again with that exact address in account."
	if unmatchedAccount {
		detail = "account did not match a connected account; pass an exact address from accounts or omit account."
	}
	return agentconnectedapps.ConnectedApp{}, voicelive.Output(map[string]any{
		"error":    "choose_account",
		"accounts": accounts,
		"detail":   detail,
	})
}

func normalizeVoiceLiveAppKey(value string) string {
	trimmed := strings.ToLower(strings.TrimSpace(value))
	if trimmed == "" {
		return ""
	}
	replacer := strings.NewReplacer(" ", "_", "-", "_")
	return replacer.Replace(trimmed)
}

func matchVoiceLiveAppKey(appKeys []string, candidate string) (string, bool) {
	normalized := normalizeVoiceLiveAppKey(candidate)
	if normalized == "" {
		return "", false
	}
	for _, key := range appKeys {
		if normalizeVoiceLiveAppKey(key) == normalized {
			return key, true
		}
	}
	return "", false
}

func filterConnectedAppsByKey(apps []agentconnectedapps.ConnectedApp, key string) []agentconnectedapps.ConnectedApp {
	matches := make([]agentconnectedapps.ConnectedApp, 0, len(apps))
	for _, app := range apps {
		if app.AppKey == key {
			matches = append(matches, app)
		}
	}
	return matches
}

func filterConnectedAppsByIdentity(apps []agentconnectedapps.ConnectedApp, account string) []agentconnectedapps.ConnectedApp {
	matches := make([]agentconnectedapps.ConnectedApp, 0, len(apps))
	for _, app := range apps {
		if strings.EqualFold(app.Identity, account) {
			matches = append(matches, app)
		}
	}
	return matches
}

func filterConnectedAppsByDisplayName(apps []agentconnectedapps.ConnectedApp, name string) []agentconnectedapps.ConnectedApp {
	matches := make([]agentconnectedapps.ConnectedApp, 0, len(apps))
	for _, app := range apps {
		if app.DisplayName != "" && strings.EqualFold(strings.TrimSpace(app.DisplayName), name) {
			matches = append(matches, app)
		}
	}
	return matches
}

// call runs one read the connector commands make; output is the error the
// live model is told instead.
func (s *Service) voiceLiveAppCall(ctx context.Context, app voiceLiveAppSession, request teamhubinternal.VoiceLiveToolCall, slug string, arguments map[string]any) (map[string]any, string, error) {
	result, err := s.agentConnectedApps.Execute(
		agentconnectedapps.WithOperationID(ctx, voiceLiveInvocationID(voicelive.Session{ID: request.VoiceSessionId}, request)),
		app.token, agentconnectedapps.ExecuteInput{
			ConnectionID: app.connection.ConnectionID, ToolSlug: slug,
			ToolVersion: voicelive.ConnectorVersions[app.connection.AppKey], Arguments: arguments,
		})
	var domain *agentconnectedapps.Error
	if errors.As(err, &domain) {
		return nil, voicelive.Output(map[string]string{"error": domain.Code, "detail": voicelive.Snippet(domain.Message)}), nil
	}
	if err != nil {
		return nil, "", err
	}
	if result.Confirmation != nil {
		return nil, voicelive.ErrorOutput("not_a_read"), nil
	}
	data, _ := result.Data.(map[string]any)
	return data, "", nil
}

func (s *Service) runVoiceLiveAppTool(ctx context.Context, session voicelive.Session, request teamhubinternal.VoiceLiveToolCall) (string, error) {
	var args voicelive.AppArguments
	if voicelive.DecodeArguments(request.Arguments, &args) != nil {
		return "", voicelive.ErrInvalid
	}
	switch request.Name {
	case voicelive.ToolSaveEmailDraft:
		return s.saveVoiceLiveEmailDraft(ctx, session, request, args)
	case voicelive.ToolSendEmailCanvas:
		return s.sendVoiceLiveEmailCanvas(ctx, session, request, args)
	case voicelive.ToolSendSlack:
		return s.sendVoiceLiveSlack(ctx, session, request, args)
	case voicelive.ToolSlackInbox:
		return s.voiceLiveSlackInbox(ctx, session, request, args)
	}
	keys := voiceLiveMailApps
	switch request.Name {
	case voicelive.ToolSearchSlack, voicelive.ToolReadSlack:
		keys = []string{"slack"}
	case voicelive.ToolListCalendar, voicelive.ToolFindFreeTime:
		keys = []string{"google_calendar"}
	}
	app, output, err := s.voiceLiveApp(ctx, session, keys, args.Account)
	if output != "" || err != nil {
		return output, err
	}
	call := func(slug string, arguments map[string]any) (map[string]any, string, error) {
		return s.voiceLiveAppCall(ctx, app, request, slug, arguments)
	}
	account := app.connection.Identity
	switch request.Name {
	case voicelive.ToolSearchMail:
		var raw map[string]any
		if app.connection.AppKey == "feishu_mail" {
			// Feishu lists one folder at a time; only a search reaches every folder.
			folder := args.Folder
			if folder != "sent" && (folder != "all" || strings.TrimSpace(args.Query) == "") {
				folder = "inbox"
			}
			arguments := map[string]any{"folder": folder, "page_size": voicelive.AppResultLimit}
			if query := strings.TrimSpace(args.Query); query != "" {
				arguments["query"] = query
			}
			if bool(args.UnreadOnly) {
				arguments["unread_only"] = true
			}
			raw, output, err = call("FEISHU_MAIL_LIST_MESSAGES", arguments)
		} else if app.connection.AppKey == "gmail" {
			raw, output, err = call("GMAIL_FETCH_EMAILS", map[string]any{
				"query":           voicelive.GmailQuery(args.Query, args.Folder, bool(args.UnreadOnly)),
				"max_results":     voicelive.AppResultLimit,
				"include_payload": false, "include_spam_trash": false,
			})
		} else {
			raw, output, err = call(voicelive.OutlookMailSearch(args.Query, args.Folder, bool(args.UnreadOnly)))
		}
		if output != "" || err != nil {
			return output, err
		}
		list, ok := voicelive.ListRows(raw, "messages", "value")
		if !ok {
			return voicelive.ErrorOutput("incomplete_response"), nil
		}
		messages := make([]map[string]any, 0, len(list))
		for _, message := range list {
			messages = append(messages, voicelive.MailSummary(app.connection.AppKey, message))
		}
		return voicelive.Output(map[string]any{"account": account, "messages": messages}), nil
	case voicelive.ToolReadMail:
		if strings.TrimSpace(args.MessageID) == "" {
			return "", voicelive.ErrInvalid
		}
		slug, arguments := "OUTLOOK_GET_MESSAGE", map[string]any{"message_id": strings.TrimSpace(args.MessageID)}
		switch app.connection.AppKey {
		case "gmail":
			slug, arguments["format"] = "GMAIL_FETCH_MESSAGE_BY_MESSAGE_ID", "full"
		case "feishu_mail":
			slug = "FEISHU_MAIL_GET_MESSAGE"
		}
		raw, output, err := call(slug, arguments)
		if output != "" || err != nil {
			return output, err
		}
		if app.connection.AppKey == "feishu_mail" {
			raw = voiceLiveRecord(raw["message"])
		}
		return voicelive.Output(voicelive.MailMessage(app.connection.AppKey, raw)), nil
	case voicelive.ToolSearchSlack:
		if !voicelive.ValidQuery(args.Query) {
			return "", voicelive.ErrInvalid
		}
		raw, output, err := call("SLACK_SEARCH_MESSAGES", map[string]any{
			"query": strings.TrimSpace(args.Query), "count": voicelive.AppResultLimit, "cursor": "*",
			"sort": "timestamp", "sort_dir": "desc", "highlight": false, "auto_paginate": false,
		})
		if output != "" || err != nil {
			return output, err
		}
		list, ok := voicelive.ListRows(voiceLiveRecord(raw["messages"]), "matches")
		if !ok {
			return voicelive.ErrorOutput("incomplete_response"), nil
		}
		messages := make([]map[string]any, 0, len(list))
		for _, message := range list {
			messages = append(messages, voicelive.SlackMessage(message, ""))
		}
		return voicelive.Output(map[string]any{"messages": messages}), nil
	case voicelive.ToolReadSlack:
		channel := strings.TrimSpace(args.Channel)
		if channel == "" {
			return "", voicelive.ErrInvalid
		}
		channel, output, err = voiceLiveSlackChannel(call, channel)
		if output != "" || err != nil {
			return output, err
		}
		slug, arguments := "SLACK_FETCH_CONVERSATION_HISTORY", map[string]any{"channel": channel, "limit": voicelive.AppResultLimit}
		if thread := strings.TrimSpace(args.ThreadTS); thread != "" {
			slug, arguments["ts"] = "SLACK_FETCH_MESSAGE_THREAD_FROM_A_CONVERSATION", thread
		}
		raw, output, err := call(slug, arguments)
		if output != "" || err != nil {
			return output, err
		}
		list, ok := voicelive.ListRows(raw, "messages")
		if !ok {
			return voicelive.ErrorOutput("incomplete_response"), nil
		}
		messages := make([]map[string]any, 0, len(list))
		for _, message := range list {
			messages = append(messages, voicelive.SlackMessage(message, channel))
		}
		return voicelive.Output(map[string]any{"channel_id": channel, "messages": messages}), nil
	case voicelive.ToolListCalendar, voicelive.ToolFindFreeTime:
		return runVoiceLiveCalendarTool(request.Name, args, call)
	}
	return voicelive.ErrorOutput("unknown_tool"), nil
}

func runVoiceLiveCalendarTool(name string, args voicelive.AppArguments, call func(slug string, arguments map[string]any) (map[string]any, string, error)) (string, error) {
	from, to, ok := voicelive.AppTimeRange(args.From, args.To, time.Now())
	if !ok {
		return voicelive.ErrorDetailOutput("invalid_time_range", "Use local YYYY-MM-DD (to is exclusive) or RFC 3339 timestamps for from and to."), nil
	}
	if name == voicelive.ToolFindFreeTime {
		raw, output, err := call("GOOGLECALENDAR_FREE_BUSY_QUERY", map[string]any{
			"timeMin": from.Format(time.RFC3339), "timeMax": to.Format(time.RFC3339),
			"items": []map[string]string{{"id": "primary"}}, "calendarExpansionMax": 1,
		})
		if output != "" || err != nil {
			return output, err
		}
		minutes := args.Minutes
		if minutes <= 0 {
			minutes = 30
		}
		return voicelive.Output(map[string]any{"free": voicelive.FreeSlots(raw, "primary", from, to, minutes)}), nil
	}
	arguments := map[string]any{
		"calendarId": "primary", "maxResults": voicelive.AppResultLimit, "timeMin": from.Format(time.RFC3339),
		"timeMax": to.Format(time.RFC3339), "singleEvents": true, "orderBy": "startTime", "showDeleted": false,
	}
	if query := strings.TrimSpace(args.Query); query != "" {
		arguments["query"] = query
	}
	raw, output, err := call("GOOGLECALENDAR_EVENTS_LIST", arguments)
	if output != "" || err != nil {
		return output, err
	}
	list, ok := voicelive.ListRows(raw, "items", "events")
	if !ok {
		return voicelive.ErrorOutput("incomplete_response"), nil
	}
	events := make([]map[string]any, 0, len(list))
	for _, event := range list {
		events = append(events, voicelive.CalendarEvent(event))
	}
	return voicelive.Output(map[string]any{"events": events}), nil
}

func voiceLiveRecord(value any) map[string]any {
	if m, ok := value.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// voiceLiveMailCanvas reads the canvas a draft or a send uses and builds its
// message here, without calling Gmail.
func (s *Service) voiceLiveMailCanvas(ctx context.Context, session voicelive.Session, args voicelive.AppArguments) (voiceLiveAppSession, voiceLiveCanvasState, agentconnectedapps.CanvasDraft, string, error) {
	if strings.TrimSpace(args.DocumentID) == "" {
		return voiceLiveAppSession{}, voiceLiveCanvasState{}, agentconnectedapps.CanvasDraft{}, "", voicelive.ErrInvalid
	}
	// The canvas names its mail app, so it is read before an account of
	// that app is chosen.
	principal, err := s.voiceLiveAgentPrincipal(ctx, session)
	if errors.Is(err, errVoiceLiveAgentUnavailable) {
		return voiceLiveAppSession{}, voiceLiveCanvasState{}, agentconnectedapps.CanvasDraft{}, voicelive.ErrorOutput("agent_unavailable"), nil
	}
	if err != nil {
		return voiceLiveAppSession{}, voiceLiveCanvasState{}, agentconnectedapps.CanvasDraft{}, "", err
	}
	canvas, err := s.voiceLiveCanvas(ctx, principal, args.DocumentID)
	if output, handled := voiceLiveCanvasError(err); handled {
		return voiceLiveAppSession{}, canvas, agentconnectedapps.CanvasDraft{}, output, nil
	}
	if err != nil {
		return voiceLiveAppSession{}, canvas, agentconnectedapps.CanvasDraft{}, "", err
	}
	app, output, err := s.voiceLiveApp(ctx, session, []string{canvas.target}, args.Account)
	if output != "" || err != nil {
		return app, canvas, agentconnectedapps.CanvasDraft{}, output, err
	}
	held, err := s.queries.MailCanvasDeliveryHolds(ctx, args.DocumentID)
	if err != nil {
		return app, canvas, agentconnectedapps.CanvasDraft{}, "", err
	}
	// The card's delivery is the record of a Human send, whether or not an
	// editor has written it into the header yet.
	if canvas.fields["status"] == "sent" || held {
		// Named, so the model can tell this canvas from the one it meant.
		return app, canvas, agentconnectedapps.CanvasDraft{}, voicelive.Output(map[string]string{
			"error": "already_sent", "document_id": canvas.documentID, "subject": canvas.fields["subject"], "to": canvas.fields["to"],
			"detail": "This canvas was sent before. If the user means another email, find its own canvas; never say this one was just sent.",
		}), nil
	}
	built, err := s.canvas.MailCanvasDraftRaw(ctx, canvas.target, app.principal.TenantID, app.principal.AgentID, args.DocumentID, nil, nil, nil)
	var invalid *agentconnectedapps.CanvasDraftError
	if errors.As(err, &invalid) {
		return app, canvas, built, voicelive.Output(map[string]string{"error": "canvas_not_mailable", "detail": invalid.Message}), nil
	}
	return app, canvas, built, "", err
}

// voiceLiveDraftKey names a canvas's draft in one Gmail account.
func voiceLiveDraftKey(canvas voiceLiveCanvasState, app voiceLiveAppSession) string {
	return canvas.documentID + "\x00" + app.connection.ConnectionID
}

// knownVoiceLiveDraft is the draft saved here for the canvas, unless the
// canvas names another one since.
func (s *Service) knownVoiceLiveDraft(key string, canvas voiceLiveCanvasState) (savedCanvasDraft, bool) {
	loaded, ok := s.savedCanvasDrafts.Load(key)
	if !ok {
		return savedCanvasDraft{}, false
	}
	saved := loaded.(savedCanvasDraft)
	named := canvas.fields["external_id"]
	return saved, named == "" || named == saved.draftID
}

// voiceLiveCanvasDraft is the canvas's mail draft for its current content:
// one saved ahead (waiting for a save under way), or a new save.
func (s *Service) voiceLiveCanvasDraft(ctx context.Context, session voicelive.Session, request teamhubinternal.VoiceLiveToolCall, app voiceLiveAppSession, canvas voiceLiveCanvasState, built agentconnectedapps.CanvasDraft) (savedCanvasDraft, string, error) {
	if err := ctx.Err(); err != nil {
		return savedCanvasDraft{}, "", err
	}
	saved, job, ok := s.claimVoiceLiveCanvasDraftJob(ctx, session, request, app, canvas, built, "", true, false)
	if ok {
		return saved, "", nil
	}
	select {
	case <-job.done:
		return job.saved, job.output, job.err
	case <-ctx.Done():
		return savedCanvasDraft{}, "", ctx.Err()
	}
}

// startVoiceLiveCanvasDraft saves the draft in the background, after any
// save of it under way, so a yes need not wait for the whole upload. record
// also writes the draft into the canvas header, which changes the canvas.
func (s *Service) startVoiceLiveCanvasDraft(ctx context.Context, session voicelive.Session, request teamhubinternal.VoiceLiveToolCall, app voiceLiveAppSession, canvas voiceLiveCanvasState, built agentconnectedapps.CanvasDraft, record bool) {
	s.claimVoiceLiveCanvasDraftJob(ctx, session, request, app, canvas, built, "_draft", record, true)
}

// claimVoiceLiveCanvasDraftJob returns an already-saved draft for canvas,
// joins a matching save already running, or claims and starts the next save
// chained after any earlier in-flight save for the same canvas and connection.
func (s *Service) claimVoiceLiveCanvasDraftJob(ctx context.Context, session voicelive.Session, request teamhubinternal.VoiceLiveToolCall, app voiceLiveAppSession, canvas voiceLiveCanvasState, built agentconnectedapps.CanvasDraft, step string, record, logFailure bool) (savedCanvasDraft, *canvasDraftJob, bool) {
	key, digest, namedDraftID := voiceLiveDraftKey(canvas, app), canvas.draftDigest(), canvas.fields["external_id"]
	var previous *canvasDraftJob

	// Hold canvasDraftJobsMu only for the map lookup and claim, never across
	// network I/O or waits on a prior job.
	s.canvasDraftJobsMu.Lock()
	existing := s.canvasDraftJobs[key]
	if existing != nil {
		select {
		case <-existing.done:
			if existing.digest == digest && existing.err == nil && existing.output == "" && (namedDraftID == "" || namedDraftID == existing.saved.draftID) {
				s.canvasDraftJobsMu.Unlock()
				return existing.saved, nil, true
			}
		default:
			if existing.digest == digest && (namedDraftID == "" || namedDraftID == existing.namedDraftID) {
				s.canvasDraftJobsMu.Unlock()
				return savedCanvasDraft{}, existing, false
			}
			previous = existing
		}
	}
	job := &canvasDraftJob{digest: digest, namedDraftID: namedDraftID, done: make(chan struct{})}
	if s.canvasDraftJobs == nil {
		s.canvasDraftJobs = make(map[string]*canvasDraftJob)
	}
	s.canvasDraftJobs[key] = job
	s.canvasDraftJobsMu.Unlock()

	go func() {
		defer close(job.done)
		if previous != nil {
			<-previous.done
		}
		run, cancel := context.WithTimeout(context.WithoutCancel(ctx), voiceLiveConfirmedWriteTimeout)
		defer cancel()
		job.saved, job.output, job.err = s.storeVoiceLiveCanvasDraft(run, session, request, app, canvas, built, step, record)
		if logFailure && (job.err != nil || job.output != "") && s.logger != nil {
			s.logger.Warn("live canvas draft not saved ahead", "voice_session_id", session.ID, "output", job.output, "error", job.err)
		}
	}()
	return savedCanvasDraft{}, job, false
}

// storeVoiceLiveCanvasDraft saves built as the Agent's Gmail draft, or
// updates the draft the canvas or an earlier save here names. record also
// writes the draft into the canvas header.
func (s *Service) storeVoiceLiveCanvasDraft(ctx context.Context, session voicelive.Session, request teamhubinternal.VoiceLiveToolCall, app voiceLiveAppSession, canvas voiceLiveCanvasState, built agentconnectedapps.CanvasDraft, step string, record bool) (savedCanvasDraft, string, error) {
	key := voiceLiveDraftKey(canvas, app)
	draftID := canvas.fields["external_id"]
	if known, ok := s.knownVoiceLiveDraft(key, canvas); ok && draftID == "" {
		draftID = known.draftID
	}
	save := s.saveMailCanvasDraft
	if save == nil {
		save = s.agentConnectedApps.SaveMailCanvasDraft
	}
	draft, err := save(
		agentconnectedapps.WithOperationID(ctx, voiceLiveInvocationID(session, request)+step),
		app.token, app.connection.ConnectionID, canvas.target, draftID, built)
	var domain *agentconnectedapps.Error
	if errors.As(err, &domain) {
		return savedCanvasDraft{}, voicelive.Output(map[string]string{"error": domain.Code, "detail": voicelive.Snippet(domain.Message)}), nil
	}
	if err != nil {
		return savedCanvasDraft{}, "", err
	}
	if record {
		fields := map[string]string{}
		for name, value := range canvas.fields {
			fields[name] = value
		}
		fields["status"], fields["external_id"], fields["link"] = "draft", draft.DraftID, "https://mail.google.com/mail/#drafts"
		s.recordVoiceLiveCanvasHeader(ctx, session, request, app.principal, canvas, fields, "draft")
	}
	saved := savedCanvasDraft{draftID: draft.DraftID, attachments: built.Attachments}
	s.savedCanvasDrafts.Store(key, saved)
	return saved, "", nil
}

// voiceLiveDraftSyncDelay is how long a canvas stays unchanged before its
// draft is saved ahead.
const voiceLiveDraftSyncDelay = 3 * time.Second

// scheduleVoiceLiveDraftSync saves a canvas's draft once the canvas has
// stayed unchanged for a moment, so sending it later waits only for the
// send. Each change starts the wait again.
func (s *Service) scheduleVoiceLiveDraftSync(session voicelive.Session, request teamhubinternal.VoiceLiveToolCall, documentID string) {
	// The entry exists before its timer can fire, so the timer only ever
	// reads a value set before it started.
	entry := &canvasDraftSync{}
	entry.timer = time.AfterFunc(voiceLiveDraftSyncDelay, func() {
		s.canvasDraftSyncs.CompareAndDelete(documentID, entry)
		s.syncVoiceLiveCanvasDraft(session, request, documentID)
	})
	if previous, loaded := s.canvasDraftSyncs.Swap(documentID, entry); loaded {
		previous.(*canvasDraftSync).timer.Stop()
	}
}

// syncVoiceLiveCanvasDraft saves the draft of a Gmail canvas that carries
// files, whose upload is what a send would wait for; a draft of text alone
// saves in a moment when asked. Nothing is written into the canvas, which
// the live model may be changing.
func (s *Service) syncVoiceLiveCanvasDraft(session voicelive.Session, request teamhubinternal.VoiceLiveToolCall, documentID string) {
	ctx, cancel := context.WithTimeout(context.Background(), voiceLiveConfirmedWriteTimeout)
	defer cancel()
	app, canvas, built, output, err := s.voiceLiveMailCanvas(ctx, session, voicelive.AppArguments{DocumentID: documentID})
	if err != nil && s.logger != nil {
		s.logger.Warn("live canvas draft not synced", "voice_session_id", session.ID, "document_id", documentID, "error", err)
	}
	if output != "" || err != nil || len(built.Attachments) == 0 {
		return
	}
	// Each content is its own save, idempotent on its own operation.
	sync := request
	sync.CallId = request.CallId + ":draft:" + canvas.draftDigest()
	s.startVoiceLiveCanvasDraft(ctx, session, sync, app, canvas, built, false)
}

// recordVoiceLiveCanvasHeader writes the header lines back, as the canvas
// Skill does after delivering. The email already went where it went, so a
// canvas the user changed meanwhile only keeps its old lines.
func (s *Service) recordVoiceLiveCanvasHeader(ctx context.Context, session voicelive.Session, request teamhubinternal.VoiceLiveToolCall, principal agentcredential.Principal, canvas voiceLiveCanvasState, fields map[string]string, step string) {
	if s.documents == nil {
		return
	}
	if voicelive.EmailCanvasHeader(canvas.target, fields) == voicelive.EmailCanvasHeader(canvas.target, canvas.fields) {
		return
	}
	change, err := json.Marshal([]map[string]string{{
		"kind": "edit_document", "parser_version": "markdown-v1", "command": "block_replace",
		"block_id": canvas.firstBlockID, "content": voicelive.EmailCanvasHeader(canvas.target, fields),
	}})
	if err != nil {
		return
	}
	_, err = s.documents.ApplySemanticMutation(ctx, document.ApplySemanticMutationInput{
		Principal: &principal, TargetKind: "room", TargetID: session.RoomID, DocumentID: canvas.documentID,
		SourceInvocationID: voiceLiveInvocationID(session, request) + "_" + step,
		SchemaVersion:      "blocknote-semantic-v1", ExpectedRevisionID: canvas.revisionID, SemanticChange: change,
	})
	if err != nil && s.logger != nil {
		s.logger.Warn("live canvas header not recorded", "voice_session_id", session.ID, "step", step, "error_type", fmt.Sprintf("%T", err))
	}
}

func (s *Service) saveVoiceLiveEmailDraft(ctx context.Context, session voicelive.Session, request teamhubinternal.VoiceLiveToolCall, args voicelive.AppArguments) (string, error) {
	app, canvas, built, output, err := s.voiceLiveMailCanvas(ctx, session, args)
	if output != "" || err != nil {
		return output, err
	}
	saved, output, err := s.voiceLiveCanvasDraft(ctx, session, request, app, canvas, built)
	if output != "" || err != nil {
		return output, err
	}
	return voicelive.Output(map[string]any{"status": "saved", "draft_id": saved.draftID, "account": app.connection.Identity, "attachments": saved.attachments}), nil
}

// sendVoiceLiveEmailCanvas sends the canvas once the user said yes, in a
// later turn, to exactly what they heard: the yes is bound to the canvas's
// recipients, subject, body and files. The question comes at once, built
// here; the Gmail draft saves while the user answers.
func (s *Service) sendVoiceLiveEmailCanvas(ctx context.Context, session voicelive.Session, request teamhubinternal.VoiceLiveToolCall, args voicelive.AppArguments) (string, error) {
	app, canvas, built, output, err := s.voiceLiveMailCanvas(ctx, session, args)
	if output != "" || err != nil {
		return output, err
	}
	if strings.TrimSpace(canvas.fields["to"]) == "" {
		return voicelive.ErrorDetailOutput("no_recipients", "Ask who the email goes to and set recipients with edit_email_canvas before sending."), nil
	}
	summary := fmt.Sprintf("Send the email %q from %s to %s", canvas.fields["subject"], app.connection.Identity, canvas.fields["to"])
	if cc := strings.TrimSpace(canvas.fields["cc"]); cc != "" {
		summary += ", cc " + cc
	}
	// Naming the attachments, or their absence, keeps the live voice from
	// promising a file the canvas does not hold.
	if len(built.Attachments) > 0 {
		summary += ", attaching " + strings.Join(built.Attachments, ", ")
	} else {
		summary += ", with no attachments"
	}
	summary += ". It cannot be undone."
	yes, err := s.voiceLiveConfirmed(ctx, session, request, bool(args.Confirmed), summary+"\x00"+canvas.draftDigest())
	if err != nil {
		return "", err
	}
	if !yes {
		s.startVoiceLiveCanvasDraft(ctx, session, request, app, canvas, built, true)
		return voicelive.NeedsConfirmation(summary), nil
	}
	saved, output, err := s.voiceLiveCanvasDraft(ctx, session, request, app, canvas, built)
	if output != "" || err != nil {
		return output, err
	}
	// The yes above is bound to this content, which the draft holds.
	sendSlug := "GMAIL_SEND_DRAFT"
	sendArgs := map[string]any{"draft_id": saved.draftID}
	if canvas.target == agentconnectedapps.MailCanvasOutlook {
		sendSlug = "OUTLOOK_SEND_DRAFT"
		sendArgs = map[string]any{"message_id": saved.draftID}
	}
	if canvas.target == agentconnectedapps.MailCanvasFeishu {
		sendSlug = "FEISHU_MAIL_SEND_DRAFT"
	}
	status, outcome, output, err := s.voiceLiveWrite(ctx, session, request, app, sendSlug, sendArgs, summary,
		func(string) (bool, error) { return true, nil })
	if output != "" || err != nil {
		return output, err
	}
	switch status {
	case "succeeded":
		fields := map[string]string{}
		for name, value := range canvas.fields {
			fields[name] = value
		}
		fields["status"], fields["external_id"] = "sent", saved.draftID
		if latest, err := s.voiceLiveCanvas(ctx, app.principal, args.DocumentID); err == nil {
			s.recordVoiceLiveCanvasHeader(ctx, session, request, app.principal, latest, fields, "sent")
		}
		return voicelive.Output(map[string]string{"status": "sent", "to": canvas.fields["to"], "subject": canvas.fields["subject"], "next": voicelive.SentNext}), nil
	case "failed":
		return voicelive.Output(map[string]string{"error": "send_failed", "detail": voicelive.Snippet(outcome)}), nil
	}
	return voicelive.Output(map[string]string{"status": "outcome_unknown", "detail": voicelive.Snippet(outcome)}), nil
}

// voiceLiveConfirmedWriteTimeout bounds a write the user said yes to; the
// live voice waits as long for it (live-worker.ts confirmedWriteTimeoutMs).
const voiceLiveConfirmedWriteTimeout = time.Minute

// voiceLiveConfirmedWrite runs one connector write the user said yes to, in
// a later turn, after hearing summary: TeamHub holds the write for
// confirmation, and the yes is bound to exactly the held call. output is what
// the live model is told instead: the question to ask, or a provider refusal.
func (s *Service) voiceLiveConfirmedWrite(ctx context.Context, session voicelive.Session, request teamhubinternal.VoiceLiveToolCall, app voiceLiveAppSession, slug string, arguments map[string]any, summary string, confirmed bool) (status, outcome, output string, err error) {
	return s.voiceLiveWrite(ctx, session, request, app, slug, arguments, summary, func(digest string) (bool, error) {
		return s.voiceLiveConfirmed(ctx, session, request, confirmed, summary+"\x00"+digest)
	})
}

// voiceLiveWrite holds one connector write for confirmation and runs it once
// confirm accepts the held call's digest.
func (s *Service) voiceLiveWrite(ctx context.Context, session voicelive.Session, request teamhubinternal.VoiceLiveToolCall, app voiceLiveAppSession, slug string, arguments map[string]any, summary string, confirm func(digest string) (bool, error)) (status, outcome, output string, err error) {
	prepared, err := s.agentConnectedApps.Execute(
		agentconnectedapps.WithOperationID(ctx, voiceLiveInvocationID(session, request)),
		app.token, agentconnectedapps.ExecuteInput{
			ConnectionID: app.connection.ConnectionID, ToolSlug: slug,
			ToolVersion: voicelive.ConnectorVersions[app.connection.AppKey], Arguments: arguments,
		})
	var domain *agentconnectedapps.Error
	if errors.As(err, &domain) {
		return "", "", voicelive.Output(map[string]string{"error": domain.Code, "detail": voicelive.Snippet(domain.Message)}), nil
	}
	if err != nil {
		return "", "", "", err
	}
	if prepared.Confirmation == nil {
		return "", "", "", fmt.Errorf("%s was not held for confirmation", slug)
	}
	ok, err := confirm(prepared.Confirmation.Digest)
	if err != nil {
		return "", "", "", err
	}
	if !ok {
		return "", "", voicelive.NeedsConfirmation(summary), nil
	}
	// The user said yes: the write runs to its end even when the live voice
	// stops waiting for it, so a slow provider never cuts it off half way.
	run, cancel := context.WithTimeout(context.WithoutCancel(ctx), voiceLiveConfirmedWriteTimeout)
	defer cancel()
	status, outcome, _ = s.agentConnectedApps.ExecuteConfirmed(run, voiceLiveInvocationID(session, request),
		session.TenantID, session.Agent.ID, prepared.Confirmation.Connection.ID, prepared.Confirmation.Action)
	return status, outcome, "", nil
}
