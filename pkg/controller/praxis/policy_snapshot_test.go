package praxis

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// changingPolicyReader models an API update between reads. Each Get fills the
// caller's object with a separate copy, as a real Kubernetes reader does.
type changingPolicyReader struct {
	client.Reader
	snapshots map[types.NamespacedName][]*praxisv1alpha1.Policy
	gets      map[types.NamespacedName]int
}

func (r *changingPolicyReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	policy, isPolicy := obj.(*praxisv1alpha1.Policy)
	snapshots := r.snapshots[key]
	if !isPolicy || len(snapshots) == 0 {
		return r.Reader.Get(ctx, key, obj, opts...)
	}
	index := min(r.gets[key], len(snapshots)-1)
	r.gets[key]++
	snapshots[index].DeepCopyInto(policy)
	return nil
}

func snapshotPolicy(version string, generation int32, withFiles bool) *praxisv1alpha1.Policy {
	timeout := generation + 10
	policy := &praxisv1alpha1.Policy{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default", Name: "guard", Generation: int64(generation), UID: types.UID("uid-" + version),
		},
		Spec: praxisv1alpha1.PolicySpec{
			Document: "version: " + version + "\n",
			Filter:   &praxisv1alpha1.PolicyFilterConfig{InitTimeoutSeconds: &timeout},
		},
	}
	if withFiles {
		policy.Spec.Document += "file: praxis://files/keys\n"
		policy.Spec.Files = []praxisv1alpha1.FileReference{{
			Name: "keys", ConfigMapRef: &praxisv1alpha1.FileSourceRef{Name: "source-" + version},
		}}
	}
	return policy
}

func TestRenderProxyConfig_OnePolicySnapshotPerRender(t *testing.T) {
	t.Parallel()
	for _, withFiles := range []bool{false, true} {
		name := "fileless"
		if withFiles {
			name = "with files"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			first := snapshotPolicy("first", 1, withFiles)
			second := snapshotPolicy("second", 2, withFiles)
			key := client.ObjectKeyFromObject(first)
			reader := &changingPolicyReader{
				Reader: newRenderReader(t),
				snapshots: map[types.NamespacedName][]*praxisv1alpha1.Policy{
					key: {first, second},
				},
				gets: make(map[types.NamespacedName]int),
			}
			spec := policyFileRefSpec("")
			spec.FilterChains[0].Name = "a"
			// Implicit and explicit references to the Proxy namespace identify
			// the same Policy, including repeated entries within one chain.
			spec.FilterChains[0].Filters = append(spec.FilterChains[0].Filters, praxisv1alpha1.FilterEntry{
				Name: "again", Ref: &praxisv1alpha1.FilterReference{
					Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Namespace: "default", Name: "guard",
				},
			})
			spec.FilterChains = append(spec.FilterChains, praxisv1alpha1.ProxyFilterChain{
				Name: "b", Filters: []praxisv1alpha1.FilterEntry{{
					Name: "guard", Ref: &praxisv1alpha1.FilterReference{
						Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Namespace: "default", Name: "guard",
					},
				}},
			})
			for index, snapshot := range []*praxisv1alpha1.Policy{first, second} {
				rendered, err := renderProxyConfig(t.Context(), reader, spec, "default", "")
				if err != nil {
					t.Fatalf("render snapshot %d: %v", index, err)
				}
				if reader.gets[key] != index+1 {
					t.Errorf("Policy Gets after render %d = %d, want %d", index+1, reader.gets[key], index+1)
				}
				assertRenderedPolicySnapshot(t, rendered, snapshot, withFiles)
			}
		})
	}
}

func assertRenderedPolicySnapshot(t *testing.T, rendered *renderedConfig, snapshot *praxisv1alpha1.Policy, withFiles bool) {
	t.Helper()
	key := client.ObjectKeyFromObject(snapshot)
	if got := rendered.RenderedPolicies[key]; got.Generation != snapshot.Generation || got.UID != snapshot.UID || len(rendered.RenderedPolicies) != 1 {
		t.Errorf("rendered Policy metadata = %+v, want generation %d and UID %q", rendered.RenderedPolicies, snapshot.Generation, snapshot.UID)
	}
	var config nativeConfig
	if err := yaml.Unmarshal([]byte(rendered.Config), &config); err != nil {
		t.Fatal(err)
	}
	var expectedDocument map[string]string
	if err := yaml.Unmarshal([]byte(snapshot.Spec.Document), &expectedDocument); err != nil {
		t.Fatal(err)
	}
	for _, chain := range config.FilterChains {
		if chain.Name != "a" && chain.Name != "b" {
			continue
		}
		path := "/etc/praxis/policies/default_guard.yaml"
		if withFiles {
			path = "/etc/praxis/policies/" + chain.Name + "_default_guard.yaml"
		}
		for _, filter := range chain.Filters {
			if filter["config_path"] != path || filter["init_timeout_secs"] != float64(*snapshot.Spec.Filter.InitTimeoutSeconds) {
				t.Errorf("chain %q filter must use snapshot generation %d: %+v", chain.Name, snapshot.Generation, filter)
			}
		}
		var document map[string]string
		if err := yaml.Unmarshal([]byte(rendered.PolicyDocuments[path]), &document); err != nil {
			t.Fatal(err)
		}
		if document["version"] != expectedDocument["version"] {
			t.Errorf("chain %q document version = %q, want %q", chain.Name, document["version"], expectedDocument["version"])
		}
		if withFiles {
			source := snapshot.Spec.Files[0].ConfigMapRef.Name
			want := "/var/run/praxis/filter-chains/" + chain.Name + "/files/default/" + source
			if document["file"] != want {
				t.Errorf("chain %q document path = %q, want snapshot path %q", chain.Name, document["file"], want)
			}
		} else if rendered.PolicyDocuments[path] != snapshot.Spec.Document {
			t.Errorf("fileless document must retain snapshot %d verbatim", snapshot.Generation)
		}
	}
	if withFiles {
		if len(rendered.Projections) != 2 || len(rendered.PolicyDocuments) != 2 {
			t.Errorf("two chains must publish two documents/projections: documents=%v projections=%+v", rendered.PolicyDocuments, rendered.Projections)
		}
		for _, projection := range rendered.Projections {
			wantSource := snapshot.Spec.Files[0].ConfigMapRef.Name
			if projection.Source != wantSource || projection.Namespace != snapshot.Namespace ||
				!strings.HasSuffix(projection.Path, "/"+wantSource) {
				t.Errorf("projection must use snapshot generation %d: %+v", snapshot.Generation, projection)
			}
		}
	} else if len(rendered.PolicyDocuments) != 1 || len(rendered.Projections) != 0 {
		t.Errorf("fileless snapshot must share one document and no projections: documents=%v projections=%+v", rendered.PolicyDocuments, rendered.Projections)
	}
}

func TestRenderProxyConfig_PolicySnapshotsAreNamespaced(t *testing.T) {
	t.Parallel()
	local := snapshotPolicy("local", 1, false)
	remote := snapshotPolicy("remote", 2, false)
	remote.Namespace = "shared"
	reader := &changingPolicyReader{
		Reader: newRenderReader(t),
		snapshots: map[types.NamespacedName][]*praxisv1alpha1.Policy{
			client.ObjectKeyFromObject(local): {local}, client.ObjectKeyFromObject(remote): {remote},
		},
		gets: make(map[types.NamespacedName]int),
	}
	spec := policyFileRefSpec("")
	spec.FilterChains[0].Filters = append(spec.FilterChains[0].Filters, praxisv1alpha1.FilterEntry{
		Name: "remote", Ref: &praxisv1alpha1.FilterReference{
			Group: praxisv1alpha1.Group, Kind: praxisv1alpha1.PolicyKind, Namespace: remote.Namespace, Name: remote.Name,
		},
	})
	rendered, err := renderProxyConfig(t.Context(), reader, spec, "default", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, policy := range []*praxisv1alpha1.Policy{local, remote} {
		key := client.ObjectKeyFromObject(policy)
		path := "/etc/praxis/policies/" + policy.Namespace + "_guard.yaml"
		if reader.gets[key] != 1 || rendered.PolicyDocuments[path] != policy.Spec.Document {
			t.Errorf("Policy %s must retain its own snapshot: reads=%v documents=%v", key, reader.gets, rendered.PolicyDocuments)
		}
		if got := rendered.RenderedPolicies[key]; got.Generation != policy.Generation || got.UID != policy.UID {
			t.Errorf("Policy %s metadata = %+v, want generation %d/UID %q", key, got, policy.Generation, policy.UID)
		}
	}
}
