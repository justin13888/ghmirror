package config

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// parseYAML reads the optional configuration file into key -> raw string
// values, which then go through the same parsers as environment variables.
// The file is a single mapping whose keys are the variable names in lower
// case without the GHM_ prefix; values are scalars, or lists of scalars for
// the comma-separated settings. Unknown keys are errors.
func parseYAML(data []byte) (values map[string]string, err error) {
	// The YAML library is a parser of untrusted-shaped input; a panic in it
	// must not take the process down with a stack trace instead of a
	// configuration error.
	defer func() {
		if r := recover(); r != nil {
			values, err = nil, fmt.Errorf("invalid YAML: %v", r)
		}
	}()

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("invalid YAML: %w", err)
	}
	values = map[string]string{}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return values, nil // empty file
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		return values, nil
	}
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("the file must be a mapping of setting names to values")
	}
	known := map[string]key{}
	for _, k := range keys {
		known[k.name] = k
	}
	var unknown []string
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("line %d: setting names must be plain strings", k.Line)
		}
		name := k.Value
		spec, ok := known[name]
		if !ok {
			unknown = append(unknown, name)
			continue
		}
		if _, dup := values[name]; dup {
			return nil, fmt.Errorf("line %d: %s is set twice", k.Line, name)
		}
		text, err := yamlValue(v, spec.list)
		if err != nil {
			return nil, fmt.Errorf("line %d: %s: %w", v.Line, name, err)
		}
		values[name] = text
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("unknown setting(s): %s", strings.Join(unknown, ", "))
	}
	return values, nil
}

// yamlValue flattens a scalar to the string form the environment would
// carry. A sequence of scalars is accepted for the list settings only:
// anywhere else it would silently become a comma-joined string.
func yamlValue(n *yaml.Node, list bool) (string, error) {
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Tag == "!!null" {
			return "", nil
		}
		return n.Value, nil
	case yaml.SequenceNode:
		if !list {
			return "", errors.New("must be a single value, not a list")
		}
		parts := make([]string, 0, len(n.Content))
		for _, item := range n.Content {
			if item.Kind != yaml.ScalarNode || item.Tag == "!!null" {
				return "", errors.New("list items must be plain values")
			}
			if strings.Contains(item.Value, ",") {
				return "", errors.New("list items must not contain commas")
			}
			parts = append(parts, item.Value)
		}
		return strings.Join(parts, ","), nil
	default:
		if list {
			return "", errors.New("must be a plain value or a list of plain values")
		}
		return "", errors.New("must be a plain value")
	}
}
