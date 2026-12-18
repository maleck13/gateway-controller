package praxis

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

func (r *ProxyReconciler) reconcileService(ctx context.Context, proxy *praxisv1alpha1.Proxy) error {
	desired := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      proxy.Name,
			Namespace: proxy.Namespace,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, uncachedGetClient{Client: r.Client, reader: r.APIReader}, desired, func() error {
		if err := ensureControlledBy(desired, proxy, schema.GroupResource{Group: "", Resource: "services"}); err != nil {
			return err
		}
		if err := controllerutil.SetControllerReference(proxy, desired, r.Scheme); err != nil {
			return err
		}
		setManagedByLabel(desired)
		desired.Spec.Selector = proxyLabels(proxy)
		desired.Spec.Type = serviceType(proxy)
		// On update, CreateOrUpdate has already fetched the stored
		// Service into desired, so its ports still carry the node
		// ports the API server allocated. Capture them before the
		// rebuild — a desired port list without them differs from the
		// stored Service on every reconcile and leans on the API
		// server's update-time stickiness to keep the allocation —
		// and carry them onto the rebuilt ports with matching names
		// while the desired type still allocates node ports. Leaving
		// the NodePort type (or never having used it) rebuilds the
		// ports unallocated, which clears node ports the API server
		// rejects on a ClusterIP Service.
		allocated := nodePortsByName(desired.Spec.Ports)
		desired.Spec.Ports = buildServicePorts(proxy)
		if serviceTypeAllocatesNodePorts(desired.Spec.Type) {
			retainNodePorts(desired.Spec.Ports, allocated)
		}
		families, familyPolicy := serviceIPFamilies(proxy)
		desired.Spec.IPFamilyPolicy = &familyPolicy
		// A nil family list asks the API server to allocate what the
		// cluster supports, so the field stays unset on create and is
		// never rewritten on update, where the families are immutable.
		if families != nil {
			desired.Spec.IPFamilies = families
		}
		return nil
	})
	return err
}

// serviceIPFamilies returns the address families the proxy's Service
// must allocate cluster IPs in, and the policy that requests them, so a
// published Service only carries traffic the proxy's application
// listeners can accept.
//
// A listener binds IPv4 unless it names an IPv6 address: the spec default
// (and the renderer's default bind) is the IPv4 wildcard, which never
// accepts a connection to an IPv6 address, while the IPv6 wildcard ::
// accepts both families. The Service therefore follows the listeners.
// IPv4-only and IPv6-only binds keep their family explicitly — today's
// behavior on IPv4 clusters, and a compatible choice on dual-stack
// clusters whose primary family is IPv6, where a defaulted Service would
// be unreachable for the default binds.
//
// Listeners that each accept both families (the IPv6 wildcard) are
// unconstrained: the Service requests PreferDualStack and leaves the
// families unset, so the API server allocates what the cluster supports —
// both on dual-stack clusters, the one available family on single-family
// clusters, instead of rejecting the Service for requesting a family the
// cluster cannot allocate.
//
// A mix of IPv4-only and IPv6-only listeners leaves no single family that
// serves every listener, so the Service must carry both and requests them
// explicitly; single-family clusters reject it rather than publish a
// Service half the listeners cannot accept. A proxy without listeners
// keeps the explicit IPv4 default the controller has always published.
func serviceIPFamilies(proxy *praxisv1alpha1.Proxy) ([]corev1.IPFamily, corev1.IPFamilyPolicy) {
	if len(proxy.Spec.Listeners) == 0 {
		return []corev1.IPFamily{corev1.IPv4Protocol}, corev1.IPFamilyPolicySingleStack
	}
	onlyV4, onlyV6 := false, false
	for i := range proxy.Spec.Listeners {
		v4, v6 := listenerBindFamilies(proxy.Spec.Listeners[i].BindAddress)
		onlyV4, onlyV6 = onlyV4 || (v4 && !v6), onlyV6 || (v6 && !v4)
	}
	switch {
	case onlyV4 && onlyV6:
		return []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol}, corev1.IPFamilyPolicyPreferDualStack
	case onlyV6:
		return []corev1.IPFamily{corev1.IPv6Protocol}, corev1.IPFamilyPolicySingleStack
	case onlyV4:
		return []corev1.IPFamily{corev1.IPv4Protocol}, corev1.IPFamilyPolicySingleStack
	default:
		return nil, corev1.IPFamilyPolicyPreferDualStack
	}
}

// retainedFamilyConflict reports a spec whose Service family request
// cannot be met by the existing Service. The request is the family set
// serviceIPFamilies computes and reconcileService writes, so the two
// stay consistent: a spec that keeps requesting exactly the allocated
// families never conflicts — including mixed single-family binds,
// where each family serves only the listeners that accept it and the
// dual-stack Service carries traffic for both. Service IP families are
// immutable, so a request that changes the allocated set — dropping a
// family the Service retains, or adding one it lacks — can never be
// published while that Service exists; the caller rejects the change
// before publishing configuration or workloads. A spec that leaves the
// families for the cluster to choose accepts any allocation, and a
// Service with no allocated families constrains nothing. Existing Services
// not controlled by the Proxy are left to reconcileService's ownership guard.
func retainedFamilyConflict(proxy *praxisv1alpha1.Proxy, svc *corev1.Service) error {
	if !svc.CreationTimestamp.IsZero() && !metav1.IsControlledBy(svc, proxy) {
		return nil
	}
	if len(svc.Spec.IPFamilies) == 0 {
		return nil
	}
	desired, _ := serviceIPFamilies(proxy)
	if desired == nil || slices.Equal(desired, svc.Spec.IPFamilies) {
		return nil
	}
	dropped := familiesOnlyIn(svc.Spec.IPFamilies, desired)
	added := familiesOnlyIn(desired, svc.Spec.IPFamilies)
	var conflicts []string
	for i := range proxy.Spec.Listeners {
		listener := &proxy.Spec.Listeners[i]
		acceptsV4, acceptsV6 := listenerBindFamilies(listener.BindAddress)
		bind := "0.0.0.0" // the spec default for an unset bind
		if listener.BindAddress != nil {
			bind = *listener.BindAddress
		}
		for _, family := range dropped {
			if (family == corev1.IPv4Protocol && !acceptsV4) || (family == corev1.IPv6Protocol && !acceptsV6) {
				conflicts = append(conflicts, fmt.Sprintf("listener %q binds %s, which does not accept %s", listener.Name, bind, family))
			}
		}
		for _, family := range added {
			if (family == corev1.IPv4Protocol && acceptsV4 && !acceptsV6) || (family == corev1.IPv6Protocol && acceptsV6 && !acceptsV4) {
				conflicts = append(conflicts, fmt.Sprintf("listener %q binds %s, which requires %s", listener.Name, bind, family))
			}
		}
	}
	if len(conflicts) == 0 {
		// Every dropped or added family has a listener that no longer
		// accepts it or now requires it, except when the family set is
		// identical in a different order (primary family mismatch) or a
		// spec's listeners were removed entirely.
		if len(dropped) == 0 && len(added) == 0 && len(desired) > 0 {
			conflicts = append(conflicts, fmt.Sprintf("the Service primary IP family is %s, while the proxy requests %s first", svc.Spec.IPFamilies[0], desired[0]))
		} else {
			conflicts = append(conflicts, fmt.Sprintf("the spec requests %s while no listener binds them", familyList(desired)))
		}
	}
	return fmt.Errorf("the Service %s/%s retains %s, but the proxy requests %s (%s); Service IP families are immutable, so revert the bindAddress or delete the Service to reallocate",
		svc.Namespace, svc.Name, familyList(svc.Spec.IPFamilies), familyList(desired), strings.Join(conflicts, "; "))
}

// familiesOnlyIn returns the families of a that b does not contain.
func familiesOnlyIn(a, b []corev1.IPFamily) []corev1.IPFamily {
	var only []corev1.IPFamily
	for _, family := range a {
		if !slices.Contains(b, family) {
			only = append(only, family)
		}
	}
	return only
}

// familyList renders families for a condition message.
func familyList(families []corev1.IPFamily) string {
	parts := make([]string, 0, len(families))
	for _, family := range families {
		parts = append(parts, string(family))
	}
	return strings.Join(parts, ", ")
}

// listenerBindFamilies reports which address families a listener's bind
// address accepts. A nil bind renders as the IPv4 wildcard. An unparseable
// bind cannot name an IPv6 address, so it is treated like the IPv4 default
// rather than pinning the Service to a family the listener may not accept.
func listenerBindFamilies(bind *string) (v4, v6 bool) {
	if bind == nil {
		return true, false
	}
	ip := net.ParseIP(*bind)
	switch {
	case ip == nil, ip.To4() != nil:
		return true, false
	case ip.IsUnspecified():
		return true, true
	default:
		return false, true
	}
}

func serviceType(proxy *praxisv1alpha1.Proxy) corev1.ServiceType {
	if proxy.Spec.Service != nil && proxy.Spec.Service.Type != nil {
		return corev1.ServiceType(*proxy.Spec.Service.Type)
	}
	return corev1.ServiceTypeClusterIP
}

func buildServicePorts(proxy *praxisv1alpha1.Proxy) []corev1.ServicePort {
	ports := make([]corev1.ServicePort, 0, len(proxy.Spec.Listeners))
	for _, listener := range proxy.Spec.Listeners {
		ports = append(ports, corev1.ServicePort{
			Name:       listener.Name,
			Port:       listener.Port,
			TargetPort: intstr.FromString(listener.Name),
			Protocol:   corev1.ProtocolTCP,
		})
	}
	return ports
}

// serviceTypeAllocatesNodePorts reports whether the API server
// allocates node ports for Services of the type.
func serviceTypeAllocatesNodePorts(serviceType corev1.ServiceType) bool {
	return serviceType == corev1.ServiceTypeNodePort || serviceType == corev1.ServiceTypeLoadBalancer
}

// nodePortsByName maps port name to the node port the API server
// allocated for it.
func nodePortsByName(ports []corev1.ServicePort) map[string]int32 {
	allocated := make(map[string]int32, len(ports))
	for _, port := range ports {
		if port.NodePort > 0 {
			allocated[port.Name] = port.NodePort
		}
	}
	return allocated
}

// retainNodePorts carries allocated node ports onto rebuilt ports with
// matching names, keeping the allocations stable across reconciles.
// Ports without a matching allocation — added or renamed listeners, or
// a switch to a type without node ports — stay unallocated for the API
// server to assign or clear.
func retainNodePorts(ports []corev1.ServicePort, allocated map[string]int32) {
	for i := range ports {
		if nodePort, ok := allocated[ports[i].Name]; ok {
			ports[i].NodePort = nodePort
		}
	}
}
