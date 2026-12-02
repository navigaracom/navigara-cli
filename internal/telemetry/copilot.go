package telemetry

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// CopilotService is the OTLP service.name of GitHub Copilot CLI.
const CopilotService = "github-copilot"

// MissingCopilotTotals counts the model calls of a session that kept only totals at shutdown:
// Copilot CLI 1.0.60 and older write no per-call usage record.
const MissingCopilotTotals = "model calls with totals only"

// CopilotSessions lists the events.jsonl of each session under a Copilot home. A session folder
// without one has no history.
func CopilotSessions(home string) ([]string, error) {
	return filepath.Glob(filepath.Join(home, "session-state", "*", "events.jsonl"))
}

// CopilotSessionID is the session folder name, which Copilot sends live as gen_ai.conversation.id.
func CopilotSessionID(path string) string { return filepath.Base(filepath.Dir(path)) }

// CopilotInput is one Copilot CLI session on disk.
type CopilotInput struct {
	Path string
	// Commits lists the commits made in a working directory's repository in [from, to].
	Commits func(cwd string, from, to time.Time) []Commit
}

// copilotTypes are the record types BuildCopilot reads; other lines are skipped before decoding.
var copilotTypes = [][]byte{
	[]byte(`"session.usage_record"`), []byte(`"user.message"`), []byte(`"session.shutdown"`),
	[]byte(`"session.start"`), []byte(`"session.context_changed"`), []byte(`"session.usage_checkpoint"`),
	[]byte(`"tool.execution_start"`), []byte(`"tool.execution_complete"`), []byte(`"permission.completed"`),
	[]byte(`"skill.invoked"`), []byte(`"abort"`), []byte(`"subagent.started"`),
}

// BuildCopilot rebuilds what Copilot CLI sends live: one chat span per usage record, keyed by its call
// id, one prompt event per user message, keyed by its interactionId, and one execute_tool span per tool
// call, keyed by its toolCallId. Live, the permission answer and the skill arrive on records with no
// stable id; here they ride on the tool call, which a live copy replaces. Prompt text and tool
// arguments are never sent.
func BuildCopilot(in CopilotInput, ident Identity, repository func(cwd string) string) (*Session, error) {
	f, err := os.Open(in.Path)
	if err != nil {
		return nil, fmt.Errorf("open Copilot session %q: %w", in.Path, err)
	}
	defer f.Close()
	id := CopilotSessionID(in.Path)
	s := &Session{Source: "copilot", SessionID: id, Service: CopilotService, seen: newSeen(), commits: in.Commits,
		Common: map[string]any{"gen_ai.conversation.id": id}}
	for k, v := range ident.copilotAttributes() {
		s.Common[k] = v
	}
	sum := sha256.Sum256([]byte(id))
	b := &copilotBuild{s: s, traceID: hex.EncodeToString(sum[:16]), repository: repository,
		home: filepath.Dir(filepath.Dir(filepath.Dir(in.Path))), customAgents: map[string]string{},
		tools: map[string]*copilotTool{}, skillSources: map[string]string{}, lastCall: -1}
	records, totals := 0, 0
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 && copilotRecord(line) {
			var row copilotRow
			if json.Unmarshal(line, &row) != nil {
				s.miss("unreadable records")
			} else {
				switch row.Type {
				case "session.usage_record":
					records++
				case "session.shutdown":
					for _, m := range row.Data.ModelMetrics {
						// The count comes from the file: bound it so a corrupt value cannot overflow.
						totals += int(min(max(m.Requests.Count, 0), 1e6))
					}
				}
				b.read(row)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read Copilot session %q: %w", in.Path, err)
		}
	}
	if records == 0 && totals > 0 {
		if s.Missing == nil {
			s.Missing = map[string]int{}
		}
		s.Missing[MissingCopilotTotals] = totals
	}
	b.toolSpans()
	s.sortRecords()
	return s, nil
}

func copilotRecord(line []byte) bool {
	for _, t := range copilotTypes {
		if bytes.Contains(line, t) {
			return true
		}
	}
	return false
}

type copilotRow struct {
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Data      struct {
		InteractionID string `json:"interactionId"`
		TurnID        string `json:"turnId"`
		Usage         struct {
			Model     string `json:"model"`
			APICallID string `json:"apiCallId"`
			// Copilot 1.0.117 writes no apiCallId; its usageId is the call id the live span sends.
			Accounting struct {
				UsageID string `json:"usageId"`
			} `json:"accounting"`
			Initiator        string  `json:"initiator"`
			InputTokens      int64   `json:"inputTokens"`
			OutputTokens     int64   `json:"outputTokens"`
			CacheReadTokens  int64   `json:"cacheReadTokens"`
			CacheWriteTokens int64   `json:"cacheWriteTokens"`
			Duration         float64 `json:"duration"`
		} `json:"usage"`
		ModelMetrics map[string]struct {
			Requests struct {
				Count float64 `json:"count"`
			} `json:"requests"`
		} `json:"modelMetrics"`
		// session.start nests the context; session.context_changed is the context.
		Context *copilotContext `json:"context"`
		copilotContext
		TotalNanoAiu  float64         `json:"totalNanoAiu"`
		ToolCallID    string          `json:"toolCallId"`
		ToolName      string          `json:"toolName"`
		Arguments     json.RawMessage `json:"arguments"`
		MCPServerName string          `json:"mcpServerName"`
		MCPToolName   string          `json:"mcpToolName"`
		Success       *bool           `json:"success"`
		Shell         *struct {
			ExitCode *int `json:"exitCode"`
		} `json:"shellExecution"`
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
		// Result is the permission answer of permission.completed; tool.execution_complete has another shape.
		Result    json.RawMessage `json:"result"`
		Name      string          `json:"name"`
		Source    string          `json:"source"`
		AgentName string          `json:"agentName"`
	} `json:"data"`
}

type copilotContext struct {
	Cwd     string `json:"cwd"`
	GitRoot string `json:"gitRoot"`
	Branch  string `json:"branch"`
}

// copilotTool is one tool call, from its start to its result.
type copilotTool struct {
	id, name, cwd, command, mcpServer, mcpTool, skill, permission, subagent string
	start, end                                                              time.Time
	done, success                                                           bool
	exitCode                                                                *int
	errorCode                                                               string
}

type copilotBuild struct {
	s          *Session
	traceID    string
	repository func(cwd string) string
	cwd        string
	gitRoot    string
	branch     string
	// home is the Copilot home; customAgents caches the custom agent list per repository root.
	home         string
	customAgents map[string]string
	tools        map[string]*copilotTool
	order        []string
	// skillSources is each skill's source tier, from skill.invoked.
	skillSources map[string]string
	aborts       []time.Time
	// lastCall is the span index of the latest model call; credits go on the last call of a prompt.
	lastCall      int
	nanoAiu       float64
	pendingNano   float64
	repositorySet bool
	// messages counts the person's messages per interaction; a sub-agent's task message has a source.
	messages map[string]int
}

func (b *copilotBuild) read(row copilotRow) {
	d := row.Data
	switch row.Type {
	case "session.start":
		if d.Context != nil {
			b.context(*d.Context)
		}
	case "session.context_changed":
		b.context(d.copilotContext)
	case "user.message":
		// Live sends no user.message for a sub-agent's task, so neither does backfill.
		if d.Source != "" {
			break
		}
		position := 0
		if d.InteractionID != "" {
			if b.messages == nil {
				b.messages = map[string]int{}
			}
			position = b.messages[d.InteractionID]
			b.messages[d.InteractionID]++
		}
		b.s.copilotPrompt(row, b.branch, b.customAgentNames(), position)
	case "session.usage_record":
		if b.s.copilotCall(b.traceID, row) {
			b.lastCall = len(b.s.Spans) - 1
		}
	case "session.usage_checkpoint":
		b.checkpoint(d.TotalNanoAiu)
	case "tool.execution_start":
		if d.ToolCallID == "" {
			return
		}
		tool := b.tool(d.ToolCallID)
		tool.name, tool.start, tool.cwd = d.ToolName, row.Timestamp, b.cwd
		tool.mcpServer, tool.mcpTool = d.MCPServerName, d.MCPToolName
		var args struct {
			Command any `json:"command"`
			Skill   any `json:"skill"`
		}
		_ = json.Unmarshal(d.Arguments, &args)
		tool.command, _ = args.Command.(string)
		tool.skill, _ = args.Skill.(string)
	case "tool.execution_complete":
		if d.ToolCallID == "" {
			return
		}
		tool := b.tool(d.ToolCallID)
		tool.done, tool.end = true, row.Timestamp
		tool.success = d.Success != nil && *d.Success
		if d.Shell != nil {
			tool.exitCode = d.Shell.ExitCode
		}
		if d.Error != nil {
			tool.errorCode = d.Error.Code
		}
	case "permission.completed":
		var result struct {
			Kind string `json:"kind"`
		}
		if d.ToolCallID != "" && json.Unmarshal(d.Result, &result) == nil {
			b.tool(d.ToolCallID).permission = result.Kind
		}
	case "skill.invoked":
		if d.Name != "" {
			b.skillSources[d.Name] = d.Source
		}
	case "abort":
		b.aborts = append(b.aborts, row.Timestamp)
	case "subagent.started":
		if d.ToolCallID != "" {
			b.tool(d.ToolCallID).subagent = d.AgentName
		}
	}
}

func (b *copilotBuild) context(c copilotContext) {
	b.cwd, b.gitRoot, b.branch = cmp.Or(c.Cwd, b.cwd), cmp.Or(c.GitRoot, b.gitRoot), cmp.Or(c.Branch, b.branch)
	// shortcut: one repository per session, from its first working directory, as for Claude Code.
	if !b.repositorySet && b.cwd != "" && b.repository != nil {
		b.repositorySet = true
		if url := b.repository(b.cwd); url != "" {
			b.s.Common["vcs.repository.url.full"] = url
		}
	}
}

// customAgentNames is the JSON list live Copilot sends as github.copilot.context.custom_agent_names: the agent
// files of the repository and of the Copilot home, named by file. Empty when there are none.
// shortcut: organization and enterprise agents are not on disk, so backfill counts them as built-in.
func (b *copilotBuild) customAgentNames() string {
	if list, ok := b.customAgents[b.gitRoot]; ok {
		return list
	}
	dirs := []string{filepath.Join(b.home, "agents")}
	if b.gitRoot != "" {
		dirs = append(dirs, filepath.Join(b.gitRoot, ".github", "agents"))
	}
	var names []string
	for _, dir := range dirs {
		files, _ := filepath.Glob(filepath.Join(dir, "*.md"))
		for _, file := range files {
			name := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(file), ".md"), ".agent")
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	list := ""
	if len(names) > 0 {
		encoded, _ := json.Marshal(names)
		list = string(encoded)
	}
	b.customAgents[b.gitRoot] = list
	return list
}

func (b *copilotBuild) tool(id string) *copilotTool {
	tool, ok := b.tools[id]
	if !ok {
		tool = &copilotTool{id: id}
		b.tools[id] = tool
		b.order = append(b.order, id)
	}
	return tool
}

// checkpoint puts the AI credits since the last checkpoint on the latest model call. Copilot keeps
// a running total per session, also across a resume, and writes it after each prompt.
func (b *copilotBuild) checkpoint(total float64) {
	if total < b.nanoAiu {
		b.nanoAiu = 0
	}
	b.pendingNano += total - b.nanoAiu
	b.nanoAiu = total
	if b.lastCall < 0 || b.pendingNano <= 0 {
		return
	}
	b.s.Spans[b.lastCall].Attrs["github.copilot.nano_aiu"] = b.pendingNano
	b.pendingNano, b.lastCall = 0, -1
}

// copilotErrorTypes are the error.type values live Copilot sends for a local error code.
var copilotErrorTypes = map[string]string{"failure": "ToolError"}

func (b *copilotBuild) toolSpans() {
	for _, id := range b.order {
		tool := b.tools[id]
		if tool.name == "" || tool.start.IsZero() {
			b.s.miss("tool results without a start")
			continue
		}
		cancelled := !tool.done && (tool.permission == "cancelled" || b.abortedAfter(tool.start))
		if !tool.done && !cancelled {
			b.s.miss("tool calls without a result")
			continue
		}
		attrs := map[string]any{"gen_ai.operation.name": "execute_tool", "gen_ai.tool.name": tool.name, "gen_ai.tool.call.id": id}
		end := tool.end
		switch {
		case cancelled:
			attrs["error.type"], end = "cancelled", tool.start
		case tool.errorCode != "":
			attrs["error.type"] = cmp.Or(copilotErrorTypes[tool.errorCode], tool.errorCode)
		}
		if tool.exitCode != nil {
			attrs["process.exit.code"] = *tool.exitCode
		}
		if tool.mcpServer != "" {
			attrs["github.copilot.tool.parameters.mcp_server_name"] = tool.mcpServer
			attrs["github.copilot.tool.parameters.mcp_tool_name"] = tool.mcpTool
		}
		if strings.HasPrefix(tool.permission, "approved") || strings.HasPrefix(tool.permission, "denied") {
			attrs["github.copilot.permission.result"] = tool.permission
		}
		if tool.name == "skill" && tool.skill != "" {
			attrs["gen_ai.skill.name"] = tool.skill
			if source := b.skillSources[tool.skill]; source != "" {
				attrs["github.copilot.skill.source"] = source
			}
		}
		// Live names the sub-agent on the task call that starts it; vision keys the sub-agent on that call.
		if tool.subagent != "" {
			attrs["gen_ai.transfer.target.name"] = tool.subagent
		}
		if sha := b.commit(tool); sha != "" {
			attrs["vcs.ref.head.revision"] = sha
		}
		sum := sha256.Sum256([]byte(id))
		b.s.Spans = append(b.s.Spans, Span{Name: "execute_tool " + tool.name, Start: tool.start, End: end,
			TraceID: b.traceID, SpanID: hex.EncodeToString(sum[:8]), Attrs: attrs, Failed: cancelled || !tool.success})
		if end.After(b.s.End) {
			b.s.End = end
		}
	}
}

func (b *copilotBuild) abortedAfter(start time.Time) bool {
	for _, at := range b.aborts {
		if !at.Before(start) {
			return true
		}
	}
	return false
}

// commit is the commit a successful shell call made, matched as Claude Code's backfill matches it.
func (b *copilotBuild) commit(tool *copilotTool) string {
	if b.s.commits == nil || tool.name != "bash" || !tool.success || tool.command == "" {
		return ""
	}
	revision := ""
	calls := commitCalls(tool.cwd, tool.command)
	for i, call := range calls {
		sha := b.s.claimCommit(b.s.commits(call.dir, tool.start.Add(-time.Second), tool.end.Add(time.Second)), call)
		if i == len(calls)-1 {
			revision = sha
		}
	}
	return revision
}

// copilotCall adds the chat span of a usage record; false when the record has no call id.
func (s *Session) copilotCall(traceID string, row copilotRow) bool {
	u := row.Data.Usage
	callID := cmp.Or(u.APICallID, u.Accounting.UsageID)
	// Without the call id the span cannot meet its live copy, so it would count twice.
	if callID == "" || row.Timestamp.IsZero() {
		s.miss("usage records without a call id")
		return false
	}
	attrs := map[string]any{
		"gen_ai.operation.name": "chat", "gen_ai.response.id": callID,
		"gen_ai.request.model": u.Model, "gen_ai.response.model": u.Model,
		"gen_ai.usage.input_tokens": u.InputTokens, "gen_ai.usage.output_tokens": u.OutputTokens,
	}
	if u.CacheReadTokens > 0 {
		attrs["gen_ai.usage.cache_read.input_tokens"] = u.CacheReadTokens
	}
	if u.CacheWriteTokens > 0 {
		attrs["gen_ai.usage.cache_write.input_tokens"] = u.CacheWriteTokens
	}
	if u.Initiator != "" {
		attrs["github.copilot.initiator"] = u.Initiator
	}
	sum := sha256.Sum256([]byte(callID))
	// The record is written when the call ends.
	start := row.Timestamp.Add(-time.Duration(u.Duration * float64(time.Millisecond)))
	s.Spans = append(s.Spans, Span{Name: "chat " + u.Model, Start: start, End: row.Timestamp,
		TraceID: traceID, SpanID: hex.EncodeToString(sum[:8]), Attrs: attrs})
	if row.Timestamp.After(s.End) {
		s.End = row.Timestamp
	}
	return true
}

// copilotPrompt sends a message's position in its interaction, as live keys a mid-turn message by it; turnId is
// the agent loop's step, which two messages can share.
func (s *Session) copilotPrompt(row copilotRow, branch, customAgents string, position int) {
	if row.Data.InteractionID == "" || row.Timestamp.IsZero() {
		s.miss("user messages without an interaction id")
		return
	}
	attrs := map[string]any{
		"github.copilot.user.message.interaction_id": row.Data.InteractionID,
		"github.copilot.user.message.source":         "user",
	}
	if row.Data.TurnID != "" {
		attrs["github.copilot.user.message.turn_id"] = row.Data.TurnID
	}
	if position > 0 {
		attrs["navigara.message_index"] = position
	}
	if branch != "" {
		attrs["github.copilot.git.branch"] = branch
	}
	if customAgents != "" {
		attrs["github.copilot.context.custom_agent_names"] = customAgents
	}
	s.event("github.copilot.user.message", row.Timestamp, attrs)
}
