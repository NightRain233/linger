package permission

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// ShellTextMessage refuses a TeamHub command whose text the shell would
// rewrite before the CLI reads it.
const ShellTextMessage = "Not run: the shell would change this teamhub command's text before teamhub reads it. " +
	"In double quotes, an unquoted heredoc, or a bare word, $1 to $9 become empty, so \"$180\" arrives as \"80\", " +
	"and text in backticks runs as a command. Pass the text on stdin through the command's --file - " +
	"(or --requirement-file -, --message-file -, --prompt-file -) with a quoted heredoc, which keeps every character:\n" +
	"teamhub message send --file - <<'EOF'\nThe quote is $180/store; run `npm test` first.\nEOF\n" +
	"Put a short value such as a title in single quotes instead."

// ShellTextRewritten reports whether a POSIX shell command runs teamhub with
// text the shell rewrites before teamhub reads it: a positional parameter,
// such as the $1 of "$180", or a backquoted command, in an argument, a
// heredoc or here-string of the command, or in a pipeline stage that feeds
// it. An Agent's shell has no positional parameters and means backquoted
// text as Markdown, so either is a mistake there. Inside a function the
// parameters are its arguments, so functions are not checked. A command the
// parser cannot read is not judged.
func ShellTextRewritten(command string) bool {
	if !strings.Contains(strings.ToLower(command), "teamhub") || !strings.ContainsAny(command, "$`") {
		return false
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		return false
	}
	rewritten := false
	syntax.Walk(file, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.FuncDecl:
			return false
		case *syntax.BinaryCmd:
			if node.Op == syntax.Pipe || node.Op == syntax.PipeAll {
				stages := pipelineStages(node, nil)
				for _, stage := range stages {
					if runsTeamHub(stage) {
						for _, each := range stages {
							rewritten = rewritten || stageRewritten(each)
						}
						break
					}
				}
			}
		case *syntax.Stmt:
			rewritten = rewritten || runsTeamHub(node) && stageRewritten(node)
		}
		return !rewritten
	})
	return rewritten
}

// pipelineStages lists the statements of a pipeline in order.
func pipelineStages(command *syntax.BinaryCmd, stages []*syntax.Stmt) []*syntax.Stmt {
	for _, side := range []*syntax.Stmt{command.X, command.Y} {
		if inner, ok := side.Cmd.(*syntax.BinaryCmd); ok && (inner.Op == syntax.Pipe || inner.Op == syntax.PipeAll) {
			stages = pipelineStages(inner, stages)
		} else {
			stages = append(stages, side)
		}
	}
	return stages
}

func runsTeamHub(stmt *syntax.Stmt) bool {
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return false
	}
	base := path.Base(strings.ReplaceAll(call.Args[0].Lit(), `\`, "/"))
	return isBarePowerShellTeamHub(base)
}

// stageRewritten reports a rewrite in a simple command's arguments or in the
// heredocs and here-strings that feed it.
func stageRewritten(stmt *syntax.Stmt) bool {
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok {
		return false
	}
	nodes := make([]syntax.Node, 0, len(call.Args)+len(stmt.Redirs))
	for _, arg := range call.Args[1:] {
		nodes = append(nodes, arg)
	}
	for _, redirect := range stmt.Redirs {
		if redirect.Hdoc != nil {
			nodes = append(nodes, redirect.Hdoc)
		} else if redirect.Op == syntax.WordHdoc {
			nodes = append(nodes, redirect.Word)
		}
	}
	rewritten := false
	for _, node := range nodes {
		syntax.Walk(node, func(node syntax.Node) bool {
			switch node := node.(type) {
			case *syntax.ParamExp:
				rewritten = rewritten || node.Param != nil && positional(node.Param.Value)
			case *syntax.CmdSubst:
				rewritten = rewritten || node.Backquotes
			}
			return !rewritten
		})
	}
	return rewritten
}

func positional(name string) bool {
	return name != "" && strings.Trim(name, "0123456789") == ""
}

// RewriteSimpleTeamHubSend rewrites a single, expansion-free
// `teamhub message send --content "..."` command whose double-quoted body
// contains shell-rewritten positional parameters ($1..$9) or Markdown inline
// backticks into the equivalent `--file - <<'LINGER_MSG_...'` quoted heredoc.
// It fails closed ("", false) on any ambiguity, unsupported escape sequence,
// variable or command expansion, redirection, pipeline, or conflicting flag.
func RewriteSimpleTeamHubSend(command string) (string, bool) {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) != 1 {
		return "", false
	}
	stmt := file.Stmts[0]
	if stmt.Negated || stmt.Background || stmt.Coprocess || stmt.Disown || len(stmt.Redirs) != 0 {
		return "", false
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) != 0 || len(call.Args) < 5 {
		return "", false
	}
	prog, ok := evalExpansionFreeWord(call.Args[0])
	if !ok {
		return "", false
	}
	base := path.Base(strings.ReplaceAll(prog, `\`, "/"))
	if !isBarePowerShellTeamHub(base) {
		return "", false
	}
	sub1, ok := evalExpansionFreeWord(call.Args[1])
	if !ok || sub1 != "message" {
		return "", false
	}
	sub2, ok := evalExpansionFreeWord(call.Args[2])
	if !ok || sub2 != "send" {
		return "", false
	}

	contentIndex := -1
	for i := 3; i < len(call.Args); i++ {
		val, ok := evalExpansionFreeWord(call.Args[i])
		if !ok {
			return "", false
		}
		switch val {
		case "--content":
			if contentIndex >= 0 || i+1 >= len(call.Args) {
				return "", false
			}
			contentIndex = i
			i++
		case "--thread", "--attach", "--reply-to", "--operation-id":
			if i+1 >= len(call.Args) {
				return "", false
			}
			if _, ok := evalExpansionFreeWord(call.Args[i+1]); !ok {
				return "", false
			}
			i++
		case "--continuing", "--json":
		default:
			if !isAllowedTeamHubSendInlineFlag(val) {
				return "", false
			}
		}
	}
	if contentIndex < 0 {
		return "", false
	}

	valWord := call.Args[contentIndex+1]
	if len(valWord.Parts) != 1 {
		return "", false
	}
	dq, ok := valWord.Parts[0].(*syntax.DblQuoted)
	if !ok || dq.Dollar {
		return "", false
	}

	var body strings.Builder
	hadRewriteable := false
	for _, part := range dq.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			start, end := p.Pos().Offset(), p.End().Offset()
			if end < start || end > uint(len(command)) {
				return "", false
			}
			// Bail out if the parser stripped a backslash-newline continuation.
			if raw := command[start:end]; raw != p.Value {
				return "", false
			}
			for j := 0; j < len(p.Value); j++ {
				if p.Value[j] != '\\' {
					body.WriteByte(p.Value[j])
					continue
				}
				if j+1 >= len(p.Value) {
					return "", false
				}
				switch p.Value[j+1] {
				case '"', '$', '`':
					body.WriteByte(p.Value[j+1])
					j++
				default:
					return "", false
				}
			}
		case *syntax.ParamExp:
			if !p.Short || p.Param == nil || len(p.Param.Value) != 1 ||
				p.Param.Value[0] < '1' || p.Param.Value[0] > '9' ||
				p.Excl || p.Length || p.Width || p.IsSet ||
				p.Flags != nil || p.NestedParam != nil ||
				p.Index != nil || len(p.Modifiers) != 0 ||
				p.Slice != nil || p.Repl != nil || p.Exp != nil || p.Names != 0 {
				return "", false
			}
			body.WriteByte('$')
			body.WriteString(p.Param.Value)
			hadRewriteable = true
		case *syntax.CmdSubst:
			if !p.Backquotes || p.TempFile || p.ReplyVar {
				return "", false
			}
			start, end := p.Pos().Offset(), p.End().Offset()
			if end <= start || end > uint(len(command)) {
				return "", false
			}
			raw := command[start:end]
			if len(raw) < 2 || raw[0] != '`' || raw[len(raw)-1] != '`' {
				return "", false
			}
			if strings.Contains(raw, "$(") || strings.ContainsRune(raw, '\\') || strings.ContainsRune(raw, 0) {
				return "", false
			}
			body.WriteString(raw)
			hadRewriteable = true
		default:
			return "", false
		}
	}

	bodyStr := body.String()
	if !hadRewriteable || len(bodyStr) == 0 || strings.ContainsRune(bodyStr, 0) {
		return "", false
	}

	delim, ok := randomHeredocDelimiter(bodyStr)
	if !ok {
		return "", false
	}

	printer := syntax.NewPrinter()
	rebuiltArgs := make([]string, 0, len(call.Args))
	var argBuf bytes.Buffer
	for i := 0; i < len(call.Args); i++ {
		if i == contentIndex {
			rebuiltArgs = append(rebuiltArgs, "--file", "-")
			i++
			continue
		}
		argBuf.Reset()
		if err := printer.Print(&argBuf, call.Args[i]); err != nil {
			return "", false
		}
		rebuiltArgs = append(rebuiltArgs, argBuf.String())
	}

	var out strings.Builder
	out.WriteString(strings.Join(rebuiltArgs, " "))
	out.WriteString(" <<'")
	out.WriteString(delim)
	out.WriteString("'\n")
	out.WriteString(bodyStr)
	if !strings.HasSuffix(bodyStr, "\n") {
		out.WriteByte('\n')
	}
	out.WriteString(delim)
	rewritten := out.String()

	if ShellTextRewritten(rewritten) {
		return "", false
	}
	parsed, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(rewritten), "")
	if err != nil || len(parsed.Stmts) != 1 {
		return "", false
	}
	parsedStmt := parsed.Stmts[0]
	if parsedStmt.Negated || parsedStmt.Background || parsedStmt.Coprocess || parsedStmt.Disown {
		return "", false
	}
	if _, ok := parsedStmt.Cmd.(*syntax.CallExpr); !ok {
		return "", false
	}
	if len(parsedStmt.Redirs) != 1 || parsedStmt.Redirs[0].Op != syntax.Hdoc || parsedStmt.Redirs[0].Hdoc == nil {
		return "", false
	}
	return rewritten, true
}

func evalExpansionFreeWord(word *syntax.Word) (string, bool) {
	if word == nil || len(word.Parts) == 0 {
		return "", false
	}
	var b strings.Builder
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			for i := 0; i < len(p.Value); i++ {
				if p.Value[i] == '\\' {
					if i+1 >= len(p.Value) {
						return "", false
					}
					i++
					b.WriteByte(p.Value[i])
					continue
				}
				b.WriteByte(p.Value[i])
			}
		case *syntax.SglQuoted:
			if p.Dollar {
				return "", false
			}
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			if p.Dollar {
				return "", false
			}
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return "", false
				}
				for i := 0; i < len(lit.Value); i++ {
					if lit.Value[i] == '\\' && i+1 < len(lit.Value) {
						switch lit.Value[i+1] {
						case '"', '\\', '$', '`':
							b.WriteByte(lit.Value[i+1])
							i++
							continue
						}
					}
					b.WriteByte(lit.Value[i])
				}
			}
		default:
			return "", false
		}
	}
	return b.String(), true
}

func isAllowedTeamHubSendInlineFlag(arg string) bool {
	for _, prefix := range []string{"--thread=", "--attach=", "--reply-to=", "--operation-id="} {
		if strings.HasPrefix(arg, prefix) {
			return true
		}
	}
	return false
}

func randomHeredocDelimiter(body string) (string, bool) {
	var raw [8]byte
	for range 8 {
		if _, err := rand.Read(raw[:]); err != nil {
			return "", false
		}
		delim := "LINGER_MSG_" + hex.EncodeToString(raw[:])
		if !strings.Contains(body, delim) {
			return delim, true
		}
	}
	return "", false
}

// ShellTextHook is the shell-text-hook command, Codex's PreToolUse hook for
// shell commands and the check behind the Pi extension for both POSIX bash and
// Windows PowerShell calls. It reads the hook input on stdin and refuses a
// corrupted TeamHub command by exiting 2 with the reason on stderr. Any other
// input passes.
func ShellTextHook(stdin io.Reader, stderr io.Writer) int {
	return shellTextHook(stdin, nil, stderr, false)
}

// ShellTextHookWithIO runs shell-text-hook with explicit stdout and stderr
// streams. When stdout is non-nil and rewrite_simple_send is set on a flagged
// POSIX command, it attempts RewriteSimpleTeamHubSend and writes
// {"rewritten_command": ...} to stdout with exit code 0 on success; otherwise
// it keeps ShellTextHook's refusal behavior.
func ShellTextHookWithIO(stdin io.Reader, stdout, stderr io.Writer) int {
	return shellTextHook(stdin, stdout, stderr, stdout != nil)
}

func shellTextHook(stdin io.Reader, stdout, stderr io.Writer, allowRewrite bool) int {
	if stdin == nil {
		return 0
	}
	if stderr == nil {
		stderr = io.Discard
	}
	var input struct {
		ToolName          string `json:"tool_name"`
		PowerShell51      bool   `json:"powershell_51"`
		RewriteSimpleSend bool   `json:"rewrite_simple_send"`
		ToolInput         struct {
			Command string `json:"command"`
		} `json:"tool_input"`
	}
	if json.NewDecoder(io.LimitReader(stdin, maxHookEventBytes)).Decode(&input) != nil {
		return 0
	}
	if strings.EqualFold(input.ToolName, "powershell") {
		if msg := PowerShellTextProblem(input.ToolInput.Command, input.PowerShell51); msg != "" {
			_, _ = fmt.Fprintln(stderr, msg)
			return 2
		}
		return 0
	}
	if ShellTextRewritten(input.ToolInput.Command) {
		if allowRewrite && stdout != nil && input.RewriteSimpleSend {
			if rewritten, ok := RewriteSimpleTeamHubSend(input.ToolInput.Command); ok {
				enc := json.NewEncoder(stdout)
				enc.SetEscapeHTML(false)
				if err := enc.Encode(struct {
					RewrittenCommand string `json:"rewritten_command"`
				}{RewrittenCommand: rewritten}); err == nil {
					return 0
				}
			}
		}
		_, _ = fmt.Fprintln(stderr, ShellTextMessage)
		return 2
	}
	return 0
}

// ShellTextHookTimeout is Codex's limit, in seconds, for one shell-text-hook
// run. Codex runs the shell command when the hook times out.
const ShellTextHookTimeout = 10

// CodexShellTextHooks is the Codex PreToolUse configuration that runs the
// Daemon's own executable as shell-text-hook for every shell command.
func CodexShellTextHooks(daemonExecutable string) []any {
	return []any{map[string]any{"matcher": "^Bash$", "hooks": []any{map[string]any{
		"type":    "command",
		"command": shellQuote(daemonExecutable) + " shell-text-hook",
		"timeout": ShellTextHookTimeout,
	}}}}
}
