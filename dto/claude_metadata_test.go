package dto

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClaudeRequestKeepsFamilyMetadata(t *testing.T) {
	raw := []byte(`{
		"model":"claude-sonnet-5",
		"max_tokens":16,
		"messages":[{"role":"user","content":"hi"}],
		"metadata":{"user_id":"{\"device_id\":\"dev-1\",\"session_id\":\"child-sess\",\"parent_session_id\":\"parent-sess\",\"root_session_id\":\"parent-sess\"}"}
	}`)
	var request ClaudeRequest
	require.NoError(t, json.Unmarshal(raw, &request))
	encoded, err := json.Marshal(request)
	require.NoError(t, err)
	var again ClaudeRequest
	require.NoError(t, json.Unmarshal(encoded, &again))
	var meta map[string]string
	require.NoError(t, json.Unmarshal(again.Metadata, &meta))
	var user map[string]string
	require.NoError(t, json.Unmarshal([]byte(meta["user_id"]), &user))
	require.Equal(t, "dev-1", user["device_id"])
	require.Equal(t, "child-sess", user["session_id"])
	require.Equal(t, "parent-sess", user["parent_session_id"])
	require.Equal(t, "parent-sess", user["root_session_id"])
}
