package praxis

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
		if err := validatePathComponent(declaration.Name); err != nil {
			return nil, fmt.Errorf("token projection name %q: %w", declaration.Name, err)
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
		mountPath := serviceAccountProjectionRoot + "/" + declaration.Name
		plans = append(plans, serviceAccountTokenPlan{
			Name:     declaration.Name,
			FilePath: mountPath + "/" + serviceAccountTokenFile,
			Volume: corev1.Volume{
				Name: volumeName,
				VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
					DefaultMode: new(int32(volumeDefaultMode)),
					Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
						Audience: audience, ExpirationSeconds: new(expiration), Path: serviceAccountTokenFile,
					}}},
				}},
			},
			Mount: corev1.VolumeMount{Name: volumeName, MountPath: mountPath, ReadOnly: true},
		})
	}
	return plans, nil
}

// missingTokenProjectionUse identifies one consumer of an absent declaration.
type missingTokenProjectionUse struct {
	Chain, Filter, Alias, Projection string
	Policy                           types.NamespacedName
}

func serviceAccountTokenPath(name string) (string, error) {
	if err := validatePathComponent(name); err != nil {
		return "", fmt.Errorf("token projection name %q: %w", name, err)
	}
	return serviceAccountProjectionRoot + "/" + name + "/" + serviceAccountTokenFile, nil
}

// formatMissingTokenProjections bounds diagnostics while accounting for omitted uses.
func formatMissingTokenProjections(uses []missingTokenProjectionUse, limit int) string {
	messages := make([]string, 0, len(uses))
	for _, use := range uses {
		where := fmt.Sprintf("chain %q filter %q", use.Chain, use.Filter)
		if use.Policy.Name != "" {
			where += fmt.Sprintf(" policy %s/%s", use.Policy.Namespace, use.Policy.Name)
		}
		messages = append(messages, fmt.Sprintf("%s alias %q: token projection %q not declared", where, use.Alias, use.Projection))
	}
	slices.Sort(messages)
	messages = slices.Compact(messages)
	total := len(messages)
	var builder strings.Builder
	shown := 0
	for index, message := range messages {
		separator := ""
		if index > 0 {
			separator = "; "
		}
		suffix := ""
		if omitted := total - index - 1; omitted > 0 {
			suffix = fmt.Sprintf("; %d token references total, %d omitted", total, omitted)
		}
		if builder.Len()+len(separator)+len(message)+len(suffix) > limit {
			break
		}
		builder.WriteString(separator)
		builder.WriteString(message)
		shown++
	}
	if shown < total {
		if shown > 0 {
			builder.WriteString("; ")
		}
		fmt.Fprintf(&builder, "%d token references total, %d omitted", total, total-shown)
	}
	return builder.String()
}
