package praxis

import (
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// filterChainsRoot is the base directory under which the Praxis data plane
// expects per-chain file and policy projections to be mounted.
const filterChainsRoot = "/var/run/praxis/filter-chains"

// chainFilesRoot returns the directory under which resolved file references
// for the given filter chain are projected. chain must be a validated DNS-1123
// label (enforced at admission on ProxyFilterChain.Name); it is interpolated
// into the path unescaped. filePath revalidates it defensively.
func chainFilesRoot(chain string) string {
	return path.Join(filterChainsRoot, chain, "files")
}

// parseFileURI reports whether value is addressed to the praxis file-reference
// scheme. handled is true when value begins "praxis://", meaning the user
// intended a file reference and the caller must act on it. For a handled value
// it returns the referenced name ("" for the bare chain-root form) and whether
// it is the root form (praxis://files, no name segment); a handled value that is
// malformed returns a non-nil err so the caller can surface it in status. A
// value that is not handled returns handled=false with a nil err and should be
// left untouched (it is ordinary config, e.g. an http:// upstream URL).
func parseFileURI(value string) (name string, isRoot, handled bool, err error) {
	if !strings.HasPrefix(value, "praxis://") {
		return "", false, false, nil
	}

	// The grammar is only praxis://files or praxis://files/<name>: no user
	// info, port, query, or fragment. net/url parses those leniently — user
	// info lands in URL.User (not Host), a trailing "?" sets ForceQuery with an
	// empty RawQuery, and a trailing "#" leaves no trace in Fragment — so
	// reject their delimiters on the raw value rather than trusting parsed
	// fields. (A port lands in Host and is caught by the host check below.)
	if strings.ContainsAny(value, "@?#") {
		return "", false, true, fmt.Errorf("invalid praxis file reference %q: user info, query, and fragment are not allowed", value)
	}

	parsed, perr := url.Parse(value)
	if perr != nil {
		return "", false, true, fmt.Errorf("invalid praxis file reference %q: %w", value, perr)
	}
	if parsed.Host != "files" {
		return "", false, true, fmt.Errorf("invalid praxis file reference %q: host must be \"files\", got %q", value, parsed.Host)
	}

	if parsed.Path == "" {
		// praxis://files - the chain-root form.
		return "", true, true, nil
	}

	// parsed.Path always starts with "/" when non-empty (net/url joins Host and Path).
	trimmed := strings.TrimPrefix(parsed.Path, "/")
	if trimmed == "" {
		return "", false, true, fmt.Errorf("invalid praxis file reference %q: trailing slash on the root form is not allowed", value)
	}
	if strings.Contains(trimmed, "/") {
		return "", false, true, fmt.Errorf("invalid praxis file reference %q: expected a single name segment", value)
	}

	return trimmed, false, true, nil
}

// filePath builds <chainFilesRoot>/<namespace>/<source>[/<key>] and returns an
// error if any component is unsafe, or if the result would otherwise escape the
// filter-chains root. key nil means the whole source directory.
//
// chain is validated alongside the other components: chainFilesRoot interpolates
// it into the root, so an unvalidated chain ("..", "a/../b") would relocate the
// root itself and defeat an escape guard anchored on a chain-derived path. The
// guard is therefore anchored on the constant filterChainsRoot.
func filePath(chain, namespace, source string, key *string) (string, error) {
	components := []string{chain, namespace, source}
	if key != nil {
		components = append(components, *key)
	}
	for _, c := range components {
		if err := validatePathComponent(c); err != nil {
			return "", fmt.Errorf("building file path: %w", err)
		}
	}

	cleaned := path.Join(append([]string{chainFilesRoot(chain)}, components[1:]...)...)

	if !strings.HasPrefix(cleaned, filterChainsRoot+"/") {
		return "", fmt.Errorf("resolved file path %q escapes %q", cleaned, filterChainsRoot)
	}

	return cleaned, nil
}

// validatePathComponent rejects empty, special or unsafe path elements.
func validatePathComponent(c string) error {
	// unsafePathCharacters contains path separators and the NUL byte.
	const unsafePathCharacters = "/\\\x00"

	if c == "" {
		return fmt.Errorf("empty path component")
	}
	if strings.ContainsAny(c, unsafePathCharacters) {
		return fmt.Errorf("path component %q contains an unsafe character", c)
	}
	if c == "." || c == ".." {
		return fmt.Errorf("path component %q is not allowed", c)
	}
	return nil
}

// sourceKind identifies the Kubernetes resource kind backing a file
// projection source.
type sourceKind string

const (
	sourceKindSecret    sourceKind = "Secret"
	sourceKindConfigMap sourceKind = "ConfigMap"
)

// sourceProjection describes one Secret or ConfigMap to project into a
// filter chain's files root, merging every reference to that source.
type sourceProjection struct {
	Chain       string
	Kind        sourceKind
	Namespace   string
	Source      string
	Keys        []string // selected keys to mount, sorted and de-duped; nil => whole source
	WholeSource bool
	// RequiredKeys is the union of keys any reference explicitly requested
	// for this source, sorted and de-duped. It is tracked independently of
	// WholeSource — a whole-source projection still carries the keys a
	// sibling keyed reference named — so reference resolution can verify a
	// required key is present even when the entire source is mounted. For a
	// keyed (non-whole-source) projection it equals Keys.
	RequiredKeys []string
	// Path is the source's mount directory under the chain files root,
	// <filterChainsRoot>/<chain>/files/<ns>/<source>. It is validated once
	// during planning (see planProjections) so callers that build volumes
	// from the projection never re-derive or re-validate it.
	Path string
}

// planProjections merges a chain's file references into one projection per
// distinct source: the union of selected keys, with WholeSource set if any
// reference to that source omits key. namespace is the resolving (same-)
// namespace applied to every reference, per the M1 same-namespace constraint.
// It returns an error if a same-name Secret and ConfigMap would collide under
// one chain root.
func planProjections(chain, namespace string, refs []praxisv1alpha1.FileReference) ([]sourceProjection, error) {
	type sourceID struct {
		name string
	}

	// Track which kind each source name is first seen as, so a same-name
	// Secret and ConfigMap collision under the one chain root is rejected.
	kindBySourceName := make(map[string]sourceKind)
	index := make(map[sourceID]int)
	var projections []sourceProjection

	for _, ref := range refs {
		var kind sourceKind
		var sourceRef *praxisv1alpha1.FileSourceRef
		switch {
		case ref.SecretRef != nil:
			kind = sourceKindSecret
			sourceRef = ref.SecretRef
		case ref.ConfigMapRef != nil:
			kind = sourceKindConfigMap
			sourceRef = ref.ConfigMapRef
		default:
			return nil, fmt.Errorf("file reference %q sets neither secretRef nor configMapRef", ref.Name)
		}

		if existingKind, seen := kindBySourceName[sourceRef.Name]; seen && existingKind != kind {
			return nil, fmt.Errorf("file reference %q: %s %q collides with a %s of the same name under chain %q",
				ref.Name, kind, sourceRef.Name, existingKind, chain)
		}
		kindBySourceName[sourceRef.Name] = kind

		id := sourceID{name: sourceRef.Name}
		idx, ok := index[id]
		if !ok {
			idx = len(projections)
			index[id] = idx
			projections = append(projections, sourceProjection{
				Chain:     chain,
				Kind:      kind,
				Namespace: namespace,
				Source:    sourceRef.Name,
			})
		}

		proj := &projections[idx]
		if sourceRef.Key == nil {
			proj.WholeSource = true
			proj.Keys = nil
			continue
		}
		// Record the explicitly requested key for validation regardless of
		// whether the source is (or later becomes) whole-source; only the
		// mount selection in Keys is suppressed when the whole source
		// mounts.
		proj.RequiredKeys = append(proj.RequiredKeys, *sourceRef.Key)
		if !proj.WholeSource {
			proj.Keys = append(proj.Keys, *sourceRef.Key)
		}
	}

	for idx := range projections {
		if !projections[idx].WholeSource {
			projections[idx].Keys = dedupeSorted(projections[idx].Keys)
		}
		projections[idx].RequiredKeys = dedupeSorted(projections[idx].RequiredKeys)
		// Validate and record the mount directory for every projected
		// source, including one declared but not yet referenced by any
		// config URI, so an unsafe source name is rejected at planning
		// rather than when a volume is built.
		mountDir, err := filePath(chain, namespace, projections[idx].Source, nil)
		if err != nil {
			return nil, err
		}
		projections[idx].Path = mountDir
	}

	return projections, nil
}

// mountLayoutKey derives a stable identifier for the set of pod-local paths a
// proxy mounts, so a change that moves which paths a pod must mount can be told
// apart from one that does not. The config ConfigMap name is suffixed with this
// key: a mount-changing edit therefore publishes a fresh ConfigMap (and the
// Deployment rolls to pick it up), while an edit that leaves the mount layout
// untouched keeps publishing the same name, which Praxis hot-reloads in place.
//
// The layout includes file projections and the generated policy document names.
// A filename change publishes a new config/documents pair so running pods cannot
// reload a config_path before the independently updated documents volume has it.
// Document contents are excluded: editing an existing document still hot-reloads
// through the same ConfigMap pair without rolling the Deployment. For layouts
// with policy documents, validation-only RequiredKeys are excluded as well.
//
// TLS mounts are deliberately excluded: they already force a rollout through
// Listeners in computeStartupRevision, so keying on them here would rename every
// existing TLS proxy's ConfigMap on upgrade for no behavioral gain.
//
// With no file projections and no policy documents the key is empty, so a proxy
// with neither — every proxy predating file references — keeps publishing the
// historical, unsuffixed ConfigMap name with zero churn. A file-only proxy's key
// is unchanged from before policy documents participated. Projections are sorted
// by (Chain, Kind, Namespace, Source), and document names are sorted separately,
// so declaration order does not change the key. Keys within each projection are
// already sorted by planProjections. Neither input slice is changed.
func mountLayoutKey(projections []sourceProjection, policyDocumentNames []string) (string, error) {
	if len(projections) == 0 && len(policyDocumentNames) == 0 {
		return "", nil
	}
	sorted := slices.Clone(projections)
	slices.SortFunc(sorted, compareProjections)
	if len(policyDocumentNames) > 0 {
		type mountedProjection struct {
			Chain       string
			Kind        sourceKind
			Namespace   string
			Source      string
			Keys        []string
			WholeSource bool
			Path        string
		}
		var mounts []mountedProjection
		if sorted != nil {
			mounts = make([]mountedProjection, len(sorted))
		}
		for index, projection := range sorted {
			mounts[index] = mountedProjection{
				Chain: projection.Chain, Kind: projection.Kind, Namespace: projection.Namespace,
				Source: projection.Source, Keys: projection.Keys, WholeSource: projection.WholeSource,
				Path: projection.Path,
			}
		}
		names := slices.Clone(policyDocumentNames)
		slices.Sort(names)
		return computeRevision(mounts, names)
	}
	return computeRevision(sorted)
}

// compareProjections orders projections by (Chain, Kind, Namespace, Source):
// the identity that fixes a projection's pod-local mount path, and all that
// distinguishes one projection from another (planProjections rejects a
// same-name Secret/ConfigMap collision under one chain root).
func compareProjections(left, right sourceProjection) int {
	if c := strings.Compare(left.Chain, right.Chain); c != 0 {
		return c
	}
	if c := strings.Compare(string(left.Kind), string(right.Kind)); c != 0 {
		return c
	}
	if c := strings.Compare(left.Namespace, right.Namespace); c != 0 {
		return c
	}
	return strings.Compare(left.Source, right.Source)
}

// sortProjections canonicalises a projection slice in place by
// (Chain, Kind, Namespace, Source), so callers that render the pod's volumes
// and mounts from it produce a stable ordering regardless of the order
// references were declared in. Without it, reversing two file declarations —
// which leaves the mount layout (and mountLayoutKey) identical — would reorder
// the pod template's volumes and roll the Deployment for no behavioural change.
func sortProjections(projections []sourceProjection) {
	slices.SortFunc(projections, compareProjections)
}

// dedupeSorted returns a sorted copy of keys with duplicates removed.
func dedupeSorted(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	sorted := slices.Clone(keys)
	slices.Sort(sorted)
	return slices.Compact(sorted)
}
