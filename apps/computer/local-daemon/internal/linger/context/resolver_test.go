package lingercontext

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/clicredential"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/registration"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/protocol"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
)

func TestAuthorizedClaudeSkillsUseOnlyPublishedSkillRoots(t *testing.T) {
	names := authorizedClaudeSkillNames([]Mapping{
		{Kind: "skills", TargetPath: ".agents/skills", Access: "read_only", Files: []FileInput{{RelativePath: "approved/SKILL.md"}, {RelativePath: "approved/helper.sh"}, {RelativePath: "approved/nested/SKILL.md"}}},
		{Kind: "documents", TargetPath: ".agents/skills", Access: "read_only", Files: []FileInput{{RelativePath: "document/SKILL.md"}}},
		{Kind: "skills", TargetPath: "playground", Access: "read_only", Files: []FileInput{{RelativePath: "other/SKILL.md"}}},
		{Kind: "skills", TargetPath: ".agents/skills", Access: "read_write", Files: []FileInput{{RelativePath: "local/SKILL.md"}}},
	})
	if !reflect.DeepEqual(names, []string{"approved"}) {
		t.Fatalf("unexpected authorized skills: %v", names)
	}
}

// testContextViews resolves every Context to one workspace and authorizes no
// Claude Skills.
type testContextViews struct{ root string }

func (v testContextViews) ValidatedView(context.Context, string, json.RawMessage) (ViewRecord, error) {
	return ViewRecord{WorkspacePath: v.root}, nil
}

func TestExecutionResolverUsesOnlyLocalPathsAndEnvironment(t *testing.T) {
	resolver := ExecutionResolver{
		Providers: map[string]ProviderInstallation{
			"codex": {
				Type: "codex", ExecutablePath: "/local/bin/codex", Environment: map[string]string{"PATH": "/local/bin"},
				ContextWindows: map[string]int{"gpt-5": 272000, "local-small": 64896},
				DefaultModel:   "gpt-5",
			},
		},
		WorkspaceGrants: map[string]WorkspaceGrant{
			"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"},
		},
		Views: testContextViews{root: "/local/workspace"},
		Registrations: map[string]RegistrationBinding{
			"registration-codex": {RegistrationID: "registration-codex", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "codex", Status: registration.StatusOnline},
		},
	}
	request := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"codex","model":"gpt-5","reasoning_effort":"xhigh"},
		"session_options":{"thread_name":"Reviewer","base_instructions":"Base","developer_instructions":"Developer"},
		"session":{"thread_id":"thread-1"},
		"input":{"type":"text","text":"Review this"},
		"run_context":{"execution_run_ref":"run-123"},
		"run_resources":{"mcp_servers":[{"name":"teamhub","relay_url":"https://relay.test/mcp","relay_token":"secret","tool_names":[],"expires_at":"2026-09-02T10:00:00Z"}]},
		"executable_path":"/remote/evil",
		"working_directory":"/remote/evil",
		"environment":{"TOKEN":"secret"}
	}`)
	spec, err := resolver.Resolve(context.Background(), protocol.Command{
		TenantID: "tenant-acme", RegistrationID: "registration-codex", AssignmentRevision: 2,
		WorkspaceGrantID: "grant-local", RuntimeType: "codex", HostAccess: "trusted", OperationID: "operation-456",
		ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}, request)
	if err != nil {
		t.Fatal(err)
	}
	if spec.ExecutablePath != "/local/bin/codex" || spec.WorkingDirectory != "/local/workspace" || spec.Environment["TOKEN"] != "" {
		t.Fatalf("resolver accepted remote execution authority: %+v", spec)
	}
	if spec.Prompt != "Review this" || spec.ResumeSessionID != "thread-1" || spec.ThinkingLevel != "xhigh" ||
		spec.ContextWindow != 272000 || spec.DefaultModel != "gpt-5" || spec.ExecutionRunRef != "run-123" ||
		spec.SystemPrompt != "Base\n\nDeveloper\n\n"+trustedHostServiceInstructions+"\n\n"+boundServiceInstructions(nil) ||
		string(spec.MCPRelays) == "" {
		t.Fatalf("semantic request was not preserved: %+v", spec)
	}
}

func TestExecutionResolverAddsCodexLocalDefaults(t *testing.T) {
	resolver := ExecutionResolver{
		Providers:       map[string]ProviderInstallation{"codex": {Type: "codex", ExecutablePath: "/local/bin/codex"}, "claude": {Type: "claude", ExecutablePath: "/local/bin/claude"}},
		WorkspaceGrants: map[string]WorkspaceGrant{"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"}},
		Views:           testContextViews{root: "/local/workspace"},
		Registrations: map[string]RegistrationBinding{
			"registration-codex":  {RegistrationID: "registration-codex", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "codex", Status: registration.StatusOnline},
			"registration-claude": {RegistrationID: "registration-claude", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "claude", Status: registration.StatusOnline},
		},
	}
	codex, err := resolver.Resolve(context.Background(), protocol.Command{
		TenantID: "tenant-acme", RegistrationID: "registration-codex", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "codex", ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}, json.RawMessage(`{"kind":"run.start","runtime":{"type":"codex","model":"gpt-5"},"session":{"threadId":"thread-1"},"input":{"type":"text","text":"Go"}}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--config", `model_reasoning_summary="auto"`, "--config", "hide_agent_reasoning=false"}
	if !reflect.DeepEqual(codex.ExtraArgs, want) {
		t.Fatalf("codex ExtraArgs = %v, want %v", codex.ExtraArgs, want)
	}

	claude, err := resolver.Resolve(context.Background(), protocol.Command{
		TenantID: "tenant-acme", RegistrationID: "registration-claude", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "claude",
		ExecutionContextKey: "context-1", ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}, json.RawMessage(`{"kind":"run.start","runtime":{"type":"claude","model":"claude-sonnet-5"},"session":{},"input":{"type":"text","text":"Go"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(claude.ExtraArgs) != 0 {
		t.Fatalf("Codex-only defaults leaked into %s: %v", claude.Provider, claude.ExtraArgs)
	}
}

func TestExecutionResolverRejectsAssignmentAndScopeMismatch(t *testing.T) {
	resolver := ExecutionResolver{}
	if _, err := resolver.Resolve(context.Background(), protocol.Command{}, json.RawMessage(`{}`)); err == nil {
		t.Fatal("Operation without Assignment was accepted")
	}
}

func TestExecutionResolverRequiresExplicitCodexFirstRunMarker(t *testing.T) {
	resolver := ExecutionResolver{
		Providers:       map[string]ProviderInstallation{"codex": {Type: "codex", ExecutablePath: "/local/bin/codex"}},
		WorkspaceGrants: map[string]WorkspaceGrant{"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"}},
		Views:           testContextViews{root: "/local/workspace"},
		Registrations:   map[string]RegistrationBinding{"registration-codex": {RegistrationID: "registration-codex", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "codex", Status: registration.StatusOnline}},
	}
	command := protocol.Command{TenantID: "tenant-acme", RegistrationID: "registration-codex", AssignmentRevision: 1, WorkspaceGrantID: "grant-local", RuntimeType: "codex",
		ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`)}
	for _, session := range []string{`{}`, `{"threadId":null}`, `{"threadId":""}`, `{"threadId":"retained"}`} {
		request := json.RawMessage(`{"kind":"run.start","runtime":{"type":"codex"},"session":` + session + `,"input":{"text":"Run"}}`)
		spec, err := resolver.Resolve(context.Background(), command, request)
		accepted := session == `{"threadId":""}` || session == `{"threadId":"retained"}`
		if (err == nil) != accepted {
			t.Fatalf("Session %s admission=%v", session, err)
		}
		if session == `{"threadId":"retained"}` && spec.ResumeSessionID != "retained" {
			t.Fatal("retained Session became a create")
		}
	}
}

func TestExecutionResolverRejectsInactiveRegistration(t *testing.T) {
	for _, status := range []registration.Status{
		registration.StatusOffline, registration.StatusUnavailable,
	} {
		resolver := ExecutionResolver{
			Providers: map[string]ProviderInstallation{
				"codex": {Type: "codex", ExecutablePath: "/local/bin/codex"},
			},
			WorkspaceGrants: map[string]WorkspaceGrant{
				"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"},
			},
			Views: testContextViews{root: "/local/workspace"},
			Registrations: map[string]RegistrationBinding{
				"registration-codex": {
					RegistrationID: "registration-codex", TenantID: "tenant-acme",
					OwnerActorID: "actor-alice", ProviderType: "codex", Status: status,
				},
			},
		}
		_, err := resolver.Resolve(context.Background(), protocol.Command{
			TenantID: "tenant-acme", RegistrationID: "registration-codex", AssignmentRevision: 2,
			WorkspaceGrantID: "grant-local", RuntimeType: "codex",
		}, json.RawMessage(`{"kind":"run.start","runtime":{"type":"codex"},"input":{"text":"Run"}}`))
		if err == nil {
			t.Fatalf("inactive Registration status %q was accepted", status)
		}
	}
}

func TestExecutionResolverRejectsUnknownReasoningEffort(t *testing.T) {
	resolver := ExecutionResolver{
		Providers: map[string]ProviderInstallation{
			"codex": {Type: "codex", ExecutablePath: "/local/bin/codex"},
		},
		WorkspaceGrants: map[string]WorkspaceGrant{
			"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"},
		},
		Views: testContextViews{root: "/local/workspace"},
		Registrations: map[string]RegistrationBinding{
			"registration-codex": {RegistrationID: "registration-codex", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "codex", Status: registration.StatusOnline},
		},
	}
	_, err := resolver.Resolve(context.Background(), protocol.Command{
		TenantID: "tenant-acme", RegistrationID: "registration-codex", AssignmentRevision: 2,
		WorkspaceGrantID: "grant-local", RuntimeType: "codex", ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}, json.RawMessage(`{"kind":"run.start","runtime":{"type":"codex","reasoning_effort":"future"},"input":{"text":"Run"}}`))
	if err == nil {
		t.Fatal("unknown Runtime reasoning effort was accepted")
	}
}

func TestExecutionResolverUsesSessionMarkerState(t *testing.T) {
	for _, runtimeType := range []string{"claude", "pi"} {
		t.Run(runtimeType, func(t *testing.T) {
			resolver := ExecutionResolver{
				Providers: map[string]ProviderInstallation{
					runtimeType: {Type: runtimeType, ExecutablePath: "/local/bin/" + runtimeType},
				},
				WorkspaceGrants: map[string]WorkspaceGrant{
					"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"},
				},
				Views: testContextViews{root: "/local/workspace"},
				Registrations: map[string]RegistrationBinding{
					"registration-claude": {RegistrationID: "registration-claude", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: runtimeType, Status: registration.StatusOnline},
				},
			}
			command := protocol.Command{
				TenantID: "tenant-acme", RegistrationID: "registration-claude", AssignmentRevision: 2,
				WorkspaceGrantID: "grant-local", RuntimeType: runtimeType,
				ExecutionContextKey: "context-1", ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
			}
			request := func(materialized, resumeAfterYield bool) json.RawMessage {
				return json.RawMessage(fmt.Sprintf(`{
			"kind":"run.start","runtime":{"type":%q},
			"session_options":{"thread_name":"Claude"},
			"session":{"provider":%q,"sessionId":"123e4567-e89b-12d3-a456-426614174000","lingerMaterialized":%t},
			"run_context":{"resume_after_yield":%t},
			"input":{"type":"text","text":"Run"},"run_resources":{"mcp_servers":[]}
		}`, runtimeType, runtimeType, materialized, resumeAfterYield))
			}
			first, err := resolver.Resolve(context.Background(), command, request(false, false))
			if err != nil || first.CreateProviderSessionID == "" || first.ResumeSessionID != "" {
				t.Fatalf("unmaterialized Runtime spec=%+v err=%v", first, err)
			}
			resumed, err := resolver.Resolve(context.Background(), command, request(true, false))
			if err != nil || resumed.CreateProviderSessionID != "" || resumed.ResumeSessionID != "123e4567-e89b-12d3-a456-426614174000" {
				t.Fatalf("materialized Runtime spec=%+v err=%v", resumed, err)
			}

			yielded, err := resolver.Resolve(t.Context(), command, request(false, true))
			if err != nil || !yielded.ResumeAfterYield || yielded.CreateProviderSessionID != "" || yielded.ResumeSessionID != resumed.ResumeSessionID {
				t.Fatalf("yielded first turn must resume its assigned identity: %+v, %v", yielded, err)
			}
			_, err = resolver.Resolve(t.Context(), command, json.RawMessage(fmt.Sprintf(`{"kind":"run.start","runtime":{"type":%q},"run_context":{"resume_after_yield":true}}`, runtimeType)))
			if err == nil {
				t.Fatal("scheduler continuation accepted an empty session")
			}
		})
	}
}

func TestExecutionResolverAppendsToolGuide(t *testing.T) {
	resolver := ExecutionResolver{
		Providers:       map[string]ProviderInstallation{"codex": {Type: "codex", ExecutablePath: "/local/bin/codex"}},
		WorkspaceGrants: map[string]WorkspaceGrant{"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"}},
		Views:           testContextViews{root: "/local/workspace"},
		Registrations: map[string]RegistrationBinding{
			"registration-codex": {RegistrationID: "registration-codex", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "codex", Status: registration.StatusOnline},
		},
		ToolGuide: "Guide",
	}
	spec, err := resolver.Resolve(context.Background(), protocol.Command{
		TenantID: "tenant-acme", RegistrationID: "registration-codex", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "codex", ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}, json.RawMessage(`{"kind":"run.start","runtime":{"type":"codex","model":"gpt-5"},"session_options":{"base_instructions":"Base","developer_instructions":"Developer"},"session":{"threadId":"thread-1"},"input":{"type":"text","text":"Go"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if spec.DeveloperInstructions == nil || *spec.DeveloperInstructions != "Developer\n\nGuide" || spec.SystemPrompt != "Base\n\nDeveloper\n\nGuide" {
		t.Fatalf("tool guide missing: %+v", spec)
	}
}

// Claude defers its web tools behind ToolSearch, so every Claude Operation
// names them; Codex has its own web_search and gets nothing.
func TestExecutionResolverNamesClaudeWebTools(t *testing.T) {
	for _, runtimeType := range []string{"claude", "codex"} {
		t.Run(runtimeType, func(t *testing.T) {
			resolver := ExecutionResolver{
				Providers:       map[string]ProviderInstallation{runtimeType: {Type: runtimeType, ExecutablePath: "/local/bin/" + runtimeType}},
				WorkspaceGrants: map[string]WorkspaceGrant{"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"}},
				Views:           testContextViews{root: "/local/workspace"},
				Registrations: map[string]RegistrationBinding{
					"registration-local": {RegistrationID: "registration-local", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: runtimeType, Status: registration.StatusOnline},
				},
			}
			spec, err := resolver.Resolve(context.Background(), protocol.Command{
				TenantID: "tenant-acme", RegistrationID: "registration-local", AssignmentRevision: 1,
				WorkspaceGrantID: "grant-local", RuntimeType: runtimeType, ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
			}, json.RawMessage(`{"kind":"run.start","runtime":{"type":"`+runtimeType+`","model":"m"},"session_options":{"base_instructions":"Base","developer_instructions":"Developer"},"session":{"threadId":"thread-1"},"input":{"type":"text","text":"Go"}}`))
			if err != nil {
				t.Fatal(err)
			}
			if runtimeType == "claude" {
				if spec.SystemPrompt != "Base\n\nDeveloper\n\n"+claudeWebToolGuide {
					t.Fatalf("Claude web tools not named: %+v", spec)
				}
			} else if strings.Contains(spec.SystemPrompt, "select:WebSearch,WebFetch") || spec.DeveloperInstructions == nil || *spec.DeveloperInstructions != "Developer" {
				t.Fatalf("Codex got the Claude web tool guide: %+v", spec)
			}
		})
	}
}

func TestWebToolGuideFollowsTheModelLink(t *testing.T) {
	cases := []struct {
		runtimeType           string
		apiLink, gateway, cli bool
		want, notWant         string
	}{
		{"claude", false, false, true, "select:WebSearch,WebFetch", ""},
		{"claude", false, false, true, "Use them first. If that fails, `teamhub web search <query>`", ""},
		{"claude", false, false, true, "explicitly asks to search in a browser or their local browser, use the browser in computer.ui_exec", ""},
		{"codex", false, false, true, "use your built-in web search first. If that fails, `teamhub web search", "select:WebSearch"},
		{"codex", false, false, true, "explicitly asks to search in a browser or their local browser, use the browser in computer.ui_exec", "select:WebSearch"},
		{"claude", true, false, true, "instead of your built-in web search and fetch tools", "select:WebSearch"},
		{"codex", true, false, true, "Web tools: search the web with `teamhub web search <query>`", "first"},
		{"codex", true, false, true, "explicitly asks to search in a browser or their local browser, use the browser in computer.ui_exec", "first"},
		{"claude", true, true, true, "Web tools: search the web with `teamhub web search <query>`", "built-in"},
		{"codex", true, true, true, "`teamhub web list`", "built-in"},
		{"pi", false, false, true, "`teamhub web open <url>`", "built-in"},
		{"pi", true, false, true, "`teamhub web open <url>`", "built-in"},
		{"claude", false, false, false, "select:WebSearch,WebFetch", "teamhub"},
		{"claude", true, false, false, "select:WebSearch,WebFetch", "teamhub"},
	}
	for _, c := range cases {
		guide := webToolGuide(c.runtimeType, c.apiLink, c.gateway, c.cli)
		if !strings.Contains(guide, c.want) || (c.notWant != "" && strings.Contains(guide, c.notWant)) {
			t.Fatalf("webToolGuide(%s, api=%v, gateway=%v, cli=%v) = %q", c.runtimeType, c.apiLink, c.gateway, c.cli, guide)
		}
	}
	if webToolGuide("codex", true, true, false) != "" || webToolGuide("pi", false, false, false) != "" {
		t.Fatal("a guide named teamhub without the TeamHub CLI")
	}
}

func TestExecutionResolverTurnsOffNativeWebToolsOnTheGateway(t *testing.T) {
	resolver := ExecutionResolver{
		Providers:       map[string]ProviderInstallation{"claude": {Type: "claude", ExecutablePath: "/local/bin/claude", ModelGateway: true, APILink: true}},
		WorkspaceGrants: map[string]WorkspaceGrant{"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"}},
		Views:           testContextViews{root: "/local/workspace"},
		Registrations: map[string]RegistrationBinding{
			"registration-local": {RegistrationID: "registration-local", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "claude", Status: registration.StatusOnline},
		},
	}
	spec, err := resolver.Resolve(context.Background(), protocol.Command{
		TenantID: "tenant-acme", RegistrationID: "registration-local", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "claude", ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}, json.RawMessage(`{"kind":"run.start","runtime":{"type":"claude","model":"m"},"session_options":{"base_instructions":"Base","developer_instructions":"Developer"},"session":{"threadId":"thread-1"},"input":{"type":"text","text":"Go"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !spec.WithoutNativeWebTools || strings.Contains(spec.SystemPrompt, "WebSearch") {
		t.Fatalf("gateway Claude keeps its web tools: %+v", spec)
	}
}

func TestBoundServiceGuidanceUsesLocalCommandOnly(t *testing.T) {
	command := []string{"/opt/node", "/private install/cli.js", "--config", "/private/current.json"}
	text := boundServiceInstructions(command)
	if !strings.Contains(text, `/private/current.json`) || !strings.Contains(text, "Do not invoke the bare global") {
		t.Fatal("missing bound service command")
	}
	if !strings.Contains(boundServiceInstructions(nil), "unavailable") {
		t.Fatal("unbound service availability was invented")
	}
}

// The Context Skill identity comes from the View's own file digests.
func TestContextSkillDigest(t *testing.T) {
	skills := func(files ...FileInput) Mapping {
		return Mapping{Kind: "skills", TargetPath: ".agents/skills", Access: "read_only", Files: files}
	}
	a := FileInput{RelativePath: "a/SKILL.md", SHA256: "1"}
	b := FileInput{RelativePath: "b/run.sh", SHA256: "2", Executable: true}
	base := contextSkillDigest([]Mapping{skills(a, b)})
	if contextSkillDigest([]Mapping{skills(b, a), {Kind: "documents", TargetPath: "documents", Files: []FileInput{a}}}) != base {
		t.Fatal("order or another mapping changed the digest")
	}
	edited := a
	edited.SHA256 = "3"
	notExecutable := b
	notExecutable.Executable = false
	for _, changed := range [][]FileInput{{edited, b}, {a, notExecutable}, {a}} {
		if contextSkillDigest([]Mapping{skills(changed...)}) == base {
			t.Fatalf("%+v kept the digest", changed)
		}
	}
}

func TestExecutionResolverPlacesStaticGuidesBeforeMarkerAndBaseAfter(t *testing.T) {
	resolver := ExecutionResolver{
		Providers: map[string]ProviderInstallation{
			"pi": {Type: "pi", ExecutablePath: "/local/bin/pi", ModelGateway: true, APILink: true},
		},
		WorkspaceGrants: map[string]WorkspaceGrant{
			"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"},
		},
		Views: testContextViews{root: "/local/workspace"},
		Registrations: map[string]RegistrationBinding{
			"registration-pi": {RegistrationID: "registration-pi", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "pi", Status: registration.StatusOnline},
		},
		ToolGuide: "StaticToolGuide",
	}
	cmd := protocol.Command{
		TenantID: "tenant-acme", RegistrationID: "registration-pi", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "pi", HostAccess: "trusted",
		ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}
	reqA := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"pi","model":"localmodels/model-a"},
		"session_options":{"thread_name":"Agent A","base_instructions":"Agent A Prompt","developer_instructions":"StaticCore\n\n` + StaticPrefixEndMarker + `\n\nDynamicA\n\n<user-memory version=\"1\">MemA</user-memory>"},
		"session":{},
		"input":{"type":"text","text":"Hi"}
	}`)
	reqB := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"pi","model":"localmodels/model-a"},
		"session_options":{"thread_name":"Agent B","base_instructions":"Agent B Prompt","developer_instructions":"StaticCore\n\n` + StaticPrefixEndMarker + `\n\nDynamicB\n\n<user-memory version=\"2\">MemB</user-memory>"},
		"session":{},
		"input":{"type":"text","text":"Hi"}
	}`)
	specA, err := resolver.Resolve(context.Background(), cmd, reqA)
	if err != nil {
		t.Fatal(err)
	}
	specB, err := resolver.Resolve(context.Background(), cmd, reqB)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(specA.SystemPrompt, StaticPrefixEndMarker) || strings.Contains(specB.SystemPrompt, StaticPrefixEndMarker) {
		t.Fatalf("internal static prefix marker leaked into SystemPrompt: A=%q B=%q", specA.SystemPrompt, specB.SystemPrompt)
	}
	if specA.DeveloperInstructions == nil || strings.Contains(*specA.DeveloperInstructions, StaticPrefixEndMarker) {
		t.Fatalf("internal static prefix marker leaked into DeveloperInstructions: %v", specA.DeveloperInstructions)
	}

	expectedStaticPrefix := strings.Join([]string{
		"StaticCore",
		trustedHostServiceInstructions,
		"StaticToolGuide",
	}, "\n\n")
	if !strings.HasPrefix(specA.SystemPrompt, expectedStaticPrefix+"\n\n") || !strings.HasPrefix(specB.SystemPrompt, expectedStaticPrefix+"\n\n") {
		t.Fatalf("static prefix mismatch across agents:\nwant prefix=%q\nA=%q\nB=%q", expectedStaticPrefix, specA.SystemPrompt, specB.SystemPrompt)
	}
	wantSystemA := expectedStaticPrefix + "\n\n" + boundServiceInstructions(nil) + "\n\nAgent A Prompt\n\nDynamicA\n\n<user-memory version=\"1\">MemA</user-memory>"
	if specA.SystemPrompt != wantSystemA {
		t.Fatalf("specA.SystemPrompt = %q, want %q", specA.SystemPrompt, wantSystemA)
	}
	wantSystemB := expectedStaticPrefix + "\n\n" + boundServiceInstructions(nil) + "\n\nAgent B Prompt\n\nDynamicB\n\n<user-memory version=\"2\">MemB</user-memory>"
	if specB.SystemPrompt != wantSystemB {
		t.Fatalf("specB.SystemPrompt = %q, want %q", specB.SystemPrompt, wantSystemB)
	}
	wantDevA := expectedStaticPrefix + "\n\n" + boundServiceInstructions(nil) + "\n\nDynamicA\n\n<user-memory version=\"1\">MemA</user-memory>"
	if *specA.DeveloperInstructions != wantDevA {
		t.Fatalf("specA.DeveloperInstructions = %q, want %q", *specA.DeveloperInstructions, wantDevA)
	}
	if specA.StaticPrefixBytes != len(expectedStaticPrefix) || strings.Contains(specA.SystemPrompt[:specA.StaticPrefixBytes], boundServiceInstructions(nil)) {
		t.Fatalf("boundServiceInstructions leaked into static prefix: bytes=%d prefix=%q", specA.StaticPrefixBytes, specA.SystemPrompt[:specA.StaticPrefixBytes])
	}
	if specA.BaseInstructions == nil || *specA.BaseInstructions != "Agent A Prompt" {
		t.Fatalf("BaseInstructions altered: %v", specA.BaseInstructions)
	}

	// Even when the Daemon adds zero static guides, the internal slot marker is stripped.
	untrustedResolver := ExecutionResolver{
		Providers:       resolver.Providers,
		WorkspaceGrants: resolver.WorkspaceGrants,
		Views:           resolver.Views,
		Registrations:   resolver.Registrations,
	}
	untrustedCmd := cmd
	untrustedCmd.HostAccess = ""
	specNoGuides, err := untrustedResolver.Resolve(context.Background(), untrustedCmd, reqA)
	if err != nil {
		t.Fatal(err)
	}
	wantNoGuidesSystem := "StaticCore\n\nAgent A Prompt\n\nDynamicA\n\n<user-memory version=\"1\">MemA</user-memory>"
	if specNoGuides.SystemPrompt != wantNoGuidesSystem {
		t.Fatalf("specNoGuides.SystemPrompt = %q, want %q", specNoGuides.SystemPrompt, wantNoGuidesSystem)
	}
	wantNoGuidesDev := "StaticCore\n\nDynamicA\n\n<user-memory version=\"1\">MemA</user-memory>"
	if specNoGuides.DeveloperInstructions == nil || *specNoGuides.DeveloperInstructions != wantNoGuidesDev {
		t.Fatalf("specNoGuides.DeveloperInstructions = %v, want %q", specNoGuides.DeveloperInstructions, wantNoGuidesDev)
	}
}

func TestExecutionResolverPlacesStaticGuidesInCodexBaseInstructionsAndStripsMarker(t *testing.T) {
	resolver := ExecutionResolver{
		Providers: map[string]ProviderInstallation{
			"codex": {Type: "codex", ExecutablePath: "/local/bin/codex", ModelGateway: true, APILink: true},
		},
		WorkspaceGrants: map[string]WorkspaceGrant{
			"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"},
		},
		Views: testContextViews{root: "/local/workspace"},
		Registrations: map[string]RegistrationBinding{
			"registration-codex": {RegistrationID: "registration-codex", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "codex", Status: registration.StatusOnline},
		},
		ToolGuide: "StaticToolGuide",
	}
	cmd := protocol.Command{
		TenantID: "tenant-acme", RegistrationID: "registration-codex", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "codex", HostAccess: "trusted",
		ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}
	reqA := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"codex","model":"localmodels/model-a"},
		"session_options":{"thread_name":"Agent A","base_instructions":"Responsibility\n\nStaticCore\n\n` + StaticPrefixEndMarker + `\n\nAgent A Prompt\n\nDynamicA"},
		"session":{"threadId":""},
		"input":{"type":"text","text":"Hi"}
	}`)
	reqB := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"codex","model":"localmodels/model-a"},
		"session_options":{"thread_name":"Agent B","base_instructions":"Responsibility\n\nStaticCore\n\n` + StaticPrefixEndMarker + `\n\nAgent B Prompt\n\nDynamicB"},
		"session":{"threadId":""},
		"input":{"type":"text","text":"Hi"}
	}`)
	specA, err := resolver.Resolve(context.Background(), cmd, reqA)
	if err != nil {
		t.Fatal(err)
	}
	specB, err := resolver.Resolve(context.Background(), cmd, reqB)
	if err != nil {
		t.Fatal(err)
	}

	for _, spec := range []struct {
		name      string
		base      *string
		developer *string
		system    string
	}{
		{"A", specA.BaseInstructions, specA.DeveloperInstructions, specA.SystemPrompt},
		{"B", specB.BaseInstructions, specB.DeveloperInstructions, specB.SystemPrompt},
	} {
		if spec.base == nil || strings.Contains(*spec.base, StaticPrefixEndMarker) {
			t.Fatalf("Codex %s BaseInstructions missing or leaked marker: %v", spec.name, spec.base)
		}
		if spec.developer != nil {
			t.Fatalf("Codex %s DeveloperInstructions should remain nil when guides fit into BaseInstructions: %q", spec.name, *spec.developer)
		}
		if strings.Contains(spec.system, StaticPrefixEndMarker) {
			t.Fatalf("Codex %s SystemPrompt leaked marker: %q", spec.name, spec.system)
		}
	}

	expectedStaticPrefix := strings.Join([]string{
		"Responsibility\n\nStaticCore",
		trustedHostServiceInstructions,
		"StaticToolGuide",
	}, "\n\n")
	if !strings.HasPrefix(*specA.BaseInstructions, expectedStaticPrefix+"\n\n") || !strings.HasPrefix(*specB.BaseInstructions, expectedStaticPrefix+"\n\n") {
		t.Fatalf("Codex static prefix mismatch across agents:\nwant prefix=%q\nA=%q\nB=%q", expectedStaticPrefix, *specA.BaseInstructions, *specB.BaseInstructions)
	}
	wantBaseA := expectedStaticPrefix + "\n\n" + boundServiceInstructions(nil) + "\n\nAgent A Prompt\n\nDynamicA"
	if *specA.BaseInstructions != wantBaseA {
		t.Fatalf("specA.BaseInstructions = %q, want %q", *specA.BaseInstructions, wantBaseA)
	}
	wantBaseB := expectedStaticPrefix + "\n\n" + boundServiceInstructions(nil) + "\n\nAgent B Prompt\n\nDynamicB"
	if *specB.BaseInstructions != wantBaseB {
		t.Fatalf("specB.BaseInstructions = %q, want %q", *specB.BaseInstructions, wantBaseB)
	}

	untrustedResolver := ExecutionResolver{
		Providers:       resolver.Providers,
		WorkspaceGrants: resolver.WorkspaceGrants,
		Views:           resolver.Views,
		Registrations:   resolver.Registrations,
	}
	untrustedCmd := cmd
	untrustedCmd.HostAccess = ""
	specNoGuides, err := untrustedResolver.Resolve(context.Background(), untrustedCmd, reqA)
	if err != nil {
		t.Fatal(err)
	}
	wantNoGuidesBase := "Responsibility\n\nStaticCore\n\nAgent A Prompt\n\nDynamicA"
	if specNoGuides.BaseInstructions == nil || *specNoGuides.BaseInstructions != wantNoGuidesBase {
		t.Fatalf("specNoGuides.BaseInstructions = %v, want %q", specNoGuides.BaseInstructions, wantNoGuidesBase)
	}
	if specNoGuides.DeveloperInstructions != nil {
		t.Fatalf("specNoGuides.DeveloperInstructions = %q, want nil", *specNoGuides.DeveloperInstructions)
	}
}

func TestShellToolGuideAndWindowsStaticPrefixPlacement(t *testing.T) {
	if got := shellToolGuide("pi", "windows", true, true); got != piWindowsDualShellGuide {
		t.Fatalf("shellToolGuide(pi, windows, true, true) = %q", got)
	}
	if got := shellToolGuide("pi", "windows", true, false); got != piWindowsPowerShellGuide {
		t.Fatalf("shellToolGuide(pi, windows, true, false) = %q", got)
	}
	if got := shellToolGuide("codex", "windows", true, false); got != codexWindowsPowerShellGuide {
		t.Fatalf("shellToolGuide(codex, windows, true, false) = %q", got)
	}
	for _, want := range []string{"`bash`", "`powershell`", "MSYS_NO_PATHCONV=1", "<<'EOF'", "$6.4M", "@'", "Get-CimInstance"} {
		if !strings.Contains(piWindowsDualShellGuide, want) {
			t.Errorf("piWindowsDualShellGuide missing %q", want)
		}
	}
	for _, want := range []string{
		"runs PowerShell, not bash",
		"$6.4M",
		"$OutputEncoding",
		"teamhub message send --file <path>",
		"--message-file <path>",
		"--questions-file <path>",
		"--arguments-file <path>",
		"-Encoding utf8",
		"--message-id",
	} {
		if !strings.Contains(codexWindowsPowerShellGuide, want) {
			t.Errorf("codexWindowsPowerShellGuide missing %q", want)
		}
	}
	if strings.Contains(codexWindowsPowerShellGuide, "--<name>-file") {
		t.Errorf("codexWindowsPowerShellGuide should use concrete flags instead of abstract --<name>-file: %q", codexWindowsPowerShellGuide)
	}
	for _, tc := range []struct {
		runtimeType, goos string
		cli               bool
	}{
		{"pi", "windows", false},
		{"pi", "linux", true},
		{"pi", "darwin", true},
		{"codex", "windows", false},
		{"codex", "linux", true},
		{"codex", "darwin", true},
		{"claude", "windows", true},
	} {
		if got := shellToolGuide(tc.runtimeType, tc.goos, tc.cli, true); got != "" {
			t.Errorf("shellToolGuide(%q, %q, %v, true) = %q, want empty", tc.runtimeType, tc.goos, tc.cli, got)
		}
		if got := shellToolGuide(tc.runtimeType, tc.goos, tc.cli, false); got != "" {
			t.Errorf("shellToolGuide(%q, %q, %v, false) = %q, want empty", tc.runtimeType, tc.goos, tc.cli, got)
		}
	}

	root := t.TempDir()
	store := cliTestCredentialStore(t, true)
	resolver := ExecutionResolver{
		TeamHubCLIBin:  "/trusted/release/cli",
		CLICredentials: store,
		ToolGuide:      "StaticToolGuide",
		WindowsGitBash: true,
		Providers: map[string]ProviderInstallation{
			"pi":    {Type: "pi", ExecutablePath: "/local/bin/pi", ModelGateway: true, APILink: true},
			"codex": {Type: "codex", ExecutablePath: "/local/bin/codex", ModelGateway: true, APILink: true},
		},
		WorkspaceGrants: map[string]WorkspaceGrant{
			"grant-local": {GrantID: "grant-local", TenantID: "tenant", Path: root},
		},
		Views: testContextViews{root: root},
		Registrations: map[string]RegistrationBinding{
			"registration-pi":    {RegistrationID: "registration-pi", TenantID: "tenant", OwnerActorID: "actor-alice", ProviderType: "pi", Status: registration.StatusOnline},
			"registration-codex": {RegistrationID: "registration-codex", TenantID: "tenant", OwnerActorID: "actor-alice", ProviderType: "codex", Status: registration.StatusOnline},
		},
		goos: "windows",
	}
	piCmd := protocol.Command{
		TenantID: "tenant", AgentID: "agent", RegistrationID: "registration-pi", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "pi",
		ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}
	piReq := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"pi","model":"localmodels/model-a"},
		"session_options":{"thread_name":"Agent A","base_instructions":"Agent A Prompt","developer_instructions":"StaticCore\n\n` + StaticPrefixEndMarker + `\n\nDynamicTail"},
		"session":{},
		"input":{"type":"text","text":"Hi"}
	}`)
	piSpec, err := resolver.Resolve(context.Background(), piCmd, piReq)
	if err != nil {
		t.Fatal(err)
	}
	wantPiPrefix := strings.Join([]string{
		"StaticCore",
		"StaticToolGuide",
		teamHubWebToolGuide,
		piWindowsDualShellGuide,
	}, "\n\n")
	wantPiSystem := wantPiPrefix + "\n\nAgent A Prompt\n\nDynamicTail"
	if piSpec.SystemPrompt != wantPiSystem {
		t.Fatalf("Pi SystemPrompt =\n%q\nwant:\n%q", piSpec.SystemPrompt, wantPiSystem)
	}
	wantPiDev := wantPiPrefix + "\n\nDynamicTail"
	if piSpec.DeveloperInstructions == nil || *piSpec.DeveloperInstructions != wantPiDev {
		t.Fatalf("Pi DeveloperInstructions = %v, want %q", piSpec.DeveloperInstructions, wantPiDev)
	}

	// Without Windows Git Bash, Windows Pi falls back to PowerShell-only guide.
	resolver.WindowsGitBash = false
	piPowerShellSpec, err := resolver.Resolve(context.Background(), piCmd, piReq)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(piPowerShellSpec.SystemPrompt, piWindowsPowerShellGuide) || strings.Contains(piPowerShellSpec.SystemPrompt, piWindowsDualShellGuide) {
		t.Fatalf("bash-less Windows Pi SystemPrompt = %q, want piWindowsPowerShellGuide", piPowerShellSpec.SystemPrompt)
	}
	resolver.WindowsGitBash = true

	codexCmd := protocol.Command{
		TenantID: "tenant", AgentID: "agent", RegistrationID: "registration-codex", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "codex",
		ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}
	codexReq := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"codex","model":"localmodels/model-a"},
		"session_options":{"thread_name":"Agent B","base_instructions":"Responsibility\n\nStaticCore\n\n` + StaticPrefixEndMarker + `\n\nAgent B Prompt\n\nDynamicTail"},
		"session":{"threadId":""},
		"input":{"type":"text","text":"Hi"}
	}`)
	codexSpec, err := resolver.Resolve(context.Background(), codexCmd, codexReq)
	if err != nil {
		t.Fatal(err)
	}
	wantCodexPrefix := strings.Join([]string{
		"Responsibility\n\nStaticCore",
		"StaticToolGuide",
		teamHubWebToolGuide,
		codexWindowsPowerShellGuide,
	}, "\n\n")
	wantCodexBase := wantCodexPrefix + "\n\nAgent B Prompt\n\nDynamicTail"
	if codexSpec.BaseInstructions == nil || *codexSpec.BaseInstructions != wantCodexBase {
		t.Fatalf("Codex BaseInstructions =\n%v\nwant:\n%q", codexSpec.BaseInstructions, wantCodexBase)
	}
	if codexSpec.DeveloperInstructions != nil {
		t.Fatalf("Codex DeveloperInstructions = %q, want nil", *codexSpec.DeveloperInstructions)
	}
	if strings.Contains(codexSpec.SystemPrompt, StaticPrefixEndMarker) {
		t.Fatalf("Codex SystemPrompt leaked static prefix marker: %q", codexSpec.SystemPrompt)
	}
}

func TestValidReasoningEffortAcceptsDynamicTokens(t *testing.T) {
	for _, value := range []string{"minimal", "off", "low", "xhigh", "custom_effort-2"} {
		if !provider.ValidRuntimeReasoningEffort(value) {
			t.Fatalf("provider.ValidRuntimeReasoningEffort(%q) = false, want true", value)
		}
	}
	for _, value := range []string{"", "-minimal", "with space", "too_long_effort_token"} {
		if provider.ValidRuntimeReasoningEffort(value) {
			t.Fatalf("provider.ValidRuntimeReasoningEffort(%q) = true, want false", value)
		}
	}

	resolver := ExecutionResolver{
		Providers:       map[string]ProviderInstallation{"codex": {Type: "codex", ExecutablePath: "/local/bin/codex"}},
		WorkspaceGrants: map[string]WorkspaceGrant{"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"}},
		Views:           testContextViews{root: "/local/workspace"},
		Registrations: map[string]RegistrationBinding{
			"registration-codex": {RegistrationID: "registration-codex", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "codex", Status: registration.StatusOnline},
		},
	}
	command := protocol.Command{
		TenantID: "tenant-acme", RegistrationID: "registration-codex", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "codex", ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}
	spec, err := resolver.Resolve(context.Background(), command, json.RawMessage(`{"kind":"run.start","runtime":{"type":"codex","model":"gpt-5","reasoning_effort":"minimal"},"session":{"thread_id":"thread-1"},"input":{"type":"text","text":"Go"}}`))
	if err != nil || spec.ThinkingLevel != "minimal" {
		t.Fatalf("Resolve(minimal) = %+v, err=%v", spec, err)
	}
	if _, err := resolver.Resolve(context.Background(), command, json.RawMessage(`{"kind":"run.start","runtime":{"type":"codex","model":"gpt-5","reasoning_effort":"-minimal"},"session":{"thread_id":"thread-1"},"input":{"type":"text","text":"Go"}}`)); err == nil {
		t.Fatal("Resolve(-minimal) succeeded, want error")
	}
}

func TestExecutionResolverPlacesHostEnvironmentGuideInStaticPrefix(t *testing.T) {
	root := t.TempDir()
	resolver := ExecutionResolver{
		ToolGuide:            "StaticToolGuide",
		HostEnvironmentGuide: WindowsHostEnvironmentGuide,
		WindowsGitBash:       true,
		Providers: map[string]ProviderInstallation{
			"codex": {Type: "codex", ExecutablePath: "/local/bin/codex"},
		},
		WorkspaceGrants: map[string]WorkspaceGrant{
			"grant-local": {GrantID: "grant-local", TenantID: "tenant", Path: root},
		},
		Views: testContextViews{root: root},
		Registrations: map[string]RegistrationBinding{
			"registration-codex": {RegistrationID: "registration-codex", TenantID: "tenant", OwnerActorID: "actor-alice", ProviderType: "codex", Status: registration.StatusOnline},
		},
	}
	cmd := protocol.Command{
		TenantID: "tenant", AgentID: "agent", RegistrationID: "registration-codex", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "codex",
		ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}
	req := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"codex","model":"gpt-5"},
		"session_options":{"thread_name":"Agent A","base_instructions":"StaticCore\n\n` + StaticPrefixEndMarker + `\n\nDynamicTail"},
		"session":{"threadId":""},
		"input":{"type":"text","text":"Hi"}
	}`)
	spec, err := resolver.Resolve(context.Background(), cmd, req)
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := strings.Join([]string{"StaticCore", "StaticToolGuide", WindowsHostEnvironmentGuide}, "\n\n")
	if spec.BaseInstructions == nil || *spec.BaseInstructions != wantPrefix+"\n\nDynamicTail" {
		t.Fatalf("BaseInstructions = %v, want prefix %q", spec.BaseInstructions, wantPrefix)
	}
	if !strings.Contains(spec.SystemPrompt, wantPrefix) {
		t.Fatalf("SystemPrompt missing HostEnvironmentGuide in static prefix: %q", spec.SystemPrompt)
	}

	resolver.HostEnvironmentGuide = ""
	withoutGuide, err := resolver.Resolve(context.Background(), cmd, req)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(withoutGuide.SystemPrompt, WindowsHostEnvironmentGuide) {
		t.Fatalf("empty HostEnvironmentGuide still emitted WindowsHostEnvironmentGuide: %q", withoutGuide.SystemPrompt)
	}
}

func TestWindowsHostEnvironmentGuideFollowsRuntimeShell(t *testing.T) {
	root := t.TempDir()
	resolver := ExecutionResolver{
		ToolGuide:            "StaticToolGuide",
		HostEnvironmentGuide: WindowsHostEnvironmentGuide,
		WindowsGitBash:       true,
		Providers: map[string]ProviderInstallation{
			"claude": {Type: "claude", ExecutablePath: `/local/bin/claude`},
			"pi":     {Type: "pi", ExecutablePath: `/local/bin/pi`},
			"codex":  {Type: "codex", ExecutablePath: `/local/bin/codex`},
		},
		WorkspaceGrants: map[string]WorkspaceGrant{
			"grant-local": {GrantID: "grant-local", TenantID: "tenant", Path: root},
		},
		Views: testContextViews{root: root},
		Registrations: map[string]RegistrationBinding{
			"registration-claude": {RegistrationID: "registration-claude", TenantID: "tenant", OwnerActorID: "actor-alice", ProviderType: "claude", Status: registration.StatusOnline},
			"registration-pi":     {RegistrationID: "registration-pi", TenantID: "tenant", OwnerActorID: "actor-alice", ProviderType: "pi", Status: registration.StatusOnline},
			"registration-codex":  {RegistrationID: "registration-codex", TenantID: "tenant", OwnerActorID: "actor-alice", ProviderType: "codex", Status: registration.StatusOnline},
		},
		goos: "windows",
	}
	resolveFor := func(runtimeType, sessionJSON string) provider.OperationSpec {
		t.Helper()
		cmd := protocol.Command{
			TenantID: "tenant", AgentID: "agent", RegistrationID: "registration-" + runtimeType, AssignmentRevision: 1,
			WorkspaceGrantID: "grant-local", RuntimeType: runtimeType,
			ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
		}
		req := json.RawMessage(`{
			"kind":"run.start",
			"runtime":{"type":"` + runtimeType + `","model":"model-a"},
			"session_options":{"thread_name":"Agent A","developer_instructions":"StaticCore\n\n` + StaticPrefixEndMarker + `\n\nDynamicTail"},
			"session":` + sessionJSON + `,
			"input":{"type":"text","text":"Hi"}
		}`)
		spec, err := resolver.Resolve(context.Background(), cmd, req)
		if err != nil {
			t.Fatalf("Resolve(%s) error: %v", runtimeType, err)
		}
		return spec
	}

	for _, runtimeType := range []string{"claude", "pi"} {
		spec := resolveFor(runtimeType, `{}`)
		if !strings.Contains(spec.SystemPrompt, windowsBashHostEnvironmentGuide) {
			t.Fatalf("Windows %s SystemPrompt missing windowsBashHostEnvironmentGuide: %q", runtimeType, spec.SystemPrompt)
		}
		if strings.Contains(spec.SystemPrompt, WindowsHostEnvironmentGuide) {
			t.Fatalf("Windows %s SystemPrompt unexpectedly got PowerShell WindowsHostEnvironmentGuide: %q", runtimeType, spec.SystemPrompt)
		}
	}
	for _, want := range []string{"Bash on Windows", "command -v", "find -L", `NODE_PATH="$(pwd)/agent/node_modules"`} {
		if !strings.Contains(windowsBashHostEnvironmentGuide, want) {
			t.Errorf("windowsBashHostEnvironmentGuide missing %q", want)
		}
	}

	codexSpec := resolveFor("codex", `{"threadId":""}`)
	if !strings.Contains(codexSpec.SystemPrompt, WindowsHostEnvironmentGuide) {
		t.Fatalf("Windows codex SystemPrompt missing WindowsHostEnvironmentGuide: %q", codexSpec.SystemPrompt)
	}
	if strings.Contains(codexSpec.SystemPrompt, windowsBashHostEnvironmentGuide) {
		t.Fatalf("Windows codex SystemPrompt unexpectedly got windowsBashHostEnvironmentGuide: %q", codexSpec.SystemPrompt)
	}

	// Without Windows Git Bash, Pi falls back to WindowsHostEnvironmentGuide while Claude stays on Git Bash.
	resolver.WindowsGitBash = false
	piNoBashSpec := resolveFor("pi", `{}`)
	if !strings.Contains(piNoBashSpec.SystemPrompt, WindowsHostEnvironmentGuide) || strings.Contains(piNoBashSpec.SystemPrompt, windowsBashHostEnvironmentGuide) {
		t.Fatalf("bash-less Windows pi SystemPrompt = %q, want WindowsHostEnvironmentGuide", piNoBashSpec.SystemPrompt)
	}
	claudeNoBashSpec := resolveFor("claude", `{}`)
	if !strings.Contains(claudeNoBashSpec.SystemPrompt, windowsBashHostEnvironmentGuide) {
		t.Fatalf("Windows claude SystemPrompt missing windowsBashHostEnvironmentGuide: %q", claudeNoBashSpec.SystemPrompt)
	}
	resolver.WindowsGitBash = true

	piDirect := daemonStaticGuidesFor("trusted", "pi", "windows", nil, "Tool", WindowsHostEnvironmentGuide, false, false, false, true)
	if !slices.Contains(piDirect, windowsBashHostEnvironmentGuide) {
		t.Fatalf("daemonStaticGuidesFor(pi, windows, gitBash=true) = %v, want windowsBashHostEnvironmentGuide", piDirect)
	}
	piDirectNoBash := daemonStaticGuidesFor("trusted", "pi", "windows", nil, "Tool", WindowsHostEnvironmentGuide, false, false, false, false)
	if !slices.Contains(piDirectNoBash, WindowsHostEnvironmentGuide) {
		t.Fatalf("daemonStaticGuidesFor(pi, windows, gitBash=false) = %v, want WindowsHostEnvironmentGuide", piDirectNoBash)
	}
	customClaude := daemonStaticGuidesFor("trusted", "claude", "windows", nil, "Tool", "CustomGuide", false, false, false, false)
	if !slices.Contains(customClaude, "CustomGuide") {
		t.Fatalf("daemonStaticGuidesFor(claude, windows, custom) = %v, want CustomGuide", customClaude)
	}
}

type fakeCLICredentialLookup struct{ installed bool }

func (f fakeCLICredentialLookup) Lookup(string, string) (clicredential.Installation, error) {
	if !f.installed {
		return clicredential.Installation{}, clicredential.ErrNotInstalled
	}
	return clicredential.Installation{}, nil
}

func TestAssembleWarmupSystemPromptMatchesExecutionResolverPrefix(t *testing.T) {
	serviceCommand := []string{"/opt/linger/bin/linger-computer", "--config", "/etc/linger/config.json"}
	const toolGuide = "StaticToolGuide"
	const teamHubBin = "/opt/linger/cli"
	const staticPart = "StaticCore"

	resolver := ExecutionResolver{
		ServiceCommand:       serviceCommand,
		TeamHubCLIBin:        teamHubBin,
		ToolGuide:            toolGuide,
		HostEnvironmentGuide: WindowsHostEnvironmentGuide,
		Providers: map[string]ProviderInstallation{
			"pi": {Type: "pi", ExecutablePath: "/local/bin/pi", ModelGateway: true, APILink: true},
		},
		WorkspaceGrants: map[string]WorkspaceGrant{
			"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"},
		},
		Views: testContextViews{root: "/local/workspace"},
		Registrations: map[string]RegistrationBinding{
			"registration-pi": {RegistrationID: "registration-pi", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "pi", Status: registration.StatusOnline},
		},
		CLICredentials: fakeCLICredentialLookup{installed: true},
	}
	cmd := protocol.Command{
		TenantID: "tenant-acme", AgentID: "agent-1", RegistrationID: "registration-pi", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "pi", HostAccess: "trusted",
		ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}
	request := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"pi","model":"localmodels/model-a"},
		"session_options":{"thread_name":"Agent A","base_instructions":"Agent A Prompt","developer_instructions":"` + staticPart + `\n\n` + StaticPrefixEndMarker + `\n\nDynamicA"},
		"session":{},
		"input":{"type":"text","text":"Hi"}
	}`)
	spec, err := resolver.Resolve(context.Background(), cmd, request)
	if err != nil {
		t.Fatal(err)
	}

	guides := PiDaemonStaticGuides([]string{"/different/launcher", "--config", "/other/config.json"}, toolGuide, WindowsHostEnvironmentGuide, true, true, true, false)
	warmup := AssembleWarmupSystemPrompt(staticPart, guides)
	if !strings.HasSuffix(warmup, "\n\n"+StaticPrefixEndMarker) {
		t.Fatalf("warmup prompt missing trailing marker: %q", warmup)
	}
	if strings.Contains(warmup, boundServiceInstructions(serviceCommand)) || strings.Contains(warmup, "/different/launcher") {
		t.Fatalf("warmup static prefix must not embed bound service command: %q", warmup)
	}
	warmupBeforeAnchor := strings.TrimSuffix(warmup, StaticPrefixEndMarker)
	if !strings.HasPrefix(spec.SystemPrompt, warmupBeforeAnchor) {
		t.Fatalf("warmup prefix is not an exact byte prefix of ExecutionResolver SystemPrompt:\nwarmupBeforeAnchor=%q\nsystemPrompt=%q", warmupBeforeAnchor, spec.SystemPrompt)
	}
	if !strings.HasPrefix(spec.SystemPrompt[spec.StaticPrefixBytes:], "\n\n"+boundServiceInstructions(serviceCommand)+"\n\n") {
		t.Fatalf("boundServiceInstructions not placed immediately after static prefix:\ntail=%q", spec.SystemPrompt[spec.StaticPrefixBytes:])
	}

	// Verify byte-for-byte warmup prefix alignment across OS (posix vs windows),
	// Windows Git Bash availability, context kind (meta vs alter_ego), and all 3 tiers.
	for _, goos := range []string{"linux", "darwin", "windows"} {
		hostGuide := ""
		if goos == "windows" {
			hostGuide = WindowsHostEnvironmentGuide
		}
		for _, windowsGitBash := range []bool{false, true} {
			if goos != "windows" && windowsGitBash {
				continue
			}
			resolver.goos = goos
			resolver.HostEnvironmentGuide = hostGuide
			resolver.WindowsGitBash = windowsGitBash
			guidesForOS := daemonStaticGuidesFor("trusted", "pi", goos, serviceCommand, toolGuide, hostGuide, true, true, true, windowsGitBash)
			for _, contextKind := range []string{"meta", "alter_ego"} {
				for _, tier := range []string{"full", "compact", "minimal"} {
					variantStatic := fmt.Sprintf("StaticCore:%s:%t:%s:%s", goos, windowsGitBash, contextKind, tier)
					variantReq := json.RawMessage(`{
						"kind":"run.start",
						"runtime":{"type":"pi","model":"localmodels/model-a"},
						"session_options":{"thread_name":"Agent A","base_instructions":"Agent A Prompt","developer_instructions":"` + variantStatic + `\n\n` + StaticPrefixEndMarker + `\n\nDynamicA"},
						"session":{},
						"input":{"type":"text","text":"Hi"}
					}`)
					variantSpec, err := resolver.Resolve(context.Background(), cmd, variantReq)
					if err != nil {
						t.Fatalf("Resolve(%s, gitBash=%t, %s, %s) error: %v", goos, windowsGitBash, contextKind, tier, err)
					}
					variantWarmup := AssembleWarmupSystemPrompt(variantStatic, guidesForOS)
					if !strings.HasSuffix(variantWarmup, "\n\n"+StaticPrefixEndMarker) {
						t.Fatalf("warmup (%s, gitBash=%t, %s, %s) missing trailing marker: %q", goos, windowsGitBash, contextKind, tier, variantWarmup)
					}
					variantPrefix := strings.TrimSuffix(variantWarmup, StaticPrefixEndMarker)
					if !strings.HasPrefix(variantSpec.SystemPrompt, variantPrefix) {
						t.Fatalf("warmup prefix mismatch (%s, gitBash=%t, %s, %s):\nwarmup=%q\nsystem=%q", goos, windowsGitBash, contextKind, tier, variantPrefix, variantSpec.SystemPrompt)
					}
					if goos == "windows" && windowsGitBash && !strings.Contains(variantPrefix, piWindowsDualShellGuide) {
						t.Fatalf("windows dual-shell warmup (%s, %s) missing piWindowsDualShellGuide", contextKind, tier)
					}
					if goos == "windows" && !windowsGitBash && !strings.Contains(variantPrefix, piWindowsPowerShellGuide) {
						t.Fatalf("windows powershell-only warmup (%s, %s) missing piWindowsPowerShellGuide", contextKind, tier)
					}
					if goos != "windows" && (strings.Contains(variantPrefix, piWindowsDualShellGuide) || strings.Contains(variantPrefix, piWindowsPowerShellGuide)) {
						t.Fatalf("posix warmup (%s, %s, %s) unexpectedly contained Windows guide", goos, contextKind, tier)
					}
				}
			}
		}
	}
}

func TestExecutionResolverInjectsCodexDirectGuideOnlyForCodex(t *testing.T) {
	const directGuide = "## Canonical Codex UI Exec Guide\nUse ui_exec directly."
	resolver := ExecutionResolver{
		Providers: map[string]ProviderInstallation{
			"codex": {Type: "codex", ExecutablePath: "/local/bin/codex"},
			"pi":    {Type: "pi", ExecutablePath: "/local/bin/pi"},
		},
		WorkspaceGrants:  map[string]WorkspaceGrant{"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"}},
		Views:            testContextViews{root: "/local/workspace"},
		ToolGuide:        "Local computer tools guide.",
		CodexDirectGuide: directGuide,
		Registrations: map[string]RegistrationBinding{
			"registration-codex": {RegistrationID: "registration-codex", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "codex", Status: registration.StatusOnline},
			"registration-pi":    {RegistrationID: "registration-pi", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "pi", Status: registration.StatusOnline},
		},
	}

	codexSpec, err := resolver.Resolve(context.Background(), protocol.Command{
		TenantID: "tenant-acme", RegistrationID: "registration-codex", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "codex", ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}, json.RawMessage(`{"kind":"run.start","runtime":{"type":"codex","model":"gpt-5"},"session":{"threadId":"thread-1"},"input":{"type":"text","text":"Go"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(codexSpec.SystemPrompt, directGuide) {
		t.Fatalf("codex SystemPrompt omitted configured CodexDirectGuide:\n%s", codexSpec.SystemPrompt)
	}

	piSpec, err := resolver.Resolve(context.Background(), protocol.Command{
		TenantID: "tenant-acme", RegistrationID: "registration-pi", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "pi", ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}, json.RawMessage(`{"kind":"run.start","runtime":{"type":"pi","model":"localmodels/model-a"},"session":{},"input":{"type":"text","text":"Go"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(piSpec.SystemPrompt, directGuide) {
		t.Fatalf("pi SystemPrompt unexpectedly included CodexDirectGuide:\n%s", piSpec.SystemPrompt)
	}

	resolver.CodexDirectGuide = ""
	rollbackSpec, err := resolver.Resolve(context.Background(), protocol.Command{
		TenantID: "tenant-acme", RegistrationID: "registration-codex", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "codex", ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}, json.RawMessage(`{"kind":"run.start","runtime":{"type":"codex","model":"gpt-5"},"session":{"threadId":"thread-1"},"input":{"type":"text","text":"Go"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rollbackSpec.SystemPrompt, directGuide) {
		t.Fatalf("rollback Codex SystemPrompt unexpectedly included cleared CodexDirectGuide")
	}
}

func TestExecutionResolverStaticPrefixBytes(t *testing.T) {
	serviceCommand := []string{"/opt/linger/bin/linger-computer", "--config", "/etc/linger/config.json"}
	const toolGuide = "StaticToolGuide"
	const teamHubBin = "/opt/linger/cli"
	const staticPart = "StaticCoreMinimal"
	const modelID = "localmodels-lib-qwen4/Qwen4-24K"

	resolver := ExecutionResolver{
		ServiceCommand: serviceCommand,
		TeamHubCLIBin:  teamHubBin,
		ToolGuide:      toolGuide,
		CLICredentials: fakeCLICredentialLookup{installed: true},
		Providers: map[string]ProviderInstallation{
			"pi": {
				Type: "pi", ExecutablePath: "/local/bin/pi", ModelGateway: true, APILink: true,
				DefaultModel:   modelID,
				ContextWindows: map[string]int{modelID: 24 * 1024},
			},
		},
		WorkspaceGrants: map[string]WorkspaceGrant{
			"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"},
		},
		Views: testContextViews{root: "/local/workspace"},
		Registrations: map[string]RegistrationBinding{
			"reg-pi": {RegistrationID: "reg-pi", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "pi", Status: registration.StatusOnline},
		},
	}

	piCmd := protocol.Command{
		TenantID: "tenant-acme", AgentID: "agent-1", RegistrationID: "reg-pi", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "pi", HostAccess: "trusted",
		ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}
	guides := PiDaemonStaticGuides(serviceCommand, toolGuide, "", true, true, true, false)
	warmup := AssembleWarmupSystemPrompt(staticPart, guides)
	wantStaticPrefix := strings.TrimSuffix(warmup, "\n\n"+StaticPrefixEndMarker)

	// Meta context (StaticPrefixEndMarker in developer_instructions).
	metaReq := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"pi","model":"` + modelID + `"},
		"session_options":{"thread_name":"Meta","base_instructions":"Agent Persona","developer_instructions":"` + staticPart + `\n\n` + StaticPrefixEndMarker + `\n\nDynamicMeta"},
		"session":{},
		"input":{"type":"text","text":"Hi"}
	}`)
	metaSpec, err := resolver.Resolve(context.Background(), piCmd, metaReq)
	if err != nil {
		t.Fatal(err)
	}
	if metaSpec.StaticPrefixBytes != len(wantStaticPrefix) || metaSpec.SkillsInsertBytes != len(wantStaticPrefix) {
		t.Fatalf("meta offsets = (StaticPrefixBytes=%d, SkillsInsertBytes=%d), want (%d, %d)",
			metaSpec.StaticPrefixBytes, metaSpec.SkillsInsertBytes, len(wantStaticPrefix), len(wantStaticPrefix))
	}
	if gotPrefix := metaSpec.SystemPrompt[:metaSpec.StaticPrefixBytes]; gotPrefix != wantStaticPrefix {
		t.Fatalf("meta static prefix mismatch:\ngot=%q\nwant=%q", gotPrefix, wantStaticPrefix)
	}
	wantMetaTail := "\n\n" + boundServiceInstructions(serviceCommand) + "\n\nAgent Persona\n\nDynamicMeta"
	if gotTail := metaSpec.SystemPrompt[metaSpec.StaticPrefixBytes:]; gotTail != wantMetaTail {
		t.Fatalf("meta tail = %q, want %q", gotTail, wantMetaTail)
	}

	// AlterEgo context (StaticPrefixEndMarker in base_instructions).
	alterReq := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"pi","model":"` + modelID + `"},
		"session_options":{"thread_name":"AlterEgo","base_instructions":"` + staticPart + `\n\n` + StaticPrefixEndMarker + `\n\nDynamicAlterEgo"},
		"session":{},
		"input":{"type":"text","text":"Hi"}
	}`)
	alterSpec, err := resolver.Resolve(context.Background(), piCmd, alterReq)
	if err != nil {
		t.Fatal(err)
	}
	if alterSpec.StaticPrefixBytes != len(wantStaticPrefix) || alterSpec.SkillsInsertBytes != len(wantStaticPrefix) {
		t.Fatalf("alter_ego offsets = (StaticPrefixBytes=%d, SkillsInsertBytes=%d), want (%d, %d)",
			alterSpec.StaticPrefixBytes, alterSpec.SkillsInsertBytes, len(wantStaticPrefix), len(wantStaticPrefix))
	}
	if gotPrefix := alterSpec.SystemPrompt[:alterSpec.StaticPrefixBytes]; gotPrefix != wantStaticPrefix {
		t.Fatalf("alter_ego static prefix mismatch:\ngot=%q\nwant=%q", gotPrefix, wantStaticPrefix)
	}
	wantAlterTail := "\n\n" + boundServiceInstructions(serviceCommand) + "\n\nDynamicAlterEgo"
	if gotTail := alterSpec.SystemPrompt[alterSpec.StaticPrefixBytes:]; gotTail != wantAlterTail {
		t.Fatalf("alter_ego tail = %q, want %q", gotTail, wantAlterTail)
	}

	// pi-default resolves ContextWindow from installation.DefaultModel.
	defaultReq := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"pi","model":"pi-default"},
		"session_options":{"thread_name":"Meta","base_instructions":"Agent Persona","developer_instructions":"` + staticPart + `\n\n` + StaticPrefixEndMarker + `\n\nDynamicMeta"},
		"session":{},
		"input":{"type":"text","text":"Hi"}
	}`)
	defaultSpec, err := resolver.Resolve(context.Background(), piCmd, defaultReq)
	if err != nil {
		t.Fatal(err)
	}
	if defaultSpec.ContextWindow != 24*1024 || defaultSpec.StaticPrefixBytes != len(wantStaticPrefix) {
		t.Fatalf("pi-default spec = (ContextWindow=%d, StaticPrefixBytes=%d), want (%d, %d)",
			defaultSpec.ContextWindow, defaultSpec.StaticPrefixBytes, 24*1024, len(wantStaticPrefix))
	}

	// Without marker, StaticPrefixBytes is 0.
	noMarkerReq := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"pi","model":"` + modelID + `"},
		"session_options":{"thread_name":"Legacy","base_instructions":"Agent Persona","developer_instructions":"NoMarker"},
		"session":{},
		"input":{"type":"text","text":"Hi"}
	}`)
	noMarkerSpec, err := resolver.Resolve(context.Background(), piCmd, noMarkerReq)
	if err != nil {
		t.Fatal(err)
	}
	if noMarkerSpec.StaticPrefixBytes != 0 {
		t.Fatalf("no-marker StaticPrefixBytes = %d, want 0", noMarkerSpec.StaticPrefixBytes)
	}

	// Resolve is deterministic across repeated calls.
	metaSpecAgain, err := resolver.Resolve(context.Background(), piCmd, metaReq)
	if err != nil {
		t.Fatal(err)
	}
	if metaSpecAgain.SystemPrompt != metaSpec.SystemPrompt || metaSpecAgain.StaticPrefixBytes != metaSpec.StaticPrefixBytes || metaSpecAgain.SkillsInsertBytes != metaSpec.SkillsInsertBytes {
		t.Fatalf("Resolve was non-deterministic:\nfirst=(%d, %d, %q)\nsecond=(%d, %d, %q)",
			metaSpec.StaticPrefixBytes, metaSpec.SkillsInsertBytes, metaSpec.SystemPrompt,
			metaSpecAgain.StaticPrefixBytes, metaSpecAgain.SkillsInsertBytes, metaSpecAgain.SystemPrompt)
	}
}

func TestExecutionResolverSharedStaticPrefixSlotAndLegacyParity(t *testing.T) {
	serviceCmdA := []string{"/opt/linger/dev/linger-computer", "--config", "/tmp/dev.json"}
	serviceCmdB := []string{"/Applications/Linger.app/Contents/MacOS/linger-computer-daemon", "--config", "/Users/u/config.json"}
	const (
		toolGuide  = "StaticToolGuide"
		teamHubBin = "/opt/linger/cli"
		sharedCore = "SharedCoreRules"
		metaRole   = "MetaRoleStaticGuide"
		alterRole  = "AlterEgoRoleStaticGuide"
		skillBlock = "<skills>\nRead .agents/skills/<name>/SKILL.md when a task matches:\nalpha: Alpha workflow\n</skills>"
		modelID    = "localmodels-lib-qwen4/Qwen4-24K"
	)

	newResolver := func(serviceCmd []string, tool string) ExecutionResolver {
		return ExecutionResolver{
			ServiceCommand: serviceCmd,
			TeamHubCLIBin:  teamHubBin,
			ToolGuide:      tool,
			CLICredentials: fakeCLICredentialLookup{installed: true},
			Providers: map[string]ProviderInstallation{
				"pi": {
					Type: "pi", ExecutablePath: "/local/bin/pi", ModelGateway: true, APILink: true,
					DefaultModel:   modelID,
					ContextWindows: map[string]int{modelID: 24 * 1024},
				},
			},
			WorkspaceGrants: map[string]WorkspaceGrant{
				"grant-local": {GrantID: "grant-local", TenantID: "tenant-acme", Path: "/local/workspace"},
			},
			Views: testContextViews{root: "/local/workspace"},
			Registrations: map[string]RegistrationBinding{
				"reg-pi": {RegistrationID: "reg-pi", TenantID: "tenant-acme", OwnerActorID: "actor-alice", ProviderType: "pi", Status: registration.StatusOnline},
			},
		}
	}

	piCmd := protocol.Command{
		TenantID: "tenant-acme", AgentID: "agent-1", RegistrationID: "reg-pi", AssignmentRevision: 1,
		WorkspaceGrantID: "grant-local", RuntimeType: "pi", HostAccess: "trusted",
		ContextViewRef: json.RawMessage(`{"receipt_ref":"receipt-1"}`),
	}

	metaStaticWithSlot := sharedCore + "\n\n" + StaticPrefixSharedSlotMarker + "\n\n" + metaRole
	alterStaticWithSlot := sharedCore + "\n\n" + StaticPrefixSharedSlotMarker + "\n\n" + alterRole

	metaReq := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"pi","model":"` + modelID + `"},
		"session_options":{"thread_name":"Meta","base_instructions":"Agent Persona","developer_instructions":"` + sharedCore + `\n\n` + StaticPrefixSharedSlotMarker + `\n\n` + metaRole + `\n\n` + StaticPrefixEndMarker + `\n\nDynamicMeta"},
		"session":{},
		"input":{"type":"text","text":"Hi"}
	}`)
	alterReq := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"pi","model":"` + modelID + `"},
		"session_options":{"thread_name":"AlterEgo","base_instructions":"` + sharedCore + `\n\n` + StaticPrefixSharedSlotMarker + `\n\n` + alterRole + `\n\n` + StaticPrefixEndMarker + `\n\nDynamicAlterEgo"},
		"session":{},
		"input":{"type":"text","text":"Hi"}
	}`)

	metaSpecA, err := newResolver(serviceCmdA, toolGuide).Resolve(context.Background(), piCmd, metaReq)
	if err != nil {
		t.Fatal(err)
	}
	metaSpecB, err := newResolver(serviceCmdB, toolGuide).Resolve(context.Background(), piCmd, metaReq)
	if err != nil {
		t.Fatal(err)
	}
	alterSpecA, err := newResolver(serviceCmdA, toolGuide).Resolve(context.Background(), piCmd, alterReq)
	if err != nil {
		t.Fatal(err)
	}

	// Internal markers must never leak to the model.
	for _, s := range []string{metaSpecA.SystemPrompt, *metaSpecA.DeveloperInstructions, alterSpecA.SystemPrompt, *alterSpecA.BaseInstructions} {
		if strings.Contains(s, StaticPrefixSharedSlotMarker) || strings.Contains(s, StaticPrefixEndMarker) {
			t.Fatalf("internal marker leaked into resolved prompt: %q", s)
		}
	}

	// Changing ServiceCommand must leave the static prefix and SkillsInsertBytes identical,
	// while placing the respective boundServiceInstructions at the start of the dynamic tail.
	if metaSpecA.StaticPrefixBytes != metaSpecB.StaticPrefixBytes || metaSpecA.SkillsInsertBytes != metaSpecB.SkillsInsertBytes {
		t.Fatalf("ServiceCommand changed static offsets: A=(%d,%d) B=(%d,%d)",
			metaSpecA.StaticPrefixBytes, metaSpecA.SkillsInsertBytes, metaSpecB.StaticPrefixBytes, metaSpecB.SkillsInsertBytes)
	}
	if metaSpecA.SystemPrompt[:metaSpecA.StaticPrefixBytes] != metaSpecB.SystemPrompt[:metaSpecB.StaticPrefixBytes] {
		t.Fatalf("ServiceCommand changed static prefix bytes:\nA=%q\nB=%q",
			metaSpecA.SystemPrompt[:metaSpecA.StaticPrefixBytes], metaSpecB.SystemPrompt[:metaSpecB.StaticPrefixBytes])
	}
	if !strings.HasPrefix(metaSpecA.SystemPrompt[metaSpecA.StaticPrefixBytes:], "\n\n"+boundServiceInstructions(serviceCmdA)+"\n\nAgent Persona\n\nDynamicMeta") {
		t.Fatalf("metaSpecA dynamic tail unexpected: %q", metaSpecA.SystemPrompt[metaSpecA.StaticPrefixBytes:])
	}
	if !strings.HasPrefix(metaSpecB.SystemPrompt[metaSpecB.StaticPrefixBytes:], "\n\n"+boundServiceInstructions(serviceCmdB)+"\n\nAgent Persona\n\nDynamicMeta") {
		t.Fatalf("metaSpecB dynamic tail unexpected: %q", metaSpecB.SystemPrompt[metaSpecB.StaticPrefixBytes:])
	}

	// Daemon static guides must sit inside the shared slot BEFORE role-specific static text,
	// so Meta and AlterEgo share the exact same prefix through SkillsInsertBytes.
	guides := PiDaemonStaticGuides(serviceCmdB, toolGuide, "", true, true, true, false)
	wantSharedBeforeRole := strings.Join(append([]string{sharedCore}, guides...), "\n\n")
	if metaSpecA.SkillsInsertBytes != len(wantSharedBeforeRole) || alterSpecA.SkillsInsertBytes != len(wantSharedBeforeRole) {
		t.Fatalf("SkillsInsertBytes = (meta=%d, alter=%d), want %d", metaSpecA.SkillsInsertBytes, alterSpecA.SkillsInsertBytes, len(wantSharedBeforeRole))
	}
	if metaSpecA.SystemPrompt[:metaSpecA.SkillsInsertBytes] != wantSharedBeforeRole ||
		alterSpecA.SystemPrompt[:alterSpecA.SkillsInsertBytes] != wantSharedBeforeRole {
		t.Fatalf("shared prefix before role text mismatch:\nmeta=%q\nalter=%q\nwant=%q",
			metaSpecA.SystemPrompt[:metaSpecA.SkillsInsertBytes], alterSpecA.SystemPrompt[:alterSpecA.SkillsInsertBytes], wantSharedBeforeRole)
	}
	if metaSpecA.SystemPrompt[metaSpecA.SkillsInsertBytes:metaSpecA.StaticPrefixBytes] != "\n\n"+metaRole {
		t.Fatalf("meta role suffix = %q, want %q", metaSpecA.SystemPrompt[metaSpecA.SkillsInsertBytes:metaSpecA.StaticPrefixBytes], "\n\n"+metaRole)
	}
	if alterSpecA.SystemPrompt[alterSpecA.SkillsInsertBytes:alterSpecA.StaticPrefixBytes] != "\n\n"+alterRole {
		t.Fatalf("alter role suffix = %q, want %q", alterSpecA.SystemPrompt[alterSpecA.SkillsInsertBytes:alterSpecA.StaticPrefixBytes], "\n\n"+alterRole)
	}

	// AssembleWarmupSystemPrompt (no skills) matches Resolve static prefix byte-for-byte.
	warmupMetaNoSkills := AssembleWarmupSystemPrompt(metaStaticWithSlot, guides)
	warmupAlterNoSkills := AssembleWarmupSystemPrompt(alterStaticWithSlot, guides)
	if strings.TrimSuffix(warmupMetaNoSkills, "\n\n"+StaticPrefixEndMarker) != metaSpecA.SystemPrompt[:metaSpecA.StaticPrefixBytes] {
		t.Fatalf("warmupMetaNoSkills mismatch:\nwarmup=%q\nresolve=%q",
			strings.TrimSuffix(warmupMetaNoSkills, "\n\n"+StaticPrefixEndMarker), metaSpecA.SystemPrompt[:metaSpecA.StaticPrefixBytes])
	}
	if strings.TrimSuffix(warmupAlterNoSkills, "\n\n"+StaticPrefixEndMarker) != alterSpecA.SystemPrompt[:alterSpecA.StaticPrefixBytes] {
		t.Fatalf("warmupAlterNoSkills mismatch:\nwarmup=%q\nresolve=%q",
			strings.TrimSuffix(warmupAlterNoSkills, "\n\n"+StaticPrefixEndMarker), alterSpecA.SystemPrompt[:alterSpecA.StaticPrefixBytes])
	}

	// AssembleWarmupSystemPromptWithSkills places skillBlock inside the shared slot ahead of role text,
	// while legacy staticPart without the shared marker appends skillBlock at the end before StaticPrefixEndMarker.
	warmupMetaWithSkills := AssembleWarmupSystemPromptWithSkills(metaStaticWithSlot, guides, skillBlock)
	wantMetaWithSkills := wantSharedBeforeRole + "\n\n" + skillBlock + "\n\n" + metaRole + "\n\n" + StaticPrefixEndMarker
	if warmupMetaWithSkills != wantMetaWithSkills {
		t.Fatalf("warmupMetaWithSkills =\n%q\nwant:\n%q", warmupMetaWithSkills, wantMetaWithSkills)
	}
	legacyWarmupWithSkills := AssembleWarmupSystemPromptWithSkills("LegacyCore", guides, skillBlock)
	wantLegacyWithSkills := strings.Join(append(append([]string{"LegacyCore"}, guides...), skillBlock), "\n\n") + "\n\n" + StaticPrefixEndMarker
	if legacyWarmupWithSkills != wantLegacyWithSkills {
		t.Fatalf("legacyWarmupWithSkills =\n%q\nwant:\n%q", legacyWarmupWithSkills, wantLegacyWithSkills)
	}

	// Empty daemonStaticGuides with shared slot sets SkillsInsertBytes to len(sharedCore).
	untrustedResolver := newResolver(nil, "")
	untrustedResolver.CLICredentials = nil
	untrustedCmd := piCmd
	untrustedCmd.HostAccess = ""
	emptyGuidesSpec, err := untrustedResolver.Resolve(context.Background(), untrustedCmd, metaReq)
	if err != nil {
		t.Fatal(err)
	}
	if !emptyGuidesSpec.HasSkillsInsertOffset || emptyGuidesSpec.SkillsInsertBytes != len(sharedCore) ||
		emptyGuidesSpec.SystemPrompt[:emptyGuidesSpec.StaticPrefixBytes] != sharedCore+"\n\n"+metaRole {
		t.Fatalf("empty guides shared slot = (hasOffset=%t, skillsInsert=%d, static=%q), want (true, %d, %q)",
			emptyGuidesSpec.HasSkillsInsertOffset, emptyGuidesSpec.SkillsInsertBytes, emptyGuidesSpec.SystemPrompt[:emptyGuidesSpec.StaticPrefixBytes],
			len(sharedCore), sharedCore+"\n\n"+metaRole)
	}

	// Leading shared slot (byte 0) with empty guides sets HasSkillsInsertOffset=true and SkillsInsertBytes=0.
	leadingReq := json.RawMessage(`{
		"kind":"run.start",
		"runtime":{"type":"pi","model":"` + modelID + `"},
		"session_options":{"thread_name":"Meta","base_instructions":"Agent Persona","developer_instructions":"` + StaticPrefixSharedSlotMarker + `\n\n` + metaRole + `\n\n` + StaticPrefixEndMarker + `\n\nDynamicMeta"},
		"session":{},
		"input":{"type":"text","text":"Hi"}
	}`)
	leadingSpec, err := untrustedResolver.Resolve(context.Background(), untrustedCmd, leadingReq)
	if err != nil {
		t.Fatal(err)
	}
	if !leadingSpec.HasSkillsInsertOffset || leadingSpec.SkillsInsertBytes != 0 || leadingSpec.SystemPrompt[:leadingSpec.StaticPrefixBytes] != metaRole {
		t.Fatalf("leading shared slot empty guides = (hasOffset=%t, skillsInsert=%d, static=%q), want (true, 0, %q)",
			leadingSpec.HasSkillsInsertOffset, leadingSpec.SkillsInsertBytes, leadingSpec.SystemPrompt[:leadingSpec.StaticPrefixBytes], metaRole)
	}
}
