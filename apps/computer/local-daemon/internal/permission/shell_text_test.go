package permission

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"mvdan.cc/sh/v3/syntax"
)

// An Agent's Room message lost its prices: "$180/store/month" arrived as
// "80/store/month" because its shell expanded the empty $1.
func TestShellTextRewrittenFindsTextTheShellChanges(t *testing.T) {
	for _, command := range []string{
		`teamhub message send --content "Quote: $180/store/month, the separately itemized $450/store"`,
		"teamhub message send --content \"Run `npm test` before merging\"",
		`teamhub message send --content "${1} items"`,
		`teamhub message send --content Price:$5`,
		"teamhub message send --file - <<EOF\nPrice $180\nEOF",
		`teamhub message send --file - <<< "Price $180"`,
		`cd /tmp && teamhub task send --task-id workitem_1 --message "Keep $180" --steer`,
		`echo ok; teamhub room handoff --inbox room:room_1 --content "Budget $450"`,
		`/usr/local/bin/teamhub message direct --content "Spent $3 today"`,
		`printf '%s\n' "Price $180" | teamhub message send --file -`,
		"cat <<EOF | sed 's/a/b/' | teamhub message send --file -\nRun `x`\nEOF",
		`teamhub message send --content "$(printf '%s' "$1")"`,
	} {
		if !ShellTextRewritten(command) {
			t.Errorf("ShellTextRewritten(%q) = false, want true", command)
		}
	}
}

func TestShellTextRewrittenLeavesLiteralAndIntendedExpansionsAlone(t *testing.T) {
	for _, command := range []string{
		"teamhub message send --file - <<'EOF'\nPrice $180, run `npm test`\nEOF",
		"teamhub message send --file - <<\\EOF\nPrice $180\nEOF",
		"teamhub message send --file - <<\"EOF\"\nPrice `date`\nEOF",
		`teamhub message send --content 'Price $180, run ` + "`npm test`" + `'`,
		"teamhub message send --content \"Price \\$180, run \\`npm test\\`\"",
		`id=$(teamhub task create --name "Rivals" --json | jq -r .id) && teamhub task send --task-id "$id" --message "Go"`,
		`teamhub message send --content "Total: $TOTAL, exit $?"`,
		`send() { teamhub message send --content "$1"; }; send hello`,
		`awk '{print $1}' sales.csv | teamhub message send --file -`,
		`git commit -m "Price $180"`,
		`echo "$1" > note.md && teamhub message send --file note.md`,
		`teamhub message send --content "unterminated $1`,
		`teamhub message send --content "Done."`,
	} {
		if ShellTextRewritten(command) {
			t.Errorf("ShellTextRewritten(%q) = true, want false", command)
		}
	}
}

func TestShellTextHookRefusesWithTheReasonOnStderr(t *testing.T) {
	var stderr bytes.Buffer
	input := `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"teamhub message send --content \"$180\""}}`
	if code := ShellTextHook(strings.NewReader(input), &stderr); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "<<'EOF'") {
		t.Fatalf("stderr = %q, want the heredoc fix", stderr.String())
	}
	for _, input := range []string{
		`{"tool_name":"Bash","tool_input":{"command":"teamhub message send --content \"Done.\""}}`,
		`{"tool_name":"apply_patch","tool_input":{"command":"*** Begin Patch"}}`,
		`not json`,
	} {
		stderr.Reset()
		if code := ShellTextHook(strings.NewReader(input), &stderr); code != 0 || stderr.Len() != 0 {
			t.Errorf("ShellTextHook(%q) = %d with %q, want 0 and no output", input, code, stderr.String())
		}
	}
}

func TestShellTextHookPowerShellAndPosixRouting(t *testing.T) {
	var stderr bytes.Buffer

	// PowerShell 5.1 embedded quotes are refused with PowerShell51QuotesMessage.
	ps51Blocked := `{"tool_name":"powershell","powershell_51":true,"tool_input":{"command":"teamhub message ask-user --title \"Pick\" --questions '[{\"question\":\"Where?\"}]'"}}`
	if code := ShellTextHook(strings.NewReader(ps51Blocked), &stderr); code != 2 {
		t.Fatalf("ps51 blocked exit = %d, want 2", code)
	}
	if strings.TrimSpace(stderr.String()) != PowerShell51QuotesMessage {
		t.Fatalf("ps51 blocked stderr = %q, want %q", stderr.String(), PowerShell51QuotesMessage)
	}

	// PowerShell 5.1 allows clean commands and here-strings.
	for _, allowed := range []string{
		`{"tool_name":"powershell","powershell_51":true,"tool_input":{"command":"teamhub message send --content \"Done.\""}}`,
		`{"tool_name":"powershell","powershell_51":true,"tool_input":{"command":"@'\n[{\"question\":\"Where?\"}]\n'@ | teamhub message ask-user --title \"Pick\" --questions-file -"}}`,
	} {
		stderr.Reset()
		if code := ShellTextHook(strings.NewReader(allowed), &stderr); code != 0 || stderr.Len() != 0 {
			t.Errorf("ShellTextHook(%q) = %d with %q, want 0", allowed, code, stderr.String())
		}
	}

	// PowerShell 7 refuses POSIX heredocs but allows embedded double quotes.
	stderr.Reset()
	ps7Heredoc := `{"tool_name":"powershell","powershell_51":false,"tool_input":{"command":"teamhub message send --file - <<'EOF'\nHello\nEOF"}}`
	if code := ShellTextHook(strings.NewReader(ps7Heredoc), &stderr); code != 2 {
		t.Fatalf("ps7 heredoc exit = %d, want 2", code)
	}
	if strings.TrimSpace(stderr.String()) != PowerShellHeredocMessage {
		t.Fatalf("ps7 heredoc stderr = %q, want %q", stderr.String(), PowerShellHeredocMessage)
	}

	stderr.Reset()
	ps7Quotes := `{"tool_name":"powershell","powershell_51":false,"tool_input":{"command":"teamhub message ask-user --title \"Pick\" --questions '[{\"question\":\"Where?\"}]'"}}`
	if code := ShellTextHook(strings.NewReader(ps7Quotes), &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("ps7 quotes = %d with %q, want 0", code, stderr.String())
	}

	// Both PowerShell 7 and 5.1 refuse numeric dollar amounts and \$ in double quotes.
	for _, psDollar := range []string{
		`{"tool_name":"powershell","powershell_51":false,"tool_input":{"command":"teamhub message send --content \"ARR $6.4M\""}}`,
		`{"tool_name":"powershell","powershell_51":false,"tool_input":{"command":"teamhub message send --content \"\\$28,080\""}}`,
		`{"tool_name":"powershell","powershell_51":true,"tool_input":{"command":"teamhub message send --content \"ARR $6.4M\""}}`,
	} {
		stderr.Reset()
		if code := ShellTextHook(strings.NewReader(psDollar), &stderr); code != 2 {
			t.Errorf("ShellTextHook(%q) = %d, want 2", psDollar, code)
		}
		if strings.TrimSpace(stderr.String()) != PowerShellDollarMessage {
			t.Errorf("ShellTextHook(%q) stderr = %q, want PowerShellDollarMessage", psDollar, stderr.String())
		}
	}

	// Bash and omitted tool_name remain routed to POSIX ShellTextRewritten.
	for _, posix := range []string{
		`{"tool_name":"bash","tool_input":{"command":"teamhub message send --content \"$180\""}}`,
		`{"tool_name":"bash","tool_input":{"command":"teamhub.exe message send --content \"$180\""}}`,
		`{"tool_input":{"command":"teamhub message send --content \"$180\""}}`,
	} {
		stderr.Reset()
		if code := ShellTextHook(strings.NewReader(posix), &stderr); code != 2 {
			t.Errorf("ShellTextHook(%q) = %d, want 2", posix, code)
		}
		if strings.TrimSpace(stderr.String()) != ShellTextMessage {
			t.Errorf("ShellTextHook(%q) stderr = %q, want ShellTextMessage", posix, stderr.String())
		}
	}
}

func TestRewriteSimpleTeamHubSendPositive(t *testing.T) {
	cases := []struct {
		name     string
		command  string
		wantBody string
		wantArgs []string
	}{
		{
			name:     "positional dollar prices",
			command:  `teamhub message send --content "Quote: $180/store/month and $450/store"`,
			wantBody: "Quote: $180/store/month and $450/store",
			wantArgs: []string{"teamhub", "message", "send", "--file", "-"},
		},
		{
			name:     "markdown inline backticks",
			command:  "teamhub message send --content \"Run `npm test` before merging\"",
			wantBody: "Run `npm test` before merging",
			wantArgs: []string{"teamhub", "message", "send", "--file", "-"},
		},
		{
			name:     "mixed positional backticks and allowed escapes",
			command:  "teamhub message send --content \"Price $180, quote \\\"ok\\\", dollar \\$9, tick \\`raw\\`, code `go test ./...`\"",
			wantBody: "Price $180, quote \"ok\", dollar $9, tick `raw`, code `go test ./...`",
			wantArgs: []string{"teamhub", "message", "send", "--file", "-"},
		},
		{
			name:     "preserves allowlisted flags",
			command:  `teamhub message send --thread t1 --attach ./out.pdf --reply-to msg_1 --operation-id op_1 --continuing --json --content "Quote: $180"`,
			wantBody: "Quote: $180",
			wantArgs: []string{"teamhub", "message", "send", "--thread", "t1", "--attach", "./out.pdf", "--reply-to", "msg_1", "--operation-id", "op_1", "--continuing", "--json", "--file", "-"},
		},
		{
			name:     "preserves inline equals flags",
			command:  `teamhub message send --thread=t1 --attach="./my report.pdf" --reply-to=msg_1 --operation-id=op_1 --content "Total $250"`,
			wantBody: "Total $250",
			wantArgs: []string{"teamhub", "message", "send", "--thread=t1", `--attach="./my report.pdf"`, "--reply-to=msg_1", "--operation-id=op_1", "--file", "-"},
		},
		{
			name:     "absolute path and windows executable names",
			command:  `"/opt/Linger App/teamhub.exe" message send --content "Cost $99"`,
			wantBody: "Cost $99",
			wantArgs: []string{`"/opt/Linger App/teamhub.exe"`, "message", "send", "--file", "-"},
		},
		{
			name:     "multiline literal body without trailing newline",
			command:  "teamhub message send --content \"Line 1: $180\nLine 2: `ok`\"",
			wantBody: "Line 1: $180\nLine 2: `ok`",
			wantArgs: []string{"teamhub", "message", "send", "--file", "-"},
		},
		{
			name:     "multiline literal body with trailing newline",
			command:  "teamhub message send --content \"Line 1: $180\n\"",
			wantBody: "Line 1: $180\n",
			wantArgs: []string{"teamhub", "message", "send", "--file", "-"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rewritten, ok := RewriteSimpleTeamHubSend(tc.command)
			if !ok {
				t.Fatalf("RewriteSimpleTeamHubSend(%q) = false, want true", tc.command)
			}
			if ShellTextRewritten(rewritten) {
				t.Fatalf("rewritten command still flagged by ShellTextRewritten:\n%s", rewritten)
			}
			if !strings.Contains(rewritten, " <<'LINGER_MSG_") {
				t.Fatalf("rewritten command missing quoted LINGER_MSG_ heredoc:\n%s", rewritten)
			}
			parsed, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(rewritten), "")
			if err != nil {
				t.Fatalf("re-parse failed: %v\n%s", err, rewritten)
			}
			if len(parsed.Stmts) != 1 || len(parsed.Stmts[0].Redirs) != 1 || parsed.Stmts[0].Redirs[0].Op != syntax.Hdoc {
				t.Fatalf("unexpected AST for rewritten command:\n%s", rewritten)
			}
			call, ok := parsed.Stmts[0].Cmd.(*syntax.CallExpr)
			if !ok || len(call.Args) != len(tc.wantArgs) {
				t.Fatalf("arg count = %d, want %d\n%s", len(call.Args), len(tc.wantArgs), rewritten)
			}
			printer := syntax.NewPrinter()
			for i, wantArg := range tc.wantArgs {
				var buf bytes.Buffer
				if err := printer.Print(&buf, call.Args[i]); err != nil {
					t.Fatal(err)
				}
				if buf.String() != wantArg {
					t.Errorf("arg[%d] = %q, want %q", i, buf.String(), wantArg)
				}
			}
			hdoc := parsed.Stmts[0].Redirs[0].Hdoc
			if hdoc == nil || len(hdoc.Parts) != 1 {
				t.Fatalf("unexpected heredoc parts: %#v", hdoc)
			}
			lit, ok := hdoc.Parts[0].(*syntax.Lit)
			if !ok {
				t.Fatalf("heredoc part type = %T, want *syntax.Lit", hdoc.Parts[0])
			}
			wantHdoc := tc.wantBody
			if !strings.HasSuffix(wantHdoc, "\n") {
				wantHdoc += "\n"
			}
			if lit.Value != wantHdoc {
				t.Errorf("heredoc body = %q, want %q", lit.Value, wantHdoc)
			}
		})
	}
}

func TestRewriteSimpleTeamHubSendRejectsUnsafeOrUnsupported(t *testing.T) {
	rejected := []struct {
		name    string
		command string
	}{
		{"command substitution", `teamhub message send --content "Run $(whoami)"`},
		{"dollar price with command substitution", `teamhub message send --content "Price $180 $(whoami)"`},
		{"command substitution inside backticks", "teamhub message send --content \"Run `echo $(whoami)`\""},
		{"escaped quote inside backticks", "teamhub message send --content \"Run `grep \\\"foo\\\" file`\""},
		{"escaped dollar inside backticks", "teamhub message send --content \"Run `echo \\$HOME`\""},
		{"escaped backslash inside backticks", "teamhub message send --content \"Run `echo \\\\`\""},
		{"content disguised as thread value", `teamhub message send --thread --content "Quote: $180"`},
		{"content disguised as attach value", `teamhub message send --attach --content "Quote: $180"`},
		{"missing value for allowlisted flag", `teamhub message send --content "$180" --thread`},
		{"unknown flag rejected by allowlist", `teamhub message send --unknown foo --content "$180"`},
		{"unknown positional arg rejected by allowlist", `teamhub message send room:room_1 --content "$180"`},
		{"named variable", `teamhub message send --content "Home $HOME"`},
		{"dollar price with named variable", `teamhub message send --content "Price $180 in $HOME"`},
		{"positional zero", `teamhub message send --content "Script $0"`},
		{"braced positional", `teamhub message send --content "${1} items"`},
		{"special parameter status", `teamhub message send --content "Exit $? cost $1"`},
		{"special parameter pid", `teamhub message send --content "PID $$ cost $1"`},
		{"backslash n escape", `teamhub message send --content "Price $180\nLine 2"`},
		{"backslash t escape", `teamhub message send --content "Price $180\tCol 2"`},
		{"double backslash escape", `teamhub message send --content "Price \\$180"`},
		{"backslash newline continuation", "teamhub message send --content \"Price $180 \\\nLine 2\""},
		{"other backslash escape", `teamhub message send --content "Price $180\a"`},
		{"no rewriteable token", `teamhub message send --content "Done."`},
		{"already escaped dollar", `teamhub message send --content "Price \$180"`},
		{"chained with and", `echo ok && teamhub message send --content "$180"`},
		{"chained with semicolon", `echo ok; teamhub message send --content "$180"`},
		{"pipeline", `teamhub message send --content "$180" | cat`},
		{"negated", `! teamhub message send --content "$180"`},
		{"background", `teamhub message send --content "$180" &`},
		{"redirection", `teamhub message send --content "$180" > out.log`},
		{"env assignment", `FOO=1 teamhub message send --content "$180"`},
		{"conflicting --file", `teamhub message send --file body.txt --content "$180"`},
		{"conflicting --file=", `teamhub message send --file=body.txt --content "$180"`},
		{"conflicting --message", `teamhub message send --message '{}' --content "$180"`},
		{"conflicting --message=", `teamhub message send --message='{}' --content "$180"`},
		{"conflicting --message-file", `teamhub message send --message-file m.json --content "$180"`},
		{"conflicting --message-file=", `teamhub message send --message-file=m.json --content "$180"`},
		{"help flag", `teamhub message send --help --content "$180"`},
		{"short help flag", `teamhub message send -h --content "$180"`},
		{"schema flag", `teamhub message send --schema --content "$180"`},
		{"version flag", `teamhub message send --version --content "$180"`},
		{"content equals form", `teamhub message send --content="$180"`},
		{"end of options marker", `teamhub message send -- --content "$180"`},
		{"duplicate --content", `teamhub message send --content "$180" --content "$200"`},
		{"missing --content value", `teamhub message send --attach a.png --content`},
		{"bare content value", `teamhub message send --content Price:$5`},
		{"single quoted content value", `teamhub message send --content '$180'`},
		{"composite content word", `teamhub message send --content "a""$180"`},
		{"locale dollar double quote", `teamhub message send --content $"$180"`},
		{"expansion in other arg", `teamhub message send --thread "$THREAD" --content "$180"`},
		{"cmd subst in other arg", `teamhub message send --attach $(ls) --content "$180"`},
		{"ansi c single quote in other arg", `teamhub message send --attach $'a\nb' --content "$180"`},
		{"expansion in binary name", `"$BIN" message send --content "$180"`},
		{"non-send subcommand direct", `teamhub message direct --content "$180"`},
		{"non-send subcommand task", `teamhub task send --task-id t1 --message "$180"`},
		{"non-send subcommand handoff", `teamhub room handoff --content "$180"`},
		{"non-teamhub binary", `echo message send --content "$180"`},
		{"parse error", `teamhub message send --content "unterminated $1`},
		{"nul byte in body", "teamhub message send --content \"$180\x00\""},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := RewriteSimpleTeamHubSend(tc.command); ok || got != "" {
				t.Errorf("RewriteSimpleTeamHubSend(%q) = (%q, %v), want (\"\", false)", tc.command, got, ok)
			}
		})
	}
}

func TestShellTextHookWithIO(t *testing.T) {
	t.Run("rewrites simple send when opted in", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		input := `{"tool_name":"bash","rewrite_simple_send":true,"tool_input":{"command":"teamhub message send --content \"Quote: $180\""}}`
		if code := ShellTextHookWithIO(strings.NewReader(input), &stdout, &stderr); code != 0 {
			t.Fatalf("exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", stderr.String())
		}
		var out struct {
			RewrittenCommand string `json:"rewritten_command"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("invalid stdout json %q: %v", stdout.String(), err)
		}
		if !strings.Contains(out.RewrittenCommand, "--file - <<'LINGER_MSG_") || !strings.Contains(out.RewrittenCommand, "\nQuote: $180\n") {
			t.Fatalf("unexpected rewritten_command:\n%s", out.RewrittenCommand)
		}
		if ShellTextRewritten(out.RewrittenCommand) {
			t.Fatalf("rewritten_command still flagged:\n%s", out.RewrittenCommand)
		}
	})

	t.Run("falls back to refusal when rewrite is rejected", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		input := `{"tool_name":"bash","rewrite_simple_send":true,"tool_input":{"command":"cd /tmp && teamhub message send --content \"$180\""}}`
		if code := ShellTextHookWithIO(strings.NewReader(input), &stdout, &stderr); code != 2 {
			t.Fatalf("exit = %d, want 2", code)
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}
		if strings.TrimSpace(stderr.String()) != ShellTextMessage {
			t.Fatalf("stderr = %q, want ShellTextMessage", stderr.String())
		}
	})

	t.Run("does not rewrite when rewrite_simple_send is false or omitted", func(t *testing.T) {
		for _, input := range []string{
			`{"tool_name":"bash","tool_input":{"command":"teamhub message send --content \"$180\""}}`,
			`{"tool_name":"bash","rewrite_simple_send":false,"tool_input":{"command":"teamhub message send --content \"$180\""}}`,
		} {
			var stdout, stderr bytes.Buffer
			if code := ShellTextHookWithIO(strings.NewReader(input), &stdout, &stderr); code != 2 {
				t.Errorf("input %s: exit = %d, want 2", input, code)
			}
			if stdout.Len() != 0 {
				t.Errorf("input %s: stdout = %q, want empty", input, stdout.String())
			}
			if strings.TrimSpace(stderr.String()) != ShellTextMessage {
				t.Errorf("input %s: stderr = %q, want ShellTextMessage", input, stderr.String())
			}
		}
	})

	t.Run("never rewrites powershell even when rewrite_simple_send is true", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		input := `{"tool_name":"powershell","powershell_51":false,"rewrite_simple_send":true,"tool_input":{"command":"teamhub message send --content \"ARR $6.4M\""}}`
		if code := ShellTextHookWithIO(strings.NewReader(input), &stdout, &stderr); code != 2 {
			t.Fatalf("exit = %d, want 2", code)
		}
		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}
		if strings.TrimSpace(stderr.String()) != PowerShellDollarMessage {
			t.Fatalf("stderr = %q, want PowerShellDollarMessage", stderr.String())
		}
	})

	t.Run("passes clean command without stdout output", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		input := `{"tool_name":"bash","rewrite_simple_send":true,"tool_input":{"command":"teamhub message send --content \"Done.\""}}`
		if code := ShellTextHookWithIO(strings.NewReader(input), &stdout, &stderr); code != 0 || stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("got code=%d stdout=%q stderr=%q, want 0 and empty", code, stdout.String(), stderr.String())
		}
	})

	t.Run("ShellTextHook never rewrites even when rewrite_simple_send is true", func(t *testing.T) {
		var stderr bytes.Buffer
		input := `{"tool_name":"bash","rewrite_simple_send":true,"tool_input":{"command":"teamhub message send --content \"Quote: $180\""}}`
		if code := ShellTextHook(strings.NewReader(input), &stderr); code != 2 {
			t.Fatalf("ShellTextHook exit = %d, want 2", code)
		}
		if strings.TrimSpace(stderr.String()) != ShellTextMessage {
			t.Fatalf("stderr = %q, want ShellTextMessage", stderr.String())
		}
	})

	t.Run("ShellTextHookWithIO handles nil stdout and nil stderr safely", func(t *testing.T) {
		var stderr bytes.Buffer
		input := `{"tool_name":"bash","rewrite_simple_send":true,"tool_input":{"command":"teamhub message send --content \"Quote: $180\""}}`
		if code := ShellTextHookWithIO(strings.NewReader(input), nil, &stderr); code != 2 {
			t.Fatalf("nil stdout exit = %d, want 2", code)
		}
		if strings.TrimSpace(stderr.String()) != ShellTextMessage {
			t.Fatalf("nil stdout stderr = %q, want ShellTextMessage", stderr.String())
		}

		var stdout bytes.Buffer
		unrewriteable := `{"tool_name":"bash","rewrite_simple_send":true,"tool_input":{"command":"teamhub message send --thread --content \"Quote: $180\""}}`
		if code := ShellTextHookWithIO(strings.NewReader(unrewriteable), &stdout, nil); code != 2 {
			t.Fatalf("nil stderr exit = %d, want 2", code)
		}
		if stdout.Len() != 0 {
			t.Fatalf("nil stderr stdout = %q, want empty", stdout.String())
		}
	})
}
