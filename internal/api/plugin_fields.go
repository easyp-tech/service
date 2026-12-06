package api

import (
	"slices"
	"strings"

	generator "github.com/easyp-tech/service/api/easyp/generator/v1"
	"github.com/easyp-tech/service/internal/core"
)

// Plugin coordinates and tags arrive as a person or an agent typed them, over
// gRPC or through the MCP tool. Whitespace around a value never means anything,
// and a blank tag is what a carelessly split list leaves behind. Both are
// dropped here, in one place, so every transport stores and matches the same
// values.

// pluginFields is the part the create, update and list requests share.
type pluginFields interface {
	GetGroup() string
	GetName() string
	GetVersion() string
	GetTags() []string
}

// cleanedFields are a request's plugin fields as the core receives them.
type cleanedFields struct {
	group, name, version string
	// tags keep their order and are never nil.
	tags []string
}

// cleanPluginFields removes surrounding whitespace from the request's group,
// name, version and tags, and leaves blank tags out.
func cleanPluginFields(req pluginFields) cleanedFields {
	tags := make([]string, len(req.GetTags()))
	for i, tag := range req.GetTags() {
		tags[i] = strings.TrimSpace(tag)
	}

	return cleanedFields{
		group:   strings.TrimSpace(req.GetGroup()),
		name:    strings.TrimSpace(req.GetName()),
		version: strings.TrimSpace(req.GetVersion()),
		tags:    slices.DeleteFunc(tags, func(tag string) bool { return tag == "" }),
	}
}

// pluginsQuery is what a list request asks the core for: the filter, and the
// position to continue from. A token that does not decode is errBadPageToken.
func pluginsQuery(req *generator.PluginsRequest) (core.PluginFilter, core.PluginPage, error) {
	after, err := decodePageToken(strings.TrimSpace(req.GetPageToken()))
	if err != nil {
		return core.PluginFilter{}, core.PluginPage{}, err
	}

	fields := cleanPluginFields(req)

	return core.PluginFilter{Group: fields.group, Name: fields.name, Version: fields.version, Tags: fields.tags},
		core.PluginPage{Size: int(req.GetPageSize()), After: after},
		nil
}
