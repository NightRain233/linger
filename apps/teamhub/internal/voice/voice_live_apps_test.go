package voice

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentconnectedapps"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/composio"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/externalsource"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googleauth"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/googlecalendar"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/voicelive"
	"github.com/simplexai-labs/linger/contracts-go/teamhubinternal"
)

const draftTestHangGuard = 5 * time.Second

// notifyDoneCtx signals when voiceLiveCanvasDraft enters its select wait on
// job.done after claiming or joining a draft job.
type notifyDoneCtx struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func newNotifyDoneCtx(parent context.Context) (*notifyDoneCtx, <-chan struct{}) {
	waiting := make(chan struct{})
	return &notifyDoneCtx{Context: parent, waiting: waiting}, waiting
}

func (c *notifyDoneCtx) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

type draftCallResult struct {
	saved  savedCanvasDraft
	output string
	err    error
}

type draftSaveCall struct {
	draftID      string
	sourceDigest string
}

func testVoiceLiveDraftEnv(subject, body, externalID string) (voicelive.Session, teamhubinternal.VoiceLiveToolCall, voiceLiveAppSession, voiceLiveCanvasState, agentconnectedapps.CanvasDraft) {
	session := voicelive.Session{ID: "vs-1", RoomID: "room-1", TenantID: "tenant-1"}
	request := teamhubinternal.VoiceLiveToolCall{VoiceSessionId: "vs-1", CallId: "call-1"}
	app := voiceLiveAppSession{
		token: "tok-1",
		connection: agentconnectedapps.ConnectedApp{
			ConnectionID: "conn-1",
			AppKey:       agentconnectedapps.MailCanvasGmail,
			Identity:     "sender@example.com",
		},
	}
	fields := map[string]string{
		"to":      "alice@example.com",
		"subject": subject,
	}
	if externalID != "" {
		fields["external_id"] = externalID
	}
	canvas := voiceLiveCanvasState{
		target:       agentconnectedapps.MailCanvasGmail,
		documentID:   "doc-1",
		revisionID:   "rev-1",
		firstBlockID: "blk-1",
		fields:       fields,
		body:         body,
	}
	built := agentconnectedapps.CanvasDraft{
		DocumentID:   canvas.documentID,
		SourceDigest: canvas.draftDigest(),
		Attachments:  []string{"brief.pdf"},
	}
	return session, request, app, canvas, built
}

func currentDraftJob(svc *Service, key string) *canvasDraftJob {
	svc.canvasDraftJobsMu.Lock()
	defer svc.canvasDraftJobsMu.Unlock()
	return svc.canvasDraftJobs[key]
}

func awaitSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(draftTestHangGuard):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func awaitDraftResult(t *testing.T, ch <-chan draftCallResult, label string) draftCallResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(draftTestHangGuard):
		t.Fatalf("timed out waiting for %s", label)
		return draftCallResult{}
	}
}

func TestVoiceLiveCanvasDraftConcurrentAsyncStarts(t *testing.T) {
	const callers = 8
	session, request, app, canvas, built := testVoiceLiveDraftEnv("Weekly update", "Body A", "")
	key := voiceLiveDraftKey(canvas, app)

	started := make(chan struct{}, callers)
	release := make(chan struct{})
	var calls atomic.Int32

	svc := &Service{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		saveMailCanvasDraft: func(_ context.Context, _, _, _, _ string, _ agentconnectedapps.CanvasDraft) (composio.GmailDraft, error) {
			calls.Add(1)
			started <- struct{}{}
			<-release
			return composio.GmailDraft{DraftID: "draft-async-1"}, nil
		},
	}

	gate := make(chan struct{})
	ready := make(chan struct{}, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			ready <- struct{}{}
			<-gate
			svc.startVoiceLiveCanvasDraft(t.Context(), session, request, app, canvas, built, true)
		}()
	}

	for range callers {
		awaitSignal(t, ready, "caller ready")
	}
	close(gate)
	wg.Wait()

	awaitSignal(t, started, "single async draft save start")
	job := currentDraftJob(svc, key)
	if job == nil {
		t.Fatal("expected claimed draft job")
	}
	close(release)
	awaitSignal(t, job.done, "async draft job completion")

	if got := calls.Load(); got != 1 {
		t.Fatalf("SaveMailCanvasDraft calls = %d, want 1", got)
	}
	saved, ok := svc.knownVoiceLiveDraft(key, canvas)
	if !ok || saved.draftID != "draft-async-1" {
		t.Fatalf("knownVoiceLiveDraft = (%+v, %v), want draft-async-1", saved, ok)
	}
}

func TestVoiceLiveCanvasDraftConcurrentSyncAndAsync(t *testing.T) {
	t.Run("sync_starts_first_async_arrives_midflight", func(t *testing.T) {
		session, request, app, canvas, built := testVoiceLiveDraftEnv("Hello", "Body A", "")
		key := voiceLiveDraftKey(canvas, app)

		started := make(chan struct{}, 2)
		release := make(chan struct{})
		var calls atomic.Int32

		svc := &Service{
			logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			saveMailCanvasDraft: func(_ context.Context, _, _, _, _ string, _ agentconnectedapps.CanvasDraft) (composio.GmailDraft, error) {
				calls.Add(1)
				started <- struct{}{}
				<-release
				return composio.GmailDraft{DraftID: "draft-sync-first"}, nil
			},
		}

		syncResCh := make(chan draftCallResult, 1)
		go func() {
			saved, output, err := svc.voiceLiveCanvasDraft(t.Context(), session, request, app, canvas, built)
			syncResCh <- draftCallResult{saved: saved, output: output, err: err}
		}()

		awaitSignal(t, started, "sync save start")
		syncJob := currentDraftJob(svc, key)
		if syncJob == nil {
			t.Fatal("expected sync draft job to be claimed")
		}

		// Async pre-save arrives while sync save is still blocked in-flight.
		svc.startVoiceLiveCanvasDraft(t.Context(), session, request, app, canvas, built, true)
		if got := currentDraftJob(svc, key); got != syncJob {
			t.Fatal("async save replaced in-flight sync job instead of joining it")
		}

		close(release)
		res := awaitDraftResult(t, syncResCh, "sync save result")
		if res.err != nil || res.output != "" || res.saved.draftID != "draft-sync-first" {
			t.Fatalf("sync result = %+v, want draft-sync-first with no error", res)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("SaveMailCanvasDraft calls = %d, want 1", got)
		}
	})

	t.Run("async_starts_first_sync_arrives_midflight", func(t *testing.T) {
		session, request, app, canvas, built := testVoiceLiveDraftEnv("Hello", "Body A", "")
		key := voiceLiveDraftKey(canvas, app)

		started := make(chan struct{}, 2)
		release := make(chan struct{})
		var calls atomic.Int32

		svc := &Service{
			logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			saveMailCanvasDraft: func(_ context.Context, _, _, _, _ string, _ agentconnectedapps.CanvasDraft) (composio.GmailDraft, error) {
				calls.Add(1)
				started <- struct{}{}
				<-release
				return composio.GmailDraft{DraftID: "draft-async-first"}, nil
			},
		}

		svc.startVoiceLiveCanvasDraft(t.Context(), session, request, app, canvas, built, true)
		awaitSignal(t, started, "async save start")
		asyncJob := currentDraftJob(svc, key)
		if asyncJob == nil {
			t.Fatal("expected async draft job to be claimed")
		}

		syncCtx, syncWaiting := newNotifyDoneCtx(t.Context())
		syncResCh := make(chan draftCallResult, 1)
		go func() {
			saved, output, err := svc.voiceLiveCanvasDraft(syncCtx, session, request, app, canvas, built)
			syncResCh <- draftCallResult{saved: saved, output: output, err: err}
		}()

		awaitSignal(t, syncWaiting, "sync caller waiting on async job")
		if got := currentDraftJob(svc, key); got != asyncJob {
			t.Fatal("sync save replaced in-flight async job instead of joining it")
		}

		close(release)
		res := awaitDraftResult(t, syncResCh, "sync save result")
		if res.err != nil || res.output != "" || res.saved.draftID != "draft-async-first" {
			t.Fatalf("sync result = %+v, want draft-async-first with no error", res)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("SaveMailCanvasDraft calls = %d, want 1", got)
		}
	})
}

func TestVoiceLiveCanvasDraftConcurrentSyncSaves(t *testing.T) {
	session, request, app, canvas, built := testVoiceLiveDraftEnv("Launch", "Body A", "")
	key := voiceLiveDraftKey(canvas, app)

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32

	svc := &Service{
		saveMailCanvasDraft: func(_ context.Context, _, _, _, _ string, _ agentconnectedapps.CanvasDraft) (composio.GmailDraft, error) {
			calls.Add(1)
			started <- struct{}{}
			<-release
			return composio.GmailDraft{DraftID: "draft-shared"}, nil
		},
	}

	res1Ch := make(chan draftCallResult, 1)
	go func() {
		saved, output, err := svc.voiceLiveCanvasDraft(t.Context(), session, request, app, canvas, built)
		res1Ch <- draftCallResult{saved: saved, output: output, err: err}
	}()

	awaitSignal(t, started, "first sync save start")
	firstJob := currentDraftJob(svc, key)

	ctx2, waiting2 := newNotifyDoneCtx(t.Context())
	res2Ch := make(chan draftCallResult, 1)
	go func() {
		saved, output, err := svc.voiceLiveCanvasDraft(ctx2, session, request, app, canvas, built)
		res2Ch <- draftCallResult{saved: saved, output: output, err: err}
	}()

	awaitSignal(t, waiting2, "second sync caller joining first job")
	if got := currentDraftJob(svc, key); got != firstJob {
		t.Fatal("second sync save replaced first job instead of joining it")
	}

	close(release)
	res1 := awaitDraftResult(t, res1Ch, "first sync result")
	res2 := awaitDraftResult(t, res2Ch, "second sync result")

	for name, res := range map[string]draftCallResult{"first": res1, "second": res2} {
		if res.err != nil || res.output != "" || res.saved.draftID != "draft-shared" {
			t.Fatalf("%s sync result = %+v, want draft-shared with no error", name, res)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("SaveMailCanvasDraft calls = %d, want 1", got)
	}
}

func TestVoiceLiveCanvasDraftDifferentDigestsChainAndPropagateDraftID(t *testing.T) {
	session, request, app, canvasA, builtA := testVoiceLiveDraftEnv("Subject A", "Body A", "")
	_, _, _, canvasB, builtB := testVoiceLiveDraftEnv("Subject B", "Body B", "")

	startedA := make(chan struct{}, 1)
	releaseA := make(chan struct{})
	startedB := make(chan struct{}, 1)
	releaseB := make(chan struct{})

	var aFinished atomic.Bool
	var calls atomic.Int32
	var mu sync.Mutex
	var recorded []draftSaveCall

	svc := &Service{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		saveMailCanvasDraft: func(_ context.Context, _, _, _, draftID string, built agentconnectedapps.CanvasDraft) (composio.GmailDraft, error) {
			n := calls.Add(1)
			mu.Lock()
			recorded = append(recorded, draftSaveCall{draftID: draftID, sourceDigest: built.SourceDigest})
			mu.Unlock()
			switch n {
			case 1:
				startedA <- struct{}{}
				<-releaseA
				aFinished.Store(true)
				return composio.GmailDraft{DraftID: "draft-from-A"}, nil
			case 2:
				if !aFinished.Load() {
					t.Errorf("save B started before save A finished")
				}
				startedB <- struct{}{}
				<-releaseB
				return composio.GmailDraft{DraftID: draftID}, nil
			default:
				t.Errorf("unexpected SaveMailCanvasDraft call #%d", n)
				return composio.GmailDraft{}, errors.New("unexpected call")
			}
		},
	}

	svc.startVoiceLiveCanvasDraft(t.Context(), session, request, app, canvasA, builtA, true)
	awaitSignal(t, startedA, "save A start")

	ctxB, waitingB := newNotifyDoneCtx(t.Context())
	resBCh := make(chan draftCallResult, 1)
	go func() {
		saved, output, err := svc.voiceLiveCanvasDraft(ctxB, session, request, app, canvasB, builtB)
		resBCh <- draftCallResult{saved: saved, output: output, err: err}
	}()

	awaitSignal(t, waitingB, "save B waiting on chained job")
	select {
	case <-startedB:
		t.Fatal("save B began before save A finished")
	default:
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("SaveMailCanvasDraft calls while A in-flight = %d, want 1", got)
	}

	close(releaseA)
	awaitSignal(t, startedB, "save B start after A finished")
	close(releaseB)

	resB := awaitDraftResult(t, resBCh, "save B result")
	if resB.err != nil || resB.output != "" {
		t.Fatalf("save B result = %+v, want success", resB)
	}
	if resB.saved.draftID != "draft-from-A" {
		t.Fatalf("save B saved = %+v, want draft-from-A", resB.saved)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("SaveMailCanvasDraft calls = %d, want 2", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(recorded) != 2 {
		t.Fatalf("recorded calls = %+v, want 2", recorded)
	}
	if recorded[0].draftID != "" || recorded[0].sourceDigest != canvasA.draftDigest() {
		t.Fatalf("call 1 = %+v, want empty draftID and digest A", recorded[0])
	}
	if recorded[1].draftID != "draft-from-A" || recorded[1].sourceDigest != canvasB.draftDigest() {
		t.Fatalf("call 2 = %+v, want draftID draft-from-A and digest B", recorded[1])
	}
}

func TestVoiceLiveCanvasDraftFailureRetry(t *testing.T) {
	t.Run("go_error_retries_same_digest", func(t *testing.T) {
		session, request, app, canvas, built := testVoiceLiveDraftEnv("Retry err", "Body A", "")
		boom := errors.New("upstream timeout")
		var calls atomic.Int32

		svc := &Service{
			saveMailCanvasDraft: func(_ context.Context, _, _, _, _ string, _ agentconnectedapps.CanvasDraft) (composio.GmailDraft, error) {
				if calls.Add(1) == 1 {
					return composio.GmailDraft{}, boom
				}
				return composio.GmailDraft{DraftID: "draft-after-err"}, nil
			},
		}

		_, output, err := svc.voiceLiveCanvasDraft(t.Context(), session, request, app, canvas, built)
		if !errors.Is(err, boom) || output != "" {
			t.Fatalf("first call = (%q, %v), want error %v", output, err, boom)
		}

		saved, output, err := svc.voiceLiveCanvasDraft(t.Context(), session, request, app, canvas, built)
		if err != nil || output != "" || saved.draftID != "draft-after-err" {
			t.Fatalf("retry call = (%+v, %q, %v), want draft-after-err", saved, output, err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("SaveMailCanvasDraft calls = %d, want 2", got)
		}
	})

	t.Run("domain_error_output_retries_same_digest", func(t *testing.T) {
		session, request, app, canvas, built := testVoiceLiveDraftEnv("Retry domain", "Body A", "")
		var calls atomic.Int32

		svc := &Service{
			saveMailCanvasDraft: func(_ context.Context, _, _, _, _ string, _ agentconnectedapps.CanvasDraft) (composio.GmailDraft, error) {
				if calls.Add(1) == 1 {
					return composio.GmailDraft{}, &agentconnectedapps.Error{
						Code:      "provider_unavailable",
						Message:   "try again shortly",
						Retryable: true,
					}
				}
				return composio.GmailDraft{DraftID: "draft-after-domain"}, nil
			},
		}

		_, output, err := svc.voiceLiveCanvasDraft(t.Context(), session, request, app, canvas, built)
		if err != nil || !strings.Contains(output, "provider_unavailable") {
			t.Fatalf("first call = (%q, %v), want provider_unavailable output", output, err)
		}

		saved, output, err := svc.voiceLiveCanvasDraft(t.Context(), session, request, app, canvas, built)
		if err != nil || output != "" || saved.draftID != "draft-after-domain" {
			t.Fatalf("retry call = (%+v, %q, %v), want draft-after-domain", saved, output, err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("SaveMailCanvasDraft calls = %d, want 2", got)
		}
	})

	t.Run("async_failure_retries_on_sync_same_digest", func(t *testing.T) {
		session, request, app, canvas, built := testVoiceLiveDraftEnv("Retry async", "Body A", "")
		key := voiceLiveDraftKey(canvas, app)
		var calls atomic.Int32

		svc := &Service{
			logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			saveMailCanvasDraft: func(_ context.Context, _, _, _, _ string, _ agentconnectedapps.CanvasDraft) (composio.GmailDraft, error) {
				if calls.Add(1) == 1 {
					return composio.GmailDraft{}, errors.New("transient error")
				}
				return composio.GmailDraft{DraftID: "draft-after-async-err"}, nil
			},
		}

		svc.startVoiceLiveCanvasDraft(t.Context(), session, request, app, canvas, built, true)
		job := currentDraftJob(svc, key)
		if job == nil {
			t.Fatal("expected async job to be claimed")
		}
		awaitSignal(t, job.done, "failed async draft job")

		saved, output, err := svc.voiceLiveCanvasDraft(t.Context(), session, request, app, canvas, built)
		if err != nil || output != "" || saved.draftID != "draft-after-async-err" {
			t.Fatalf("retry call = (%+v, %q, %v), want draft-after-async-err", saved, output, err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("SaveMailCanvasDraft calls = %d, want 2", got)
		}
	})
}

func TestVoiceLiveCanvasDraftCanceledContextSkipsSave(t *testing.T) {
	session, request, app, canvas, built := testVoiceLiveDraftEnv("Canceled", "Body A", "")
	key := voiceLiveDraftKey(canvas, app)
	var calls atomic.Int32

	svc := &Service{
		saveMailCanvasDraft: func(_ context.Context, _, _, _, _ string, _ agentconnectedapps.CanvasDraft) (composio.GmailDraft, error) {
			calls.Add(1)
			return composio.GmailDraft{DraftID: "should-not-run"}, nil
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	saved, output, err := svc.voiceLiveCanvasDraft(ctx, session, request, app, canvas, built)
	if !errors.Is(err, context.Canceled) || output != "" || saved.draftID != "" {
		t.Fatalf("canceled call = (%+v, %q, %v), want context.Canceled", saved, output, err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("SaveMailCanvasDraft calls = %d, want 0", got)
	}
	if job := currentDraftJob(svc, key); job != nil {
		t.Fatalf("expected no job claimed on canceled context, got %+v", job)
	}
}

func TestVoiceLiveCanvasDraftRevertToCachedDigestWhileOtherInFlight(t *testing.T) {
	session, request, app, canvasA, builtA := testVoiceLiveDraftEnv("Subject A", "Body A", "")
	_, _, _, canvasB, builtB := testVoiceLiveDraftEnv("Subject B", "Body B", "")
	key := voiceLiveDraftKey(canvasA, app)

	startedB := make(chan struct{}, 1)
	releaseB := make(chan struct{})
	startedA2 := make(chan struct{}, 1)
	releaseA2 := make(chan struct{})

	var bFinished atomic.Bool
	var calls atomic.Int32
	var mu sync.Mutex
	var recorded []draftSaveCall

	svc := &Service{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		saveMailCanvasDraft: func(_ context.Context, _, _, _, draftID string, built agentconnectedapps.CanvasDraft) (composio.GmailDraft, error) {
			n := calls.Add(1)
			mu.Lock()
			recorded = append(recorded, draftSaveCall{draftID: draftID, sourceDigest: built.SourceDigest})
			mu.Unlock()
			switch n {
			case 1:
				return composio.GmailDraft{DraftID: "draft-1"}, nil
			case 2:
				startedB <- struct{}{}
				<-releaseB
				bFinished.Store(true)
				return composio.GmailDraft{DraftID: draftID}, nil
			case 3:
				if !bFinished.Load() {
					t.Errorf("revert save A started before in-flight save B finished")
				}
				startedA2 <- struct{}{}
				<-releaseA2
				return composio.GmailDraft{DraftID: draftID}, nil
			default:
				t.Errorf("unexpected SaveMailCanvasDraft call #%d", n)
				return composio.GmailDraft{}, errors.New("unexpected call")
			}
		},
	}

	// Step 1: initial save for digest A succeeds and populates savedCanvasDrafts.
	savedA1, output, err := svc.voiceLiveCanvasDraft(t.Context(), session, request, app, canvasA, builtA)
	if err != nil || output != "" || savedA1.draftID != "draft-1" {
		t.Fatalf("initial save A = (%+v, %q, %v), want draft-1", savedA1, output, err)
	}

	// Step 2: start save for digest B and block it mid-flight.
	svc.startVoiceLiveCanvasDraft(t.Context(), session, request, app, canvasB, builtB, true)
	awaitSignal(t, startedB, "in-flight save B start")

	// Step 3: sync save reverts back to digest A while B is still running.
	// It must NOT return stale cached A early; it must chain after B.
	ctxA2, waitingA2 := newNotifyDoneCtx(t.Context())
	resA2Ch := make(chan draftCallResult, 1)
	go func() {
		saved, output, err := svc.voiceLiveCanvasDraft(ctxA2, session, request, app, canvasA, builtA)
		resA2Ch <- draftCallResult{saved: saved, output: output, err: err}
	}()

	select {
	case <-waitingA2:
	case res := <-resA2Ch:
		t.Fatalf("revert to digest A returned stale cached draft early while B was in-flight: %+v", res)
	case <-time.After(draftTestHangGuard):
		t.Fatal("timed out waiting for revert A to claim chained job")
	}

	if got := calls.Load(); got != 2 {
		t.Fatalf("SaveMailCanvasDraft calls while B in-flight = %d, want 2", got)
	}

	close(releaseB)
	awaitSignal(t, startedA2, "chained revert save A start")
	close(releaseA2)

	resA2 := awaitDraftResult(t, resA2Ch, "revert save A result")
	if resA2.err != nil || resA2.output != "" || resA2.saved.draftID != "draft-1" {
		t.Fatalf("revert save A result = %+v, want draft-1", resA2)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("SaveMailCanvasDraft calls = %d, want 3", got)
	}

	mu.Lock()
	defer mu.Unlock()
	wantDigests := []string{canvasA.draftDigest(), canvasB.draftDigest(), canvasA.draftDigest()}
	wantDraftIDs := []string{"", "draft-1", "draft-1"}
	if len(recorded) != len(wantDigests) {
		t.Fatalf("recorded calls = %+v, want 3", recorded)
	}
	for i := range wantDigests {
		if recorded[i].sourceDigest != wantDigests[i] || recorded[i].draftID != wantDraftIDs[i] {
			t.Fatalf("call %d = %+v, want draftID=%q digest=%q", i+1, recorded[i], wantDraftIDs[i], wantDigests[i])
		}
	}

	cached, ok := svc.knownVoiceLiveDraft(key, canvasA)
	if !ok || cached.draftID != "draft-1" {
		t.Fatalf("final cached draft = (%+v, %v), want draft-1", cached, ok)
	}
}

func TestVoiceLiveCanvasDraftRevertToCachedDigestAfterFailedInterveningSave(t *testing.T) {
	cases := []struct {
		name      string
		failB     error
		wantErr   bool
		wantCode  string
		asyncStep bool
	}{
		{
			name:    "sync_revert_after_go_error",
			failB:   errors.New("mid-upload failure"),
			wantErr: true,
		},
		{
			name:     "sync_revert_after_domain_error",
			failB:    &agentconnectedapps.Error{Code: "provider_unavailable", Message: "upload interrupted", Retryable: true},
			wantCode: "provider_unavailable",
		},
		{
			name:      "async_revert_after_failed_async_save",
			failB:     errors.New("background upload failed"),
			asyncStep: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			session, request, app, canvasA, builtA := testVoiceLiveDraftEnv("Subject A", "Body A", "")
			_, _, _, canvasB, builtB := testVoiceLiveDraftEnv("Subject B", "Body B", "")
			key := voiceLiveDraftKey(canvasA, app)

			var calls atomic.Int32
			var mu sync.Mutex
			var recorded []draftSaveCall

			svc := &Service{
				logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				saveMailCanvasDraft: func(_ context.Context, _, _, _, draftID string, built agentconnectedapps.CanvasDraft) (composio.GmailDraft, error) {
					n := calls.Add(1)
					mu.Lock()
					recorded = append(recorded, draftSaveCall{draftID: draftID, sourceDigest: built.SourceDigest})
					mu.Unlock()
					switch n {
					case 1:
						return composio.GmailDraft{DraftID: "draft-1"}, nil
					case 2:
						return composio.GmailDraft{}, tc.failB
					case 3:
						return composio.GmailDraft{DraftID: draftID}, nil
					default:
						t.Errorf("unexpected SaveMailCanvasDraft call #%d", n)
						return composio.GmailDraft{}, errors.New("unexpected call")
					}
				},
			}

			// Step 1: save digest A succeeds and caches draft-1 in savedCanvasDrafts.
			savedA1, output, err := svc.voiceLiveCanvasDraft(t.Context(), session, request, app, canvasA, builtA)
			if err != nil || output != "" || savedA1.draftID != "draft-1" {
				t.Fatalf("initial save A = (%+v, %q, %v), want draft-1", savedA1, output, err)
			}

			// Step 2: intervening save for digest B fails after potentially mutating draft-1.
			if tc.asyncStep {
				svc.startVoiceLiveCanvasDraft(t.Context(), session, request, app, canvasB, builtB, true)
				jobB := currentDraftJob(svc, key)
				if jobB == nil {
					t.Fatal("expected async job B to be claimed")
				}
				awaitSignal(t, jobB.done, "failed async job B")
			} else {
				_, output, err = svc.voiceLiveCanvasDraft(t.Context(), session, request, app, canvasB, builtB)
				if tc.wantErr && !errors.Is(err, tc.failB) {
					t.Fatalf("save B err = %v, want %v", err, tc.failB)
				}
				if tc.wantCode != "" && (err != nil || !strings.Contains(output, tc.wantCode)) {
					t.Fatalf("save B = (%q, %v), want output containing %q", output, err, tc.wantCode)
				}
			}

			// Step 3: reverting to digest A must NOT short-circuit on stale cached A;
			// it must re-save A targeting draft-1.
			if tc.asyncStep {
				prevJob := currentDraftJob(svc, key)
				svc.startVoiceLiveCanvasDraft(t.Context(), session, request, app, canvasA, builtA, true)
				jobA2 := currentDraftJob(svc, key)
				if jobA2 == nil || jobA2 == prevJob {
					t.Fatal("expected async revert A to claim a new job")
				}
				awaitSignal(t, jobA2.done, "async revert A job")
				if jobA2.err != nil || jobA2.output != "" || jobA2.saved.draftID != "draft-1" {
					t.Fatalf("async revert A result = (%+v, %q, %v), want draft-1", jobA2.saved, jobA2.output, jobA2.err)
				}
			} else {
				savedA2, output, err := svc.voiceLiveCanvasDraft(t.Context(), session, request, app, canvasA, builtA)
				if err != nil || output != "" || savedA2.draftID != "draft-1" {
					t.Fatalf("revert save A = (%+v, %q, %v), want draft-1", savedA2, output, err)
				}
			}

			if got := calls.Load(); got != 3 {
				t.Fatalf("SaveMailCanvasDraft calls = %d, want 3", got)
			}

			mu.Lock()
			defer mu.Unlock()
			wantDraftIDs := []string{"", "draft-1", "draft-1"}
			wantDigests := []string{canvasA.draftDigest(), canvasB.draftDigest(), canvasA.draftDigest()}
			if len(recorded) != 3 {
				t.Fatalf("recorded calls = %+v, want 3", recorded)
			}
			for i := range wantDigests {
				if recorded[i].draftID != wantDraftIDs[i] || recorded[i].sourceDigest != wantDigests[i] {
					t.Fatalf("call %d = %+v, want draftID=%q digest=%q", i+1, recorded[i], wantDraftIDs[i], wantDigests[i])
				}
			}
		})
	}
}

func TestVoiceLiveCanvasDraftExternalIDChangeDoesNotReuseWrongDraft(t *testing.T) {
	session, request, app, canvasEmpty, built := testVoiceLiveDraftEnv("Same subject", "Same body", "")
	_, _, _, canvasDraft1, _ := testVoiceLiveDraftEnv("Same subject", "Same body", "draft-1")
	_, _, _, canvasDraft2, _ := testVoiceLiveDraftEnv("Same subject", "Same body", "draft-2")

	started1 := make(chan struct{}, 1)
	release1 := make(chan struct{})
	started2 := make(chan struct{}, 1)
	release2 := make(chan struct{})

	var calls atomic.Int32
	var mu sync.Mutex
	var draftIDs []string

	svc := &Service{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		saveMailCanvasDraft: func(_ context.Context, _, _, _, draftID string, _ agentconnectedapps.CanvasDraft) (composio.GmailDraft, error) {
			n := calls.Add(1)
			mu.Lock()
			draftIDs = append(draftIDs, draftID)
			mu.Unlock()
			switch n {
			case 1:
				started1 <- struct{}{}
				<-release1
				return composio.GmailDraft{DraftID: "draft-1"}, nil
			case 2:
				started2 <- struct{}{}
				<-release2
				return composio.GmailDraft{DraftID: draftID}, nil
			default:
				return composio.GmailDraft{DraftID: draftID}, nil
			}
		},
	}

	// Start in-flight save with empty external_id.
	svc.startVoiceLiveCanvasDraft(t.Context(), session, request, app, canvasEmpty, built, true)
	awaitSignal(t, started1, "first save start")

	// Caller with same digest but explicit external_id "draft-2" must NOT join
	// the in-flight empty-external_id job; it must chain a save targeting "draft-2".
	ctx2, waiting2 := newNotifyDoneCtx(t.Context())
	res2Ch := make(chan draftCallResult, 1)
	go func() {
		saved, output, err := svc.voiceLiveCanvasDraft(ctx2, session, request, app, canvasDraft2, built)
		res2Ch <- draftCallResult{saved: saved, output: output, err: err}
	}()

	awaitSignal(t, waiting2, "explicit draft-2 caller waiting")
	close(release1)
	awaitSignal(t, started2, "chained draft-2 save start")
	close(release2)

	res2 := awaitDraftResult(t, res2Ch, "draft-2 save result")
	if res2.err != nil || res2.output != "" || res2.saved.draftID != "draft-2" {
		t.Fatalf("draft-2 save result = %+v, want draft-2", res2)
	}

	// Same digest with matching external_id "draft-2" reuses the completed job.
	reused, output, err := svc.voiceLiveCanvasDraft(t.Context(), session, request, app, canvasDraft2, built)
	if err != nil || output != "" || reused.draftID != "draft-2" {
		t.Fatalf("reuse draft-2 = (%+v, %q, %v), want draft-2", reused, output, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("SaveMailCanvasDraft calls after reuse = %d, want 2", got)
	}

	// Same digest with different external_id "draft-1" must NOT reuse "draft-2".
	saved1, output, err := svc.voiceLiveCanvasDraft(t.Context(), session, request, app, canvasDraft1, built)
	if err != nil || output != "" || saved1.draftID != "draft-1" {
		t.Fatalf("save draft-1 = (%+v, %q, %v), want draft-1", saved1, output, err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("SaveMailCanvasDraft calls = %d, want 3", got)
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{"", "draft-2", "draft-1"}
	if len(draftIDs) != len(want) {
		t.Fatalf("draftIDs = %v, want %v", draftIDs, want)
	}
	for i := range want {
		if draftIDs[i] != want[i] {
			t.Fatalf("draftIDs[%d] = %q, want %q", i, draftIDs[i], want[i])
		}
	}
}

func TestSelectVoiceLiveConnectedApp(t *testing.T) {
	multiMail := []agentconnectedapps.ConnectedApp{
		{ConnectionID: "conn-gmail", AppKey: "gmail", DisplayName: "Gmail", Identity: "alex@gmail.example"},
		{ConnectionID: "conn-feishu", AppKey: "feishu_mail", DisplayName: "Feishu Mail", Identity: "alex@acme.example"},
		{ConnectionID: "conn-outlook", AppKey: "outlook", DisplayName: "Outlook", Identity: "alex@outlook.example"},
	}

	t.Run("resolves_app_key_hint_when_single_account_exists", func(t *testing.T) {
		got, output := selectVoiceLiveConnectedApp(multiMail, voiceLiveMailApps, "gmail")
		if output != "" || got.ConnectionID != "conn-gmail" {
			t.Fatalf("select(gmail) = (%+v, %q), want conn-gmail", got, output)
		}
		got, output = selectVoiceLiveConnectedApp(multiMail, []string{"gmail"}, "gmail")
		if output != "" || got.ConnectionID != "conn-gmail" {
			t.Fatalf("select(canvas gmail, account=gmail) = (%+v, %q), want conn-gmail", got, output)
		}
		got, output = selectVoiceLiveConnectedApp(multiMail, voiceLiveMailApps, "Feishu Mail")
		if output != "" || got.ConnectionID != "conn-feishu" {
			t.Fatalf("select(Feishu Mail) = (%+v, %q), want conn-feishu", got, output)
		}
	})

	t.Run("resolves_exact_identity_case_insensitively", func(t *testing.T) {
		got, output := selectVoiceLiveConnectedApp(multiMail, voiceLiveMailApps, "ALEX@GMAIL.EXAMPLE")
		if output != "" || got.ConnectionID != "conn-gmail" {
			t.Fatalf("select(identity) = (%+v, %q), want conn-gmail", got, output)
		}
	})

	t.Run("returns_choose_account_for_multiple_accounts_of_same_app_key", func(t *testing.T) {
		twoGmails := []agentconnectedapps.ConnectedApp{
			{ConnectionID: "conn-g1", AppKey: "gmail", DisplayName: "Gmail", Identity: "one@gmail.example"},
			{ConnectionID: "conn-g2", AppKey: "gmail", DisplayName: "Gmail", Identity: "two@gmail.example"},
			{ConnectionID: "conn-f1", AppKey: "feishu_mail", DisplayName: "Feishu Mail", Identity: "work@acme.example"},
		}
		_, output := selectVoiceLiveConnectedApp(twoGmails, voiceLiveMailApps, "gmail")
		var payload struct {
			Error    string   `json:"error"`
			Accounts []string `json:"accounts"`
			Detail   string   `json:"detail"`
		}
		if err := json.Unmarshal([]byte(output), &payload); err != nil {
			t.Fatalf("unmarshal %q: %v", output, err)
		}
		if payload.Error != "choose_account" || !slices.Equal(payload.Accounts, []string{"one@gmail.example", "two@gmail.example"}) || payload.Detail == "" {
			t.Fatalf("payload = %+v, want choose_account for the two Gmail accounts", payload)
		}
	})

	t.Run("reports_app_not_connected_when_named_app_key_is_not_connected", func(t *testing.T) {
		onlyGmail := multiMail[:1]
		_, output := selectVoiceLiveConnectedApp(onlyGmail, voiceLiveMailApps, "outlook")
		var payload struct {
			Error  string   `json:"error"`
			Apps   []string `json:"apps"`
			Detail string   `json:"detail"`
		}
		if err := json.Unmarshal([]byte(output), &payload); err != nil {
			t.Fatalf("unmarshal %q: %v", output, err)
		}
		if payload.Error != "app_not_connected" || !slices.Equal(payload.Apps, []string{"outlook"}) || payload.Detail == "" {
			t.Fatalf("payload = %+v, want app_not_connected for outlook", payload)
		}
	})

	t.Run("reports_choose_account_instead_of_app_not_connected_on_unmatched_account", func(t *testing.T) {
		onlyGmail := multiMail[:1]
		_, output := selectVoiceLiveConnectedApp(onlyGmail, []string{"gmail"}, "typo@gmail.example")
		var payload struct {
			Error    string   `json:"error"`
			Accounts []string `json:"accounts"`
			Detail   string   `json:"detail"`
		}
		if err := json.Unmarshal([]byte(output), &payload); err != nil {
			t.Fatalf("unmarshal %q: %v", output, err)
		}
		if payload.Error != "choose_account" || !slices.Equal(payload.Accounts, []string{"alex@gmail.example"}) || payload.Detail == "" {
			t.Fatalf("payload = %+v, want choose_account with connected Gmail address", payload)
		}
	})

	t.Run("resolves_display_name_for_non_mail_apps", func(t *testing.T) {
		slacks := []agentconnectedapps.ConnectedApp{
			{ConnectionID: "conn-slack", AppKey: "slack", DisplayName: "Acme Workspace", Identity: "alex@acme.example"},
		}
		got, output := selectVoiceLiveConnectedApp(slacks, []string{"slack"}, "acme workspace")
		if output != "" || got.ConnectionID != "conn-slack" {
			t.Fatalf("select(display name) = (%+v, %q), want conn-slack", got, output)
		}
	})

	t.Run("reports_app_not_connected_when_no_requested_app_is_connected", func(t *testing.T) {
		_, output := selectVoiceLiveConnectedApp(multiMail, []string{"google_calendar"}, "")
		var payload struct {
			Error  string   `json:"error"`
			Apps   []string `json:"apps"`
			Detail string   `json:"detail"`
		}
		if err := json.Unmarshal([]byte(output), &payload); err != nil {
			t.Fatalf("unmarshal %q: %v", output, err)
		}
		if payload.Error != "app_not_connected" || !slices.Equal(payload.Apps, []string{"google_calendar"}) || payload.Detail == "" {
			t.Fatalf("payload = %+v, want app_not_connected for google_calendar", payload)
		}
	})
}

func TestSelectVoiceLiveMailCanvasTarget(t *testing.T) {
	multiMail := []agentconnectedapps.ConnectedApp{
		{ConnectionID: "conn-outlook", AppKey: "outlook", Identity: "alex@outlook.example"},
		{ConnectionID: "conn-gmail", AppKey: "gmail", Identity: "alex@gmail.example"},
		{ConnectionID: "conn-feishu", AppKey: "feishu_mail", Identity: "alex@acme.example"},
	}

	target, output, err := selectVoiceLiveMailCanvasTarget(multiMail, "")
	if err != nil || target != "" {
		t.Fatalf("ambiguous target = (%q, %q, %v), want mail_app_required", target, output, err)
	}
	var payload struct {
		Error  string   `json:"error"`
		Apps   []string `json:"apps"`
		Detail string   `json:"detail"`
	}
	if err := json.Unmarshal([]byte(output), &payload); err != nil {
		t.Fatalf("unmarshal %q: %v", output, err)
	}
	if payload.Error != "mail_app_required" || !slices.Equal(payload.Apps, []string{"feishu_mail", "gmail", "outlook"}) || payload.Detail == "" {
		t.Fatalf("payload = %+v, want mail_app_required with sorted apps and detail", payload)
	}

	for raw, want := range map[string]string{
		"gmail":       "gmail",
		"Gmail":       "gmail",
		"Feishu Mail": "feishu_mail",
		"outlook":     "outlook",
	} {
		got, out, err := selectVoiceLiveMailCanvasTarget(nil, raw)
		if err != nil || out != "" || got != want {
			t.Fatalf("selectVoiceLiveMailCanvasTarget(%q) = (%q, %q, %v), want %q", raw, got, out, err, want)
		}
	}

	if _, _, err := selectVoiceLiveMailCanvasTarget(nil, "unknown_mail"); !errors.Is(err, voicelive.ErrInvalid) {
		t.Fatalf("invalid app err = %v, want ErrInvalid", err)
	}

	if got, out, err := selectVoiceLiveMailCanvasTarget(nil, ""); err != nil || out != "" || got != "gmail" {
		t.Fatalf("no connected mail apps = (%q, %q, %v), want gmail default", got, out, err)
	}

	if got, out, err := selectVoiceLiveMailCanvasTarget(multiMail[2:], ""); err != nil || out != "" || got != "feishu_mail" {
		t.Fatalf("single connected mail app = (%q, %q, %v), want feishu_mail", got, out, err)
	}
}

type voiceLiveGoogleTokenSource struct {
	owned map[string]bool
}

func (s *voiceLiveGoogleTokenSource) Configured() bool     { return true }
func (s *voiceLiveGoogleTokenSource) AuthConfigID() string { return googleauth.AuthConfigIDBYO }
func (s *voiceLiveGoogleTokenSource) OwnsUpstream(_ context.Context, upstreamID string) (bool, error) {
	return s.owned[upstreamID], nil
}
func (s *voiceLiveGoogleTokenSource) StartAuthTx(context.Context, pgx.Tx, googleauth.StartAuthInput) (googleauth.StartAuthResult, error) {
	return googleauth.StartAuthResult{}, nil
}
func (s *voiceLiveGoogleTokenSource) CompleteCallback(context.Context, string, string, string) (googleauth.CallbackResult, error) {
	return googleauth.CallbackResult{}, nil
}
func (s *voiceLiveGoogleTokenSource) AccessToken(context.Context, string) (string, error) {
	return "voice-live-google-token", nil
}
func (s *voiceLiveGoogleTokenSource) ForceRefresh(context.Context, string, string) (string, error) {
	return "", googleauth.ErrAuthFailed
}
func (s *voiceLiveGoogleTokenSource) InspectUpstream(context.Context, string) (googleauth.UpstreamState, error) {
	return googleauth.UpstreamStateActive, nil
}
func (s *voiceLiveGoogleTokenSource) Revoke(context.Context, string) error { return nil }

func TestVoiceLiveCalendarToolsUseNativeGoogleWithoutComposio(t *testing.T) {
	var seenQuery string
	var seenFreeBusyItems []any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer voice-live-google-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/calendars/primary/events":
			seenQuery = r.URL.Query().Get("q")
			_, _ = w.Write([]byte(`{"items":[{"id":"evt_live_1","summary":"Product Sync","status":"confirmed","location":"Room A","start":{"dateTime":"2026-10-19T10:00:00Z"},"end":{"dateTime":"2026-10-19T10:30:00Z"},"attendees":[{"email":"bob@example.test","displayName":"Bob"}]}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/freeBusy":
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			seenFreeBusyItems, _ = payload["items"].([]any)
			_, _ = w.Write([]byte(`{"calendars":{"primary":{"busy":[{"start":"2026-10-19T10:00:00Z","end":"2026-10-19T11:00:00Z"}]}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	const upstreamID = "google_upstream_live_1"
	tokens := &voiceLiveGoogleTokenSource{owned: map[string]bool{upstreamID: true}}
	calClient := googlecalendar.New(googlecalendar.Config{
		Tokens:     tokens,
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
	})
	sources := externalsource.New(nil, nil)
	sources.ConfigureGoogle(tokens, calClient, "https://linger.example")

	// Composio is explicitly unconfigured (no API key).
	unconfiguredComposio, err := composio.New(composio.Config{BaseURL: "http://127.0.0.1:1", EnvironmentKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if unconfiguredComposio.Configured() {
		t.Fatal("expected unconfigured Composio client")
	}

	version := voicelive.ConnectorVersions["google_calendar"]
	if version != externalsource.GoogleCalendarToolVersion {
		t.Fatalf("voicelive google_calendar version = %q, want %q", version, externalsource.GoogleCalendarToolVersion)
	}

	provider := agentconnectedapps.WithNativeToolkits(unconfiguredComposio, sources.FeishuMailTools(), sources.GoogleCalendarTools())
	call := func(slug string, arguments map[string]any) (map[string]any, string, error) {
		status, err := provider.GetConnectionStatusForToolkit(t.Context(), upstreamID, "googlecalendar")
		if err != nil || status != composio.ConnectionActive {
			t.Fatalf("GetConnectionStatusForToolkit(%s) = (%q, %v)", slug, status, err)
		}
		toolDef, err := provider.GetTool(t.Context(), slug, version)
		if err != nil || toolDef.Version != version || toolDef.Slug != slug {
			t.Fatalf("GetTool(%s, %s) = (%+v, %v)", slug, version, toolDef, err)
		}
		exec, err := provider.ExecuteTool(t.Context(), upstreamID, "", slug, version, arguments)
		if err != nil || !exec.Successful {
			t.Fatalf("ExecuteTool(%s) = (%+v, %v)", slug, exec, err)
		}
		data, _ := exec.Data.(map[string]any)
		return data, "", nil
	}

	// 1. list_calendar end-to-end with query.
	listOutput, err := runVoiceLiveCalendarTool(voicelive.ToolListCalendar, voicelive.AppArguments{
		From:  "2026-10-19T09:00:00Z",
		To:    "2026-10-19T12:00:00Z",
		Query: "Product",
	}, call)
	if err != nil {
		t.Fatalf("list_calendar error: %v", err)
	}
	if seenQuery != "Product" {
		t.Fatalf("list_calendar HTTP query q = %q, want %q", seenQuery, "Product")
	}
	var listPayload struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal([]byte(listOutput), &listPayload); err != nil {
		t.Fatalf("unmarshal list_calendar output %q: %v", listOutput, err)
	}
	if len(listPayload.Events) != 1 || listPayload.Events[0]["event_id"] != "evt_live_1" ||
		listPayload.Events[0]["title"] != "Product Sync" || listPayload.Events[0]["attendees"] != "Bob" {
		t.Fatalf("unexpected list_calendar payload: %+v", listPayload)
	}

	// 2. find_free_time end-to-end with []map[string]string{{"id": "primary"}}.
	freeOutput, err := runVoiceLiveCalendarTool(voicelive.ToolFindFreeTime, voicelive.AppArguments{
		From:    "2026-10-19T09:00:00Z",
		To:      "2026-10-19T12:00:00Z",
		Minutes: 30,
	}, call)
	if err != nil {
		t.Fatalf("find_free_time error: %v", err)
	}
	if len(seenFreeBusyItems) != 1 || seenFreeBusyItems[0].(map[string]any)["id"] != "primary" {
		t.Fatalf("freeBusy items = %+v, want [{id: primary}]", seenFreeBusyItems)
	}
	var freePayload struct {
		Free []map[string]string `json:"free"`
	}
	if err := json.Unmarshal([]byte(freeOutput), &freePayload); err != nil {
		t.Fatalf("unmarshal find_free_time output %q: %v", freeOutput, err)
	}
	if len(freePayload.Free) != 2 {
		t.Fatalf("free slots = %+v, want 2 slots (09:00-10:00 and 11:00-12:00)", freePayload.Free)
	}
}
