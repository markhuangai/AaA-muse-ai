package config

import (
	"context"

	"go.yaml.in/yaml/v3"
)

// SaveOAuthOrigin compares both the process pin and the serialized document
// under the same lock used by client-key writers.
func (f *ClientKeyFile) SaveOAuthOrigin(ctx context.Context, origin string) error {
	if !CanonicalHTTPSOrigin(origin) {
		return &ClientKeyError{"invalid_origin", "validate_input", "canonical_https_origin_required"}
	}
	return f.edit(ctx, func(raw []byte, disk Config) ([]byte, error) {
		active, saved := f.Current().MCPOAuth.Origin, disk.MCPOAuth.Origin
		if (active != "" && active != saved) || (saved != "" && saved != origin) {
			return nil, &ClientKeyError{"client_key_conflict", "check_origin", "origin_conflict"}
		}
		if saved == origin {
			return nil, nil
		}
		doc, err := parseDocument(raw)
		if err != nil {
			return nil, keyFileFailure("edit", err)
		}
		section := mappingValue(doc.Content[0], "mcp-oauth")
		if section.Kind != yaml.MappingNode {
			section.Kind, section.Tag, section.Value, section.Style = yaml.MappingNode, "!!map", "", 0
		}
		node := mappingValue(section, "origin")
		node.Kind, node.Tag, node.Value, node.Style = yaml.ScalarNode, "!!str", origin, yaml.DoubleQuotedStyle
		updated, err := encodeDocument(doc)
		if err != nil {
			return nil, keyFileFailure("edit", err)
		}
		return updated, nil
	})
}

func mappingValue(parent *yaml.Node, name string) *yaml.Node {
	for i := 0; i < len(parent.Content); i += 2 {
		if parent.Content[i].Value == name {
			return parent.Content[i+1]
		}
	}
	child := &yaml.Node{}
	parent.Content = append(parent.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}, child)
	return child
}
