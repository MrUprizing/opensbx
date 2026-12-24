package models_test

import (
	"encoding/json"
	"testing"

	"opensbx/models"

	"github.com/stretchr/testify/require"
)

func TestEnsureSandboxWireContract(t *testing.T) {
	req := models.EnsureSandboxRequest{
		Name: "dev", SandboxOptions: models.SandboxOptions{Image: "local"}, Tags: map[string]string{"team": "red"},
	}
	data, err := json.Marshal(req)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(data, &fields))
	require.Equal(t, "dev", fields["name"])
	require.Equal(t, "local", fields["image"])
	require.Equal(t, map[string]any{"team": "red"}, fields["tags"])
	require.NotContains(t, fields, "start")

	const response = `{"action":"reused","sandbox":{"id":"sb","name":"dev","image":"sha256:1","state":"stopped","ports":[],"url":"","tags":{"team":"red"}}}`
	var result models.CreateSandboxResponse
	require.NoError(t, json.Unmarshal([]byte(response), &result))
	require.Equal(t, "reused", result.Action)
	require.Equal(t, "sb", result.ID)
	require.Equal(t, req.Name, result.Name)
	require.Equal(t, req.Tags, result.Tags)
	data, err = json.Marshal(result)
	require.NoError(t, err)
	require.JSONEq(t, response, string(data))
}
