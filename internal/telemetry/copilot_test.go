package telemetry

import (
	"cmp"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func copilotUsage(at, callID, model string, input, output, cacheRead, cacheWrite int, duration float64) map[string]any {
	return map[string]any{"type": "session.usage_record", "timestamp": at, "data": map[string]any{"usage": map[string]any{
		"model": model, "apiCallId": callID, "initiator": "user", "inputTokens": input, "outputTokens": output,
		"cacheReadTokens": cacheRead, "cacheWriteTokens": cacheWrite, "duration": duration, "cost": 0.33}}}
}

func TestBuildCopilot(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "session-state", "s-1", "events.jsonl")
	writeLines(t, path,
		map[string]any{"type": "session.start", "timestamp": "2026-11-02T12:48:14Z", "data": map[string]any{"copilotVersion": "1.0.105"}},
		map[string]any{"type": "user.message", "timestamp": "2026-11-02T12:48:16Z", "data": map[string]any{
			"content": "secret prompt", "interactionId": "i-1", "turnId": "0"}},
		copilotUsage("2026-11-02T12:48:18Z", "msg_2", "gpt-6", 500, 20, 400, 0, 500),
		copilotUsage("2026-11-02T12:48:17Z", "msg_1", "claude-haiku-4.5", 18010, 42, 0, 18000, 1161),
		copilotUsage("2026-11-02T12:48:19Z", "", "gpt-6", 1, 1, 0, 0, 1),
		// Copilot 1.0.117: no apiCallId, the call id is the usageId.
		map[string]any{"type": "session.usage_record", "timestamp": "2026-11-02T12:48:20Z", "data": map[string]any{
			"apiCallIdFromUsageId": true, "usage": map[string]any{
				"accounting": map[string]any{"sourceSessionId": "s-1", "sequence": 3, "usageId": "usage-3"},
				"model":      "gpt-6", "initiator": "agent", "inputTokens": 30, "outputTokens": 3, "duration": 10}}},
		map[string]any{"type": "session.usage_record", "timestamp": "not a time"},
		// Totals at shutdown are not counted missing when per-call records exist.
		map[string]any{"type": "session.shutdown", "timestamp": "2026-11-02T12:49:00Z", "data": map[string]any{
			"modelMetrics": map[string]any{"gpt-6": map[string]any{"requests": map[string]any{"count": 3}}}}},
	)
	writeLines(t, filepath.Join(home, "session-state", "old", "events.jsonl"),
		map[string]any{"type": "user.message", "timestamp": "2026-06-01T10:00:00Z", "data": map[string]any{"interactionId": "i-old"}},
		map[string]any{"type": "session.shutdown", "timestamp": "2026-06-01T10:01:00Z", "data": map[string]any{
			"modelMetrics": map[string]any{"claude-haiku-4.5": map[string]any{"requests": map[string]any{"count": 2}}}}},
	)
	writeLines(t, filepath.Join(home, "session-state", "no-history", "workspace.yaml"))

	paths, err := CopilotSessions(home)
	if err != nil || len(paths) != 2 || CopilotSessionID(paths[1]) != "s-1" {
		t.Fatalf("sessions = %v, %v; want old and s-1", paths, err)
	}
	s, err := BuildCopilot(CopilotInput{Path: path}, Identity{CopilotEmail: "dev@example.com"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Spans) != 3 || s.Spans[2].Attrs["gen_ai.response.id"] != "usage-3" || s.Spans[2].SpanID == s.Spans[1].SpanID || len(s.Events) != 1 || s.Missing["usage records without a call id"] != 1 || s.Missing["unreadable records"] != 1 || len(s.Missing) != 2 {
		t.Fatalf("spans %d, events %d, missing %v", len(s.Spans), len(s.Events), s.Missing)
	}
	call := s.Spans[0]
	if call.Name != "chat claude-haiku-4.5" || call.Attrs["gen_ai.response.id"] != "msg_1" ||
		!call.End.Equal(time.Date(2026, 11, 2, 12, 48, 17, 0, time.UTC)) || call.End.Sub(call.Start) != 1161*time.Millisecond {
		t.Fatalf("first span = %+v; want msg_1 sorted first, ending at its record", call)
	}
	if _, ok := call.Attrs["gen_ai.usage.cache_read.input_tokens"]; ok || call.Attrs["gen_ai.usage.cache_write.input_tokens"] != int64(18000) {
		t.Fatalf("cache attributes = %v; zero is left out", call.Attrs)
	}
	if s.Spans[1].TraceID != call.TraceID || s.Spans[1].SpanID == call.SpanID || len(call.TraceID) != 32 || len(call.SpanID) != 16 {
		t.Fatalf("ids = %s/%s and %s/%s; one trace per session, one span per call", call.TraceID, call.SpanID, s.Spans[1].TraceID, s.Spans[1].SpanID)
	}
	prompt := s.Events[0]
	if prompt.Name != "github.copilot.user.message" || prompt.Attrs["github.copilot.user.message.interaction_id"] != "i-1" || len(prompt.Attrs) != 3 {
		t.Fatalf("prompt = %+v; want its interaction id and no text", prompt)
	}

	old, err := BuildCopilot(CopilotInput{Path: paths[0]}, Identity{}, nil)
	if err != nil || len(old.Spans) != 0 || len(old.Events) != 1 || old.Missing[MissingCopilotTotals] != 2 {
		t.Fatalf("old session = %+v, %v; totals are missing, the prompt is kept", old, err)
	}

	var bodies []Body
	if err := Encode(s, func(b Body) error { bodies = append(bodies, b); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 || bodies[0].Path != "/v1/logs" || bodies[1].Path != "/v1/traces" {
		t.Fatalf("bodies = %v; want logs then traces", bodies)
	}
	var traces struct {
		ResourceSpans []struct {
			Resource struct {
				Attributes []keyValue `json:"attributes"`
			} `json:"resource"`
			ScopeSpans []struct {
				Spans []struct {
					Name       string     `json:"name"`
					Kind       int        `json:"kind"`
					Attributes []keyValue `json:"attributes"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal(bodies[1].Data, &traces); err != nil {
		t.Fatal(err)
	}
	rs := traces.ResourceSpans[0]
	span := rs.ScopeSpans[0].Spans[0]
	attrs := map[string]string{}
	for _, kv := range span.Attributes {
		if kv.Value.String != nil {
			attrs[kv.Key] = *kv.Value.String
		}
	}
	if *rs.Resource.Attributes[1].Value.String != CopilotService || span.Kind != spanKindClient ||
		attrs["enduser.id"] != "dev@example.com" || attrs["gen_ai.conversation.id"] != "s-1" {
		t.Fatalf("resource %v, span %+v; want the live Copilot shape", rs.Resource.Attributes, span)
	}
	var logs map[string]any
	if err := json.Unmarshal(bodies[0].Data, &logs); err != nil {
		t.Fatal(err)
	}
	record := logs["resourceLogs"].([]any)[0].(map[string]any)["scopeLogs"].([]any)[0].(map[string]any)["logRecords"].([]any)[0].(map[string]any)
	if record["eventName"] != "github.copilot.user.message" {
		t.Fatalf("event name = %v; Copilot names carry no claude_code. prefix", record["eventName"])
	}

	b := NewBatcher(func(Body) error { return nil })
	if err := b.Add(bodies[1]); err != nil {
		t.Fatalf("batcher rejects traces: %v", err)
	}
}

// turnId is the agent loop's step, so two messages sent during one model call share it; the position tells them apart.
func TestBuildCopilotMidTurnMessagePosition(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session-state", "s-1", "events.jsonl")
	message := func(at, interaction, turn, source string) map[string]any {
		data := map[string]any{"interactionId": interaction, "turnId": turn}
		if source != "" {
			data["source"] = source
		}
		return map[string]any{"type": "user.message", "timestamp": at, "data": data}
	}
	writeLines(t, path,
		message("2026-12-01T10:00:00Z", "i-1", "0", ""),
		message("2026-12-01T10:00:01Z", "i-1", "0", "agent-s-1"),
		message("2026-12-01T10:00:02Z", "i-1", "3", ""),
		message("2026-12-01T10:00:03Z", "i-1", "3", ""),
		message("2026-12-01T10:01:00Z", "i-2", "0", ""),
	)
	s, err := BuildCopilot(CopilotInput{Path: path}, Identity{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []any
	for _, event := range s.Events {
		got = append(got, event.Attrs["navigara.message_index"])
	}
	want := []any{nil, 1, 2, nil}
	if len(got) != len(want) {
		t.Fatalf("positions = %v; want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("positions = %v; want %v: a sub-agent's task message is no message of the person and is not sent", got, want)
		}
	}
}

func TestBuildCopilotToolCallsCostAndRepository(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session-state", "s-2", "events.jsonl")
	start := func(at, id, name string, args map[string]any, extra map[string]any) map[string]any {
		data := map[string]any{"toolCallId": id, "toolName": name, "arguments": args}
		for k, v := range extra {
			data[k] = v
		}
		return map[string]any{"type": "tool.execution_start", "timestamp": at, "data": data}
	}
	complete := func(at, id string, data map[string]any) map[string]any {
		data["toolCallId"] = id
		return map[string]any{"type": "tool.execution_complete", "timestamp": at, "data": data}
	}
	writeLines(t, path,
		map[string]any{"type": "session.start", "timestamp": "2026-11-30T10:00:00Z", "data": map[string]any{
			"context": map[string]any{"cwd": "/work/app", "branch": "feat/x"}}},
		map[string]any{"type": "user.message", "timestamp": "2026-11-30T10:00:01Z", "data": map[string]any{"interactionId": "i-1"}},
		copilotUsage("2026-11-30T10:00:02Z", "c-1", "gpt-6", 10, 1, 0, 0, 100),
		start("2026-11-30T10:00:03Z", "t-commit", "bash", map[string]any{"command": `git commit -m "fix login"`}, nil),
		map[string]any{"type": "permission.completed", "timestamp": "2026-11-30T10:00:04Z", "data": map[string]any{
			"toolCallId": "t-commit", "result": map[string]any{"kind": "approved"}}},
		complete("2026-11-30T10:00:05Z", "t-commit", map[string]any{"success": true, "shellExecution": map[string]any{"exitCode": 0}}),
		start("2026-11-30T10:00:06Z", "t-fail", "view", map[string]any{"path": "/nope"}, nil),
		complete("2026-11-30T10:00:07Z", "t-fail", map[string]any{"success": false, "error": map[string]any{"code": "failure"}}),
		start("2026-11-30T10:00:08Z", "t-mcp", "github-mcp-server-get_file_contents", map[string]any{},
			map[string]any{"mcpServerName": "github-mcp-server", "mcpToolName": "get_file_contents"}),
		complete("2026-11-30T10:00:09Z", "t-mcp", map[string]any{"success": true}),
		start("2026-11-30T10:00:10Z", "t-skill", "skill", map[string]any{"skill": "release"}, nil),
		map[string]any{"type": "skill.invoked", "timestamp": "2026-11-30T10:00:10Z", "data": map[string]any{
			"name": "release", "source": "project", "content": "secret skill text"}},
		complete("2026-11-30T10:00:11Z", "t-skill", map[string]any{"success": true}),
		copilotUsage("2026-11-30T10:00:12Z", "c-2", "gpt-6", 10, 1, 0, 0, 100),
		map[string]any{"type": "session.usage_checkpoint", "timestamp": "2026-11-30T10:00:13Z", "data": map[string]any{"totalNanoAiu": 300}},
		map[string]any{"type": "user.message", "timestamp": "2026-11-30T10:01:00Z", "data": map[string]any{"interactionId": "i-2"}},
		start("2026-11-30T10:01:01Z", "t-cancel", "bash", map[string]any{"command": "touch x"}, nil),
		map[string]any{"type": "abort", "timestamp": "2026-11-30T10:01:02Z", "data": map[string]any{"reason": "user_initiated"}},
		map[string]any{"type": "permission.completed", "timestamp": "2026-11-30T10:01:02Z", "data": map[string]any{
			"toolCallId": "t-cancel", "result": map[string]any{"kind": "cancelled"}}},
		start("2026-11-30T10:01:03Z", "t-denied", "bash", map[string]any{"command": "rm -rf x"}, nil),
		map[string]any{"type": "permission.completed", "timestamp": "2026-11-30T10:01:04Z", "data": map[string]any{
			"toolCallId": "t-denied", "result": map[string]any{"kind": "denied-interactively-by-user"}}},
		complete("2026-11-30T10:01:05Z", "t-denied", map[string]any{"success": false, "error": map[string]any{"code": "denied"}}),
		copilotUsage("2026-11-30T10:01:06Z", "c-3", "gpt-6", 10, 1, 0, 0, 100),
		map[string]any{"type": "session.usage_checkpoint", "timestamp": "2026-11-30T10:01:07Z", "data": map[string]any{"totalNanoAiu": 420}},
		// A tool still running when the file ends has no known outcome.
		start("2026-11-30T10:02:00Z", "t-open", "bash", map[string]any{"command": "sleep 9"}, nil),
	)
	commits := func(cwd string, from, to time.Time) []Commit {
		if cwd != "/work/app" {
			t.Fatalf("commit lookup in %q; want the session's working directory", cwd)
		}
		return []Commit{{SHA: "0123456789abcdef0123456789abcdef01234567", Subject: "fix login", Reachable: true}}
	}
	repository := func(cwd string) string { return "https://gitlab.example.com/team/app" }
	s, err := BuildCopilot(CopilotInput{Path: path, Commits: commits}, Identity{CopilotEmail: "dev@example.com"}, repository)
	if err != nil {
		t.Fatal(err)
	}
	spans := map[string]map[string]any{}
	failed := map[string]bool{}
	for _, span := range s.Spans {
		toolID, _ := span.Attrs["gen_ai.tool.call.id"].(string)
		callID, _ := span.Attrs["gen_ai.response.id"].(string)
		id := cmp.Or(toolID, callID)
		spans[id], failed[id] = span.Attrs, span.Failed
	}
	want := map[string]map[string]any{
		"t-commit": {"process.exit.code": 0, "github.copilot.permission.result": "approved",
			"vcs.ref.head.revision": "0123456789abcdef0123456789abcdef01234567"},
		"t-fail":   {"error.type": "ToolError"},
		"t-mcp":    {"github.copilot.tool.parameters.mcp_server_name": "github-mcp-server", "github.copilot.tool.parameters.mcp_tool_name": "get_file_contents"},
		"t-skill":  {"gen_ai.skill.name": "release", "github.copilot.skill.source": "project"},
		"t-cancel": {"error.type": "cancelled"},
		"t-denied": {"error.type": "denied", "github.copilot.permission.result": "denied-interactively-by-user"},
		// The credits of a prompt go on its last model call.
		"c-2": {"github.copilot.nano_aiu": float64(300)},
		"c-3": {"github.copilot.nano_aiu": float64(120)},
	}
	for id, attrs := range want {
		for key, value := range attrs {
			if spans[id][key] != value {
				t.Errorf("%s %s = %v; want %v", id, key, spans[id][key], value)
			}
		}
	}
	if _, ok := spans["c-1"]["github.copilot.nano_aiu"]; ok {
		t.Error("c-1 has credits; only a prompt's last call carries them")
	}
	if _, ok := spans["t-open"]; ok || s.Missing["tool calls without a result"] != 1 {
		t.Errorf("open tool call sent, missing %v; want it counted missing", s.Missing)
	}
	if failed["t-commit"] || !failed["t-fail"] || !failed["t-cancel"] || !failed["t-denied"] {
		t.Errorf("failed = %v; want the error status on failed, cancelled and denied calls", failed)
	}
	if s.Common["vcs.repository.url.full"] != "https://gitlab.example.com/team/app" {
		t.Errorf("repository = %v", s.Common["vcs.repository.url.full"])
	}
	for _, e := range s.Events {
		if e.Attrs["github.copilot.git.branch"] != "feat/x" {
			t.Errorf("prompt %v; want the session branch", e.Attrs)
		}
	}
	for _, attrs := range spans {
		for _, v := range attrs {
			if text, ok := v.(string); ok && (strings.Contains(text, "secret") || strings.Contains(text, "rm -rf")) {
				t.Errorf("span carries %q; skill text and tool arguments are never sent", text)
			}
		}
	}
}

func TestBuildCopilotSubagents(t *testing.T) {
	home, repo := t.TempDir(), t.TempDir()
	writeLines(t, filepath.Join(repo, ".github", "agents", "bug-hunter.agent.md"))
	writeLines(t, filepath.Join(home, "agents", "planner.agent.md"))
	path := filepath.Join(home, "session-state", "s-3", "events.jsonl")
	task := func(at, id, agent string) []map[string]any {
		return []map[string]any{
			map[string]any{"type": "tool.execution_start", "timestamp": at, "data": map[string]any{"toolCallId": id, "toolName": "task"}},
			map[string]any{"type": "subagent.started", "timestamp": at, "data": map[string]any{"toolCallId": id, "agentName": agent, "agentType": agent}},
			map[string]any{"type": "tool.execution_complete", "timestamp": at, "data": map[string]any{"toolCallId": id, "success": true}},
		}
	}
	lines := []map[string]any{
		map[string]any{"type": "session.start", "timestamp": "2026-12-02T10:00:00Z", "data": map[string]any{
			"context": map[string]any{"cwd": filepath.Join(repo, "src"), "gitRoot": repo}}},
		map[string]any{"type": "user.message", "timestamp": "2026-12-02T10:00:01Z", "data": map[string]any{"interactionId": "i-1"}},
	}
	lines = append(lines, task("2026-12-02T10:00:02Z", "call-1", "bug-hunter")...)
	lines = append(lines, task("2026-12-02T10:00:03Z", "call-2", "explore")...)
	writeLines(t, path, lines...)

	s, err := BuildCopilot(CopilotInput{Path: path}, Identity{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	targets := map[string]any{}
	for _, span := range s.Spans {
		targets[span.Attrs["gen_ai.tool.call.id"].(string)] = span.Attrs["gen_ai.transfer.target.name"]
	}
	if targets["call-1"] != "bug-hunter" || targets["call-2"] != "explore" {
		t.Errorf("targets = %v; want each task call to name its sub-agent", targets)
	}
	if got := s.Events[0].Attrs["github.copilot.context.custom_agent_names"]; got != `["planner","bug-hunter"]` {
		t.Errorf("custom agents = %v; want the home and repository agents", got)
	}
}
