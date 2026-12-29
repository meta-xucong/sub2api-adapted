//go:build unit

package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestCodexRetainedOutputHTTP(t *testing.T) {
	const named = `{"type":"function_call_output","id":"fco_01","name":"notifications","namespace":"slack","output":"private fixture"}`
	const ordinary = `{"type":"function_call_output","call_id":"call_1","output":"ok"}`
	const paired = `{"type":"function_call","call_id":"call_1","name":"view_image","arguments":"{}"},` + ordinary
	const malformed = `{"type":"function_call_output","output":"private fixture"}`
	const ref = `{"type":"item_reference","id":"call_1"}`
	const msg = `{"type":"message","role":"user","content":"summary"}`
	const missing = "requires call_id"
	const orphan = "requires item_reference"

	for _, tt := range []struct {
		name, input, wantErr string
	}{
		{"before compaction", paired + "," + named, ""},
		{"after compaction", msg + "," + named + "," + msg, ""},
		{"agent", `{"type":"function_call_output","name":"terminal_info","namespace":"agent","output":"ok"}`, ""},
		{"multiple retained", named + `,{"type":"function_call_output","name":"note","output":[{"type":"input_text","text":"ok"},{"type":"input_image","image_url":"data:image/png;base64,QQ=="}]}`, ""},
		{"audio", `{"type":"function_call_output","name":"note","output":[{"type":"input_audio","file_id":"file-a"}]}`, ""},
		{"ordinary call", paired, ""},
		{"ordinary reference", ordinary + "," + ref, ""},
		{"mixed reference", named + "," + ordinary + "," + ref, ""},
		{"mixed unpaired", named + "," + ordinary, orphan},
		{"unpaired", ordinary, orphan},
		{"wrong reference", named + "," + ordinary + `,{"type":"item_reference","id":"call_2"}`, orphan},
		{"ordinary missing id", malformed, missing},
		{"mixed missing id", named + "," + malformed, missing},
		{"named with real id", `{"type":"function_call_output","name":"note","call_id":"call_2","output":"ok"}`, orphan},
		{"explicit null", `{"type":"function_call_output","name":"note","call_id":null,"output":"ok"}`, missing},
		{"explicit empty", `{"type":"function_call_output","name":"note","call_id":" ","output":"ok"}`, missing},
		{"blank name", `{"type":"function_call_output","name":" ","output":"ok"}`, missing},
		{"non string name", `{"type":"function_call_output","name":6,"output":"ok"}`, missing},
		{"bad namespace", `{"type":"function_call_output","namespace":null,"name":"note","output":"ok"}`, missing},
		{"no output", `{"type":"function_call_output","name":"note"}`, missing},
		{"bad payload", `{"type":"function_call_output","name":"note","output":{"text":"ok"}}`, missing},
		{"bad part", `{"type":"function_call_output","name":"note","output":[{"type":"input_text","text":"ok"},{"type":"unknown"}]}`, missing},
		{"empty parts", `{"type":"function_call_output","name":"note","output":[]}`, missing},
		{"duplicate", `{"type":"function_call_output","name":"note","name":"","output":"ok"}`, missing},
		{"reserved automation", `{"type":"function_call_output","namespace":"codex_app","name":"automation_update","output":"bad"}`, missing},
		{"reserved delegation", `{"type":"function_call_output","namespace":"codex_tui","name":"create_thread","output":"bad"}`, missing},
		{"other output", named + `,{"type":"custom_tool_call_output","name":"note","output":"bad"}`, missing},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Request.Header.Set("User-Agent", "Codex Desktop/0.171.0-alpha.13.2")
			body := `{"stream":true,"model":"gpt-6.3-astra","input":[` + tt.input + `]}`
			raw := []byte(body)
			core, logs := observer.New(zap.InfoLevel)
			forward := normalizeCodexRetainedOutputs(c, raw, zap.New(core))
			ok := new(OpenAIGatewayHandler).validateFunctionCallOutputRequest(c, forward, zap.New(core))
			require.Equal(t, tt.wantErr == "", ok)
			require.Equal(t, body, string(raw))
			require.True(t, gjson.ValidBytes(forward))
			require.Equal(t, forward, normalizeCodexRetainedOutputs(c, forward, zap.NewNop()))
			switch tt.name {
			case "before compaction", "ordinary call", "ordinary reference", "mixed missing id", "other output":
				require.Equal(t, raw, forward)
			case "multiple retained":
				require.Equal(t, "private fixture", gjson.GetBytes(forward, "input.0.content.1.text").Str)
				require.Equal(t, "ok", gjson.GetBytes(forward, "input.1.content.1.text").Str)
				require.Equal(t, "data:image/png;base64,QQ==", gjson.GetBytes(forward, "input.1.content.2.image_url").Str)
			case "mixed reference":
				require.Equal(t, ordinary, gjson.GetBytes(forward, "input.1").Raw)
				require.Equal(t, ref, gjson.GetBytes(forward, "input.2").Raw)
			}
			if tt.wantErr != "" {
				require.Equal(t, 400, rec.Code)
				require.Contains(t, rec.Body.String(), tt.wantErr)
				require.NotContains(t, rec.Body.String(), "WebSocket")
			}
			if tt.name == "after compaction" {
				require.Equal(t, 1, logs.FilterMessage("openai.codex_standalone_outputs").Len())
				input := gjson.GetBytes(forward, "input").Array()
				require.Len(t, input, 3)
				require.Equal(t, msg, input[0].Raw)
				require.Equal(t, msg, input[2].Raw)
				require.Equal(t, "message", input[1].Get("type").Str)
				require.Equal(t, "user", input[1].Get("role").Str)
				require.Contains(t, input[1].Get("content.0.text").Str, "notifications")
				require.Contains(t, input[1].Get("content.0.text").Str, "slack")
				require.Equal(t, "private fixture", input[1].Get("content.1.text").Str)
				require.False(t, input[1].Get("call_id").Exists())
			}
			for _, entry := range logs.All() {
				for _, field := range entry.Context {
					require.NotContains(t, field.String, "private fixture")
					require.NotContains(t, field.String, "notifications")
					require.NotContains(t, field.String, "fco_01")
				}
			}
		})
	}
}

func TestCodexRetainedOutputBoundaries(t *testing.T) {
	for _, tt := range []struct {
		path, ua string
		ok       bool
	}{
		{"/v1/responses", "other", false},
		{"/v1/responses/compact", "Codex Desktop/1", false},
		{"/v1/responses", "codex_cli_rs/1", true},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, tt.path, nil)
		c.Request.Header.Set("User-Agent", tt.ua)
		raw := []byte(`{"input":[{"type":"function_call_output","name":"note","output":"ok"}]}`)
		forward := normalizeCodexRetainedOutputs(c, raw, zap.NewNop())
		require.Equal(t, tt.ok, new(OpenAIGatewayHandler).validateFunctionCallOutputRequest(c, forward, zap.NewNop()))
		previous := append([]byte(`{"previous_response_id":"resp_original",`), raw[1:]...)
		require.Equal(t, previous, normalizeCodexRetainedOutputs(c, previous, zap.NewNop()))
		strict := service.ValidateFunctionCallOutputContextBytes(raw)
		require.True(t, strict.HasFunctionCallOutputMissingCallID)
	}
}
