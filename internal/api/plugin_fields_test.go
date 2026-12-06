package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	generator "github.com/easyp-tech/service/api/easyp/generator/v1"
	"github.com/easyp-tech/service/internal/core"
)

func TestCleanPluginFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		req  pluginFields
		want cleanedFields
	}{
		{
			name: "whitespace around coordinates is removed, inner whitespace is kept",
			req:  &generator.CreatePluginRequest{Group: " acme\t", Name: "\nprotoc gen", Version: " v1.2.0　"},
			want: cleanedFields{group: "acme", name: "protoc gen", version: "v1.2.0", tags: []string{}},
		},
		{
			name: "blank tags are dropped, the rest keep their order and duplicates",
			req:  &generator.UpdatePluginRequest{Tags: []string{" stable", "", "go ", "  ", "stable", "\t"}},
			want: cleanedFields{tags: []string{"stable", "go", "stable"}},
		},
		{
			name: "a request without tags still gives a non-nil slice",
			req:  &generator.PluginsRequest{Group: new("grpc")},
			want: cleanedFields{group: "grpc", tags: []string{}},
		},
		{
			name: "a nil list request reads as empty",
			req:  (*generator.PluginsRequest)(nil),
			want: cleanedFields{tags: []string{}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := cleanPluginFields(tt.req)
			assert.Equal(t, tt.want, got)
			assert.NotNil(t, got.tags)
		})
	}
}

func TestCleanPluginFieldsKeepsCallerSlice(t *testing.T) {
	t.Parallel()

	tags := []string{" a ", "", "b"}
	cleanPluginFields(&generator.CreatePluginRequest{Tags: tags})
	assert.Equal(t, []string{" a ", "", "b"}, tags)
}

func TestPluginsQuery(t *testing.T) {
	t.Parallel()

	after := &core.PluginKey{Group: "grpc", Name: "go", Version: "v1.5.1"}
	filter, page, err := pluginsQuery(&generator.PluginsRequest{
		Name:      new(" go "),
		Tags:      []string{"", "official "},
		PageSize:  new(uint32(25)),
		PageToken: new(" " + encodePageToken(after) + "\n"),
	})
	require.NoError(t, err)
	assert.Equal(t, core.PluginFilter{Name: "go", Tags: []string{"official"}}, filter)
	assert.Equal(t, core.PluginPage{Size: 25, After: after}, page)

	_, _, err = pluginsQuery(&generator.PluginsRequest{PageToken: new("not-a-token")})
	require.ErrorIs(t, err, errBadPageToken)
}
