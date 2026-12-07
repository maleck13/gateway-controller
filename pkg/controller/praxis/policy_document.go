package praxis

import (
	"errors"
	"fmt"
	"io"
	"strings"

	yamlv3 "go.yaml.in/yaml/v3"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// rewritePolicyDocument parses a Policy's document, rewrites every praxis://
// file URI in it against the Policy's declared files, and re-marshals it. The
// Policy's stored spec.document is never mutated — only the returned copy the
// controller publishes.
func rewritePolicyDocument(policy *praxisv1alpha1.Policy, chain string) (string, error) {
	var doc yamlv3.Node
	decoder := yamlv3.NewDecoder(strings.NewReader(policy.Spec.Document))
	if err := decoder.Decode(&doc); err != nil {
		return "", fmt.Errorf("parse policy %s/%s document: %w", policy.Namespace, policy.Name, err)
	}
	var trailing yamlv3.Node
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err != nil {
			return "", fmt.Errorf("parse policy %s/%s trailing document: %w", policy.Namespace, policy.Name, err)
		}
		return "", fmt.Errorf("policy %s/%s must contain exactly one YAML document", policy.Namespace, policy.Name)
	}
	if err := validatePolicyDocumentKeys(&doc); err != nil {
		return "", fmt.Errorf("policy %s/%s document: %w", policy.Namespace, policy.Name, err)
	}
	resolve := inlineFileResolver(chain, policy.Namespace, policy.Spec.Files)
	// Scalar aliases can appear as both keys and values. Give each use its own
	// scalar before rewriting values, so changing a value cannot change a key.
	preparePolicyDocumentScalars(&doc)
	if err := rewritePolicyFileURIs(&doc, resolve); err != nil {
		return "", fmt.Errorf("policy %s/%s document: %w", policy.Namespace, policy.Name, err)
	}
	out, err := yamlv3.Marshal(&doc)
	if err != nil {
		return "", fmt.Errorf("marshal policy %s/%s document: %w", policy.Namespace, policy.Name, err)
	}
	return string(out), nil
}

// validatePolicyDocumentKeys checks the retained syntax tree rather than
// decoding into Go values, which would coerce unrelated scalars. Merge keys
// remain valid: an explicit key overriding a merged key is not a duplicate
// entry in the same mapping. Collection-valued keys are unsupported.
func validatePolicyDocumentKeys(node *yamlv3.Node) error {
	if node.Kind == yamlv3.MappingNode {
		type scalarKey struct{ tag, value string }
		seen := make(map[scalarKey]struct{})
		for index := 0; index < len(node.Content); index += 2 {
			key := node.Content[index]
			if key.Kind == yamlv3.AliasNode {
				key = key.Alias
			}
			if key.Kind != yamlv3.ScalarNode {
				return fmt.Errorf("mapping key at line %d must be a scalar", node.Content[index].Line)
			}
			id := scalarKey{key.Tag, key.Value}
			if _, duplicate := seen[id]; duplicate {
				return fmt.Errorf("duplicate mapping key %q at line %d", key.Value, node.Content[index].Line)
			}
			seen[id] = struct{}{}
		}
	}
	// Anchors occur in Content. Following Alias links would repeat validation
	// and can cycle for recursive aliases.
	for _, child := range node.Content {
		if err := validatePolicyDocumentKeys(child); err != nil {
			return err
		}
	}
	return nil
}

// preparePolicyDocumentScalars separates scalar aliases and makes implicit
// null tags explicit before emission. It does not follow alias links recursively;
// container aliases retain their anchors and share rewritten container values.
func preparePolicyDocumentScalars(node *yamlv3.Node) {
	if node.Kind == yamlv3.AliasNode && node.Alias.Kind == yamlv3.ScalarNode {
		*node = *node.Alias
		node.Anchor = ""
	}
	// An implicit null in a flow mapping ("{unset}") otherwise emits as
	// an empty string. Retain its type without changing the scalar text.
	if node.Kind == yamlv3.ScalarNode && node.Tag == "!!null" && node.Value == "" {
		node.Style |= yamlv3.TaggedStyle
	}
	for _, child := range node.Content {
		preparePolicyDocumentScalars(child)
	}
}

// rewritePolicyFileURIs changes only string values in the syntax tree. Keeping
// scalar tags and text avoids YAML-to-JSON coercion and numeric precision loss.
func rewritePolicyFileURIs(node *yamlv3.Node, resolve func(string, bool) (string, error)) error {
	switch node.Kind {
	case yamlv3.ScalarNode:
		if node.Tag != "!!str" {
			return nil
		}
		name, isRoot, handled, err := parseFileURI(node.Value)
		if err != nil {
			return fmt.Errorf("invalid file reference: %w", err)
		}
		if !handled {
			return nil
		}
		node.Value, err = resolve(name, isRoot)
		return err
	case yamlv3.MappingNode:
		// Mapping content alternates keys and values. Keys are never rewritten.
		for i := 1; i < len(node.Content); i += 2 {
			if err := rewritePolicyFileURIs(node.Content[i], resolve); err != nil {
				return err
			}
		}
	case yamlv3.DocumentNode, yamlv3.SequenceNode:
		for _, child := range node.Content {
			if err := rewritePolicyFileURIs(child, resolve); err != nil {
				return err
			}
		}
	case yamlv3.AliasNode:
		// Scalar aliases were copied above; container anchors are visited
		// through Content, so following Alias would repeat work or cycle.
		return nil
	}
	return nil
}
