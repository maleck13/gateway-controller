package praxis

import (
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func TestPlanServiceAccountTokensCanonical(t *testing.T) {
	t.Parallel()

	first := []praxisv1alpha1.ServiceAccountToken{
		{Name: "z-unused", Audience: new("receiver")},
		{Name: "alpha"},
	}
	reordered := []praxisv1alpha1.ServiceAccountToken{
		{Name: "alpha", ExpirationSeconds: new(int64(3600))},
		{Name: "z-unused", Audience: new("receiver"), ExpirationSeconds: new(int64(3600))},
	}
	got, err := planServiceAccountTokens(first)
	if err != nil {
		t.Fatal(err)
	}
	other, err := planServiceAccountTokens(reordered)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, other) {
		t.Fatalf("reordered and explicitly defaulted plans differ:\n%+v\n%+v", got, other)
	}
	if len(got) != 2 || got[0].Name != "alpha" || got[1].Name != "z-unused" {
		t.Fatalf("plans do not retain all declarations in name order: %+v", got)
	}
	if first[0].Name != "z-unused" || first[1].ExpirationSeconds != nil {
		t.Fatalf("planner mutated input: %+v", first)
	}
}

func TestPlanServiceAccountTokensProjection(t *testing.T) {
	t.Parallel()

	input := []praxisv1alpha1.ServiceAccountToken{{
		Name: "alpha", Audience: new("receiver"), ExpirationSeconds: new(int64(7200)),
	}}
	got, err := planServiceAccountTokens(input)
	if err != nil {
		t.Fatal(err)
	}
	want := []serviceAccountTokenPlan{{
		Name:     "alpha",
		FilePath: "/var/run/praxis/service-account-tokens/alpha/token",
		Volume: corev1.Volume{
			Name: "sat-8ed3f6ad685b959ead7022518e1af76c",
			VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
				DefaultMode: new(int32(0644)),
				Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
					Audience: "receiver", ExpirationSeconds: new(int64(7200)), Path: "token",
				}}},
			}},
		},
		Mount: corev1.VolumeMount{
			Name: "sat-8ed3f6ad685b959ead7022518e1af76c", MountPath: "/var/run/praxis/service-account-tokens/alpha",
			ReadOnly: true,
		},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("plan = %+v, want %+v", got, want)
	}
	*input[0].Audience = "changed"
	*input[0].ExpirationSeconds = 8000
	projection := got[0].Volume.Projected.Sources[0].ServiceAccountToken
	if projection.Audience != "receiver" || *projection.ExpirationSeconds != 7200 {
		t.Fatal("plan shares mutable fields with input")
	}
	*projection.ExpirationSeconds = 9000
	if *input[0].ExpirationSeconds != 8000 {
		t.Fatal("input shares its expiration pointer with the plan")
	}
}

func TestPlanServiceAccountTokensOmittedAudienceAndEmptyInventory(t *testing.T) {
	t.Parallel()

	empty, err := planServiceAccountTokens(nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty plan = %+v, error = %v", empty, err)
	}
	got, err := planServiceAccountTokens([]praxisv1alpha1.ServiceAccountToken{{Name: "unused"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("unused declaration missing: %+v", got)
	}
	projection := got[0].Volume.Projected.Sources[0].ServiceAccountToken
	if projection.Audience != "" || projection.ExpirationSeconds == nil || *projection.ExpirationSeconds != 3600 {
		t.Fatalf("omitted audience/lifetime not preserved/defaulted: %+v", projection)
	}
}

func TestPlanServiceAccountTokensLongName(t *testing.T) {
	t.Parallel()

	name := strings.Repeat("a", 63)
	got, err := planServiceAccountTokens([]praxisv1alpha1.ServiceAccountToken{{Name: name}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d projections, want 1", len(got))
	}
	if got[0].FilePath != "/var/run/praxis/service-account-tokens/"+name+"/token" {
		t.Fatalf("incorrect token path %q", got[0].FilePath)
	}
	if len(got[0].Volume.Name) != 36 || len(validation.IsDNS1123Label(got[0].Volume.Name)) != 0 {
		t.Fatalf("invalid volume name %q", got[0].Volume.Name)
	}
	if got[0].Mount.Name != got[0].Volume.Name || got[0].Mount.MountPath != strings.TrimSuffix(got[0].FilePath, "/token") {
		t.Fatalf("incorrect mount: %+v", got[0].Mount)
	}
}

func TestPlanServiceAccountTokensRejectsUnsafeAndDuplicateNames(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"", ".", "..", "../escape", "name/other", "/absolute", "name\\path", "name\x00path"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := planServiceAccountTokens([]praxisv1alpha1.ServiceAccountToken{{Name: "valid"}, {Name: name}})
			if err == nil || len(got) != 0 {
				t.Fatalf("unsafe name %q: plan = %+v, error = %v", name, got, err)
			}
		})
	}
	got, err := planServiceAccountTokens([]praxisv1alpha1.ServiceAccountToken{{Name: "same"}, {Name: "same"}})
	if err == nil || len(got) != 0 {
		t.Fatalf("duplicate declarations: plan = %+v, error = %v", got, err)
	}
}
