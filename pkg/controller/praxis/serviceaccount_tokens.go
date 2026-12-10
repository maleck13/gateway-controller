package praxis

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const (
	serviceAccountProjectionRoot  = "/var/run/praxis/service-account-tokens"
	serviceAccountTokenFile       = "token"
	defaultTokenExpirationSeconds = int64(3600)
)

// serviceAccountTokenPlan describes a Proxy-owned token projection, independent
// of the per-chain Secret and ConfigMap projections.
type serviceAccountTokenPlan struct {
	Name     string
	FilePath string
	Volume   corev1.Volume
	Mount    corev1.VolumeMount
}

// planServiceAccountTokens builds the canonical inventory without accessing
// Kubernetes or retaining pointers to the declarations supplied by the caller.
func planServiceAccountTokens(declarations []praxisv1alpha1.ServiceAccountToken) ([]serviceAccountTokenPlan, error) {
	if len(declarations) == 0 {
		return nil, nil
	}

	sorted := slices.Clone(declarations)
	slices.SortFunc(sorted, func(a, b praxisv1alpha1.ServiceAccountToken) int {
		return strings.Compare(a.Name, b.Name)
	})

	plans := make([]serviceAccountTokenPlan, 0, len(sorted))
	volumeNames := make(map[string]string, len(sorted))
	for _, declaration := range sorted {
		tokenPath, err := serviceAccountTokenPath(declaration.Name)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256([]byte(declaration.Name))
		volumeName := "sat-" + hex.EncodeToString(sum[:16])
		if previous, found := volumeNames[volumeName]; found {
			return nil, fmt.Errorf("token projection %q collides with %q at volume %q", declaration.Name, previous, volumeName)
		}
		volumeNames[volumeName] = declaration.Name

		audience := ""
		if declaration.Audience != nil {
			audience = *declaration.Audience
		}
		expiration := defaultTokenExpirationSeconds
		if declaration.ExpirationSeconds != nil {
			expiration = *declaration.ExpirationSeconds
		}
		plans = append(plans, serviceAccountTokenPlan{
			Name:     declaration.Name,
			FilePath: tokenPath,
			Volume: corev1.Volume{
				Name: volumeName,
				VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
					DefaultMode: new(int32(volumeDefaultMode)),
					Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
						Audience: audience, ExpirationSeconds: new(expiration), Path: serviceAccountTokenFile,
					}}},
				}},
			},
			Mount: corev1.VolumeMount{Name: volumeName, MountPath: path.Dir(tokenPath), ReadOnly: true},
		})
	}
	return plans, nil
}

// missingTokenProjectionUse identifies one consumer of an absent declaration.
type missingTokenProjectionUse struct {
	Chain, Filter, Alias, Projection string
	Policy                           types.NamespacedName
}

// Every diagnostic is at least this long, even with empty identifiers. Keeping
// this many canonical samples is enough to fill any condition message budget.
const maxMissingTokenSamples = maxConditionMessageLen / len(`chain "" filter "" alias "": token projection "" not declared`)

// missingTokenProjections counts every use while retaining only a bounded sample.
// Policy alias inventories use the same shape with no consumer attribution.
type missingTokenProjections struct {
	Total   int
	Samples []missingTokenProjectionUse
}

// findMissingTokenProjections checks aliases against the name-sorted token inventory.
func findMissingTokenProjections(files []praxisv1alpha1.FileReference, tokens []serviceAccountTokenPlan) missingTokenProjections {
	var missing missingTokenProjections
	for _, ref := range files {
		tokenRef := ref.ServiceAccountTokenRef
		if tokenRef == nil {
			continue
		}
		_, found := slices.BinarySearchFunc(tokens, tokenRef.Name,
			func(token serviceAccountTokenPlan, name string) int { return strings.Compare(token.Name, name) })
		if found {
			continue
		}
		missing.Total++
		missing.addSample(missingTokenProjectionUse{Alias: ref.Name, Projection: tokenRef.Name})
	}
	return missing
}

func (missing *missingTokenProjections) addSample(use missingTokenProjectionUse) {
	index, found := slices.BinarySearchFunc(missing.Samples, use, compareMissingTokenUses)
	if found || index >= maxMissingTokenSamples {
		return
	}
	if len(missing.Samples) < maxMissingTokenSamples {
		missing.Samples = append(missing.Samples, missingTokenProjectionUse{})
	}
	copy(missing.Samples[index+1:], missing.Samples[index:len(missing.Samples)-1])
	missing.Samples[index] = use
}

func compareMissingTokenUses(a, b missingTokenProjectionUse) int {
	left := [...]string{a.Policy.Namespace, a.Policy.Name, a.Chain, a.Filter, a.Alias, a.Projection}
	right := [...]string{b.Policy.Namespace, b.Policy.Name, b.Chain, b.Filter, b.Alias, b.Projection}
	for i := range left {
		if order := strings.Compare(left[i], right[i]); order != 0 {
			return order
		}
	}
	return 0
}

func serviceAccountTokenPath(name string) (string, error) {
	if err := validatePathComponent(name); err != nil {
		return "", fmt.Errorf("token projection name %q: %w", name, err)
	}
	return serviceAccountProjectionRoot + "/" + name + "/" + serviceAccountTokenFile, nil
}

// formatMissingTokenProjections formats only the samples that fit the budget.
func formatMissingTokenProjections(uses missingTokenProjections, limit int) string {
	if limit <= 0 || uses.Total == 0 {
		return ""
	}
	limit = min(limit, maxConditionMessageLen)
	var builder strings.Builder
	shown := 0
	for _, use := range uses.Samples {
		where := fmt.Sprintf("chain %q filter %q", use.Chain, use.Filter)
		if use.Policy.Name != "" {
			where += fmt.Sprintf(" policy %s/%s", use.Policy.Namespace, use.Policy.Name)
		}
		message := fmt.Sprintf("%s alias %q: token projection %q not declared", where, use.Alias, use.Projection)
		separator := ""
		if shown > 0 {
			separator = "; "
		}
		suffix := ""
		if omitted := uses.Total - shown - 1; omitted > 0 {
			suffix = fmt.Sprintf("; %d token references total, %d omitted", uses.Total, omitted)
		}
		if builder.Len()+len(separator)+len(message)+len(suffix) > limit {
			break
		}
		builder.WriteString(separator)
		builder.WriteString(message)
		shown++
	}
	if shown < uses.Total {
		if shown > 0 {
			builder.WriteString("; ")
		}
		fmt.Fprintf(&builder, "%d token references total, %d omitted", uses.Total, uses.Total-shown)
	}
	return truncateToRuneBoundary(builder.String(), limit)
}
