package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type csaiCall struct {
	method, path string
	body         any
}

type stubCSAI struct {
	calls  []csaiCall
	reply  string
	text   string
	err    error
	upload []string
}

func (s *stubCSAI) Call(_ context.Context, method, path string, body any) (json.RawMessage, error) {
	s.calls = append(s.calls, csaiCall{method, path, body})
	if s.err != nil {
		return nil, s.err
	}
	if s.reply == "" {
		return json.RawMessage(`{"ok":true}`), nil
	}
	return json.RawMessage(s.reply), nil
}

func (s *stubCSAI) Text(_ context.Context, path string) (string, error) {
	s.calls = append(s.calls, csaiCall{"GET", path, nil})
	return s.text, s.err
}

func (s *stubCSAI) UploadDraftImage(_ context.Context, code, imageURL, description, caption string) (json.RawMessage, error) {
	s.upload = []string{code, imageURL, description, caption}
	return json.RawMessage(`{"code":"` + code + `"}`), s.err
}

func TestCSAIReadSettingsSection(t *testing.T) {
	stub := &stubCSAI{reply: `{"enabled":true,"instructions":"I","packages":[{"code":"1x"}],"payment_text":"P","form_text":"F","media":[],"updated_by":"stage"}`}
	h := InitMcpCSAI(stub)

	res, err := h.handleRead(context.Background(), callReq(map[string]any{"action": "get_settings", "section": "paket"}))
	require.NoError(t, err)
	require.False(t, res.IsError)
	got := res.StructuredContent.(map[string]any)
	assert.ElementsMatch(t, []string{"packages", "payment_text", "form_text", "updated_by"}, keys(got))
	assert.Equal(t, csaiCall{"GET", "api/settings", nil}, stub.calls[0])

	res, err = h.handleRead(context.Background(), callReq(map[string]any{"action": "get_settings"}))
	require.NoError(t, err)
	assert.Contains(t, res.StructuredContent.(map[string]any), "instructions")
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestCSAIReadPaths(t *testing.T) {
	cases := []struct {
		args map[string]any
		path string
	}{
		{map[string]any{"action": "get_draft"}, "api/draft"},
		{map[string]any{"action": "history", "limit": 5}, "api/history?limit=5"},
		{map[string]any{"action": "history", "limit": 999}, "api/history?limit=30"},
		{map[string]any{"action": "learning"}, "api/learning"},
		{map[string]any{"action": "preview_prompt"}, "api/prompt-preview"},
		{map[string]any{"action": "preview_prompt", "target": "draft", "source": "ctwa"}, "api/draft/prompt-preview?source=ctwa"},
	}
	for _, c := range cases {
		stub := &stubCSAI{text: "PROMPT", reply: `[{"id":"h1"}]`}
		res, err := InitMcpCSAI(stub).handleRead(context.Background(), callReq(c.args))
		require.NoError(t, err)
		require.False(t, res.IsError, c.args)
		require.Len(t, stub.calls, 1)
		assert.Equal(t, c.path, stub.calls[0].path, c.args)
		assert.Equal(t, "GET", stub.calls[0].method)
	}
}

func TestCSAIWriteGoesToDraftEndpoints(t *testing.T) {
	cases := []struct {
		args         map[string]any
		method, path string
	}{
		{map[string]any{"action": "update_draft", "changes": map[string]any{"instructions": "x"}, "note": "n"}, "PATCH", "api/draft"},
		{map[string]any{"action": "discard_draft"}, "DELETE", "api/draft"},
		{map[string]any{"action": "delete_image", "code": "Brosur"}, "DELETE", "api/draft/media/brosur"},
		{map[string]any{"action": "restore_history", "history_id": "h/1"}, "POST", "api/history/h%2F1/restore"},
		{map[string]any{"action": "analyze_learning"}, "POST", "api/learning/analyze"},
		{map[string]any{"action": "save_lesson", "title": "t", "when": "w", "response": "r"}, "POST", "api/learning/lessons"},
		{map[string]any{"action": "save_lesson", "lesson_id": "L1", "title": "t", "when": "w", "response": "r"}, "PUT", "api/learning/lessons/L1"},
	}
	for _, c := range cases {
		stub := &stubCSAI{}
		res, err := InitMcpCSAI(stub).handleWrite(context.Background(), callReq(c.args))
		require.NoError(t, err)
		require.False(t, res.IsError, c.args)
		require.Len(t, stub.calls, 1)
		assert.Equal(t, c.method, stub.calls[0].method, c.args)
		assert.Equal(t, c.path, stub.calls[0].path, c.args)
		for _, forbidden := range []string{"api/settings", "api/draft/apply", "api/media/"} {
			assert.NotEqual(t, forbidden, stub.calls[0].path)
		}
	}
}

func TestCSAIWriteBodies(t *testing.T) {
	stub := &stubCSAI{}
	h := InitMcpCSAI(stub)
	_, err := h.handleWrite(context.Background(), callReq(map[string]any{"action": "update_draft", "changes": map[string]any{"pause_minutes": 30}, "note": "lebih singkat"}))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"changes": map[string]any{"pause_minutes": 30}, "note": "lebih singkat"}, stub.calls[0].body)

	_, err = h.handleWrite(context.Background(), callReq(map[string]any{"action": "save_lesson", "title": "t", "when": "w", "response": "r"}))
	require.NoError(t, err)
	assert.Equal(t, "draft", stub.calls[1].body.(map[string]any)["status"], "lessons from MCP are always drafts")

	res, err := h.handleWrite(context.Background(), callReq(map[string]any{"action": "upload_image", "code": "Brosur", "image_url": "https://x/a.png", "description": "d", "caption": "c"}))
	require.NoError(t, err)
	require.False(t, res.IsError)
	assert.Equal(t, []string{"brosur", "https://x/a.png", "d", "c"}, stub.upload)

	res, err = h.handleWrite(context.Background(), callReq(map[string]any{"action": "update_draft"}))
	require.NoError(t, err)
	assert.True(t, res.IsError)

	calls := len(stub.calls)
	res, err = h.handleWrite(context.Background(), callReq(map[string]any{"action": "update_draft", "changes": map[string]any{"typing": false}, "note": "  "}))
	require.NoError(t, err)
	assert.True(t, res.IsError, "a draft change from Claude needs a note")
	assert.Len(t, stub.calls, calls, "nothing is sent without a note")
}

func TestCSAIErrorsAreToolErrors(t *testing.T) {
	stub := &stubCSAI{err: errors.New("bagian ini sudah diubah admin")}
	res, err := InitMcpCSAI(stub).handleWrite(context.Background(), callReq(map[string]any{"action": "discard_draft"}))
	require.NoError(t, err)
	assert.True(t, res.IsError)

	res, err = InitMcpCSAI(stub).handleRead(context.Background(), callReq(map[string]any{"action": "nope"}))
	require.NoError(t, err)
	assert.True(t, res.IsError)
}

func TestNewServerAddsCSAIToolsOnlyWhenConfigured(t *testing.T) {
	without := NewServer(Deps{}, nil)
	assert.Nil(t, without.GetTool("cs_ai_read"))

	with := NewServer(Deps{CSAI: &stubCSAI{}}, nil)
	require.NotNil(t, with.GetTool("cs_ai_read"))
	require.NotNil(t, with.GetTool("cs_ai_write"))
	var _ *server.MCPServer = with
}
