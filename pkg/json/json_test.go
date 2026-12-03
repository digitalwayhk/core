package json

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type testDurationPayload struct {
	Name     string        `json:"name"`
	Duration time.Duration `json:"duration"`
	Enabled  bool          `json:"enabled,omitempty"`
	Meta     map[string]int `json:"meta,omitempty"`
}

func TestJSONV1SemanticsCompatibility(t *testing.T) {
	in := testDurationPayload{
		Name:     "alpha",
		Duration: 250 * time.Millisecond,
		Enabled:  false,
		Meta:     map[string]int{"b": 2, "a": 1},
	}

	raw, err := Marshal(in)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"duration":250000000`)
	require.NotContains(t, string(raw), `"enabled"`)

	var decoded testDurationPayload
	require.NoError(t, Unmarshal(raw, &decoded))
	require.Equal(t, in, decoded)

	det1, err := MarshalDeterministic(in)
	require.NoError(t, err)
	det2, err := MarshalDeterministic(in)
	require.NoError(t, err)
	require.Equal(t, det1, det2)

	var buf bytes.Buffer
	require.NoError(t, MarshalWrite(&buf, &in))
	var streamOut testDurationPayload
	require.NoError(t, UnmarshalRead(&buf, &streamOut))
	require.Equal(t, in, streamOut)

	// Confirm compatibility with stdlib encoding/json
	stdRaw, err := json.Marshal(in)
	require.NoError(t, err)
	require.Equal(t, string(stdRaw), string(det1))
}
