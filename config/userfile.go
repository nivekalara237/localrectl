package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Setting is one key and value of a section of the config file.
type Setting struct {
	Key   string
	Value string
}

// SetServerSection writes the section server.<name> of the config file at path with settings, in
// their order, and keeps the rest of the file with its comments. The file is created when it is
// missing, in a directory of mode 700; it is always left in mode 600, since it holds secrets.
func SetServerSection(path, name string, settings []Setting) error {
	document, err := readDocument(path)
	if err != nil {
		return err
	}
	server := mappingValue(document.Content[0], "server")
	if server == nil || server.Kind != yaml.MappingNode {
		server = &yaml.Node{Kind: yaml.MappingNode}
		setMappingValue(document.Content[0], "server", server)
	}
	section := &yaml.Node{Kind: yaml.MappingNode}
	for _, setting := range settings {
		section.Content = append(section.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: setting.Key},
			&yaml.Node{Kind: yaml.ScalarNode, Value: setting.Value, Style: yaml.DoubleQuotedStyle})
	}
	setMappingValue(server, name, section)
	return writeDocument(path, document)
}

// DeleteServerSections removes the sections server.<name> of the config file at path, and the
// server section when nothing is left in it. It tells whether it removed one; a missing file
// holds none.
func DeleteServerSections(path string, names ...string) (bool, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	document, err := readDocument(path)
	if err != nil {
		return false, err
	}
	root := document.Content[0]
	server := mappingValue(root, "server")
	if server == nil || server.Kind != yaml.MappingNode {
		return false, nil
	}
	removed := false
	for _, name := range names {
		removed = deleteMappingKey(server, name) || removed
	}
	if !removed {
		return false, nil
	}
	if len(server.Content) == 0 {
		deleteMappingKey(root, "server")
	}
	return true, writeDocument(path, document)
}

// readDocument reads the YAML document of the config file at path: an empty mapping when the
// file is missing or empty.
func readDocument(path string) (*yaml.Node, error) {
	content, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(content, &document); err != nil {
		return nil, fmt.Errorf("config file %s: %w", path, err)
	}
	if document.Kind == 0 {
		document = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("config file %s: the settings are not a YAML mapping", path)
	}
	return &document, nil
}

// writeDocument replaces the config file at path with document, in mode 600: the new content is
// written next to it, then renamed, so that a failure never leaves half a file.
func writeDocument(path string, document *yaml.Node) error {
	var content bytes.Buffer
	encoder := yaml.NewEncoder(&content)
	encoder.SetIndent(2)
	if err := encoder.Encode(document); err != nil {
		return err
	}
	if err := encoder.Close(); err != nil {
		return err
	}

	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, ".config-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(temporary.Name()) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return err
	}
	if _, err := temporary.Write(content.Bytes()); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

// mappingValue returns the value of key in mapping, or nil.
func mappingValue(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

// setMappingValue replaces the value of key in mapping, or adds key at its end.
func setMappingValue(mapping *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content[i+1] = value
			return
		}
	}
	mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: key}, value)
}

// deleteMappingKey removes key and its value from mapping, and tells whether it was there.
func deleteMappingKey(mapping *yaml.Node, key string) bool {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content = append(mapping.Content[:i], mapping.Content[i+2:]...)
			return true
		}
	}
	return false
}
