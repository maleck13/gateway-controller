# File dependencies for filters and Policies

Use `praxis://files/<name>` to give a filter or Policy access to a Kubernetes
ConfigMap, Secret or named ServiceAccount token. You declare the file and its
local alias; the controller mounts it read-only and supplies its path.

## Quickstart: allow or block requests with a ConfigMap

This example puts one setting in a ConfigMap and reads it from a Policy:
`allow_requests: true` allows a fixed HTTP response, and `false` blocks it.
You need a Kubernetes cluster with the controller installed, `kubectl` and
`curl`. See [Getting started](../getting-started.md) for cluster setup.

The example uses a dedicated `file-demo` namespace and a pinned Praxis image
that includes the Policy Engine. It needs no upstream server or certificates.

### 1. Create the configuration

Save this as `file-demo.yaml`:

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: file-demo
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: request-settings
  namespace: file-demo
data:
  settings.yaml: |
    data:
      demo:
        allow_requests: true
---
apiVersion: praxis.io/v1alpha1
kind: Policy
metadata:
  name: file-demo
  namespace: file-demo
spec:
  files:
    - name: settings
      configMapRef:
        name: request-settings
        key: settings.yaml
  document: |
    engine_settings:
      dispatch: policy
    global:
      attribute_files:
        - "praxis://files/settings"
      authorization:
        pre_invocation:
          - "require(data.demo.allow_requests == true)"
---
apiVersion: praxis.io/v1alpha1
kind: Proxy
metadata:
  name: file-demo
  namespace: file-demo
spec:
  image: ghcr.io/praxis-proxy/praxis@sha256:02a5e7f8b7999516e5311cb80deb40b43dd30ef98e0a1a8c92d6d6fdd15ace2b
  listeners:
    - name: http
      port: 8080
      filterChains: [demo]
  filterChains:
    - name: demo
      filters:
        - name: file-policy
          ref:
            group: praxis.io
            kind: Policy
            name: file-demo
        - name: response
          inlineFilter:
            type: static_response
            config:
              status: 200
              body: "Allowed by the file-backed policy"
```

`settings` is the Policy's local alias. `request-settings` is the ConfigMap,
and `settings.yaml` is the key containing the file. The Policy Engine loads
that file through
[`global.attribute_files`](https://github.com/praxis-proxy/policy/blob/main/docs/content/apl/attributes.md)
and checks its value on each request.

Apply the manifest and wait for the Proxy:

```bash
kubectl apply -f file-demo.yaml
kubectl -n file-demo wait --for=condition=Ready proxies.praxis.io/file-demo --timeout=120s
```

### 2. Send a request

In one terminal, forward a local port to the Proxy:

```bash
kubectl -n file-demo port-forward service/file-demo 18080:8080
```

Leave that command running. In another terminal:

```bash
curl -i http://localhost:18080/
```

Expect HTTP 200 and the body `Allowed by the file-backed policy`.

### 3. Change the file and check the result

In `file-demo.yaml`, change the ConfigMap's `allow_requests` value to `false`
and apply it again:

```bash
kubectl apply -f file-demo.yaml
```

The Policy Engine reads this attribute file at startup. Recreate the demo Pod
to load the changed setting:

```bash
kubectl -n file-demo delete pod -l app.kubernetes.io/instance=file-demo
kubectl -n file-demo rollout status deployment/file-demo --timeout=120s
```

Stop the old port-forward command with Ctrl-C and run it again. Repeat the
`curl` request: expect HTTP 403. The response changed because the Policy read
the changed file.

Set `allow_requests` back to `true`, apply the manifest and repeat the Pod
replacement and port-forward steps to restore HTTP 200.

The remaining examples add references to an existing Proxy. You can edit the
Proxy section of `file-demo.yaml` or use your own Proxy, substituting its
namespace, name and filter chain. Keep its other required configuration and
apply the edited manifest. Use
[Check the configuration](#check-the-configuration) after making changes.

## ServiceAccount tokens

Choose a filter or Policy Engine component that supports reading a token from a
file and rereading it after rotation. You will need its documented token-file
setting and a receiver that accepts Kubernetes-issued ServiceAccount tokens.
These steps configure the mounted file and its references; supply the
consumer's authentication settings from its own documentation. Verify
authentication and use of rotated tokens with your runtime and receiver before
relying on this configuration.

### Select the account and declare the token

Create an account in the Proxy's namespace, or use an existing one. Save this
as `service-account.yaml`:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: praxis-caller
  namespace: file-demo
```

```bash
kubectl apply -f service-account.yaml
```

Add these fields to the existing Proxy's `spec`, keeping its image, listeners
and filter chains:

```yaml
serviceAccountName: praxis-caller
serviceAccountTokens:
  - name: backend-auth
    audience: backend.example.com
    expirationSeconds: 3600
```

Replace the audience with one accepted by your receiver. Configure the receiver
to validate Kubernetes-issued tokens and authorise this ServiceAccount; a
projection does not configure the receiver or grant permissions. Manage any
required RBAC bindings separately. The controller does not create accounts,
bindings or token Secrets.

All declarations use the selected account in the Proxy's namespace. Each is
mounted even when unused. The requested lifetime defaults to 3600 seconds;
accepted requests range from 600 to 4294967296 seconds, and cluster configuration
determines the issued lifetime. Omit `audience` to use the API server's default
audience. A non-empty token inventory requires `serviceAccountName`.

### Reference it from an inline filter

Add this entry to the existing filter's `inlineFilter.files`:

```yaml
- name: backend-token
  serviceAccountTokenRef:
    name: backend-auth
```

In that filter's `inlineFilter.config`, set its documented token-file option to
`praxis://files/backend-token`. Keep the filter's other required settings,
including routing and receiver TLS trust.

`backend-token` is the filter's local alias; `backend-auth` is the Proxy's
projection declaration. Core rewrites the URI to:

```text
/var/run/praxis/service-account-tokens/backend-auth/token
```

The same declaration provides the same path across filter chains. The token is
mounted read-only. Kubernetes rotates the file; the consumer must reread it to
send the updated token.

### Reference it from a Policy

Add this alias to an existing Policy's `spec.files`:

```yaml
- name: policy-token
  serviceAccountTokenRef:
    name: backend-auth
```

In that Policy's `spec.document`, use `praxis://files/policy-token` in a
token-file setting documented by the component configured in the Policy
Engine document. The URI resolves to the same token path above. Apply your
edited Policy manifest before applying the Proxy that references it.

Reference the Policy from the Proxy's chain as usual:

```yaml
- name: token-policy
  ref:
    group: praxis.io
    kind: Policy
    name: file-demo
    # Set namespace if the Policy is outside the Proxy's namespace.
```

Each consuming Proxy must declare `backend-auth` independently. The Policy
cannot add projections, select another account or override audience or lifetime.
A token-only Policy can be in another namespace: token references always resolve
against the consuming Proxy. A cross-namespace Policy declaring any Secret or
ConfigMap files remains blocked, including unused declarations.

### Missing declarations and account changes

A missing token declaration sets the consuming Proxy's `ResolvedRefs=False` and
identifies the affected chain, filter, local alias and Policy where applicable.
An otherwise valid configuration still publishes with the expected token path,
but no corresponding projection is created. The consumer may fail to start or
serve requests. Add the declaration to the Proxy to recover. This is separate
from a missing/unreadable ServiceAccount, missing Secret/ConfigMap source or key,
or a render error, which blocks publication. An omission on one Proxy does not
make the shared Policy globally invalid.

The Proxy is rechecked automatically when its selected ServiceAccount is
created, changed, deleted or recreated. Account label/annotation edits do not
themselves trigger a rollout. Named projections are additional mounts;
Kubernetes' default token mount still follows the ServiceAccount's automatic
mounting setting.

### Withdrawal limits

> **Removing a declaration does not revoke credentials.** Old Pods can retain
> access while a rollout is in progress or stalled. Kubernetes' default token
> mount and the ServiceAccount's permissions remain independent.

Removing a declaration while leaving aliases is accepted and retains their
expected paths. If the rest of the configuration can publish, the Deployment
template drops the named projection and starts a normal rollout. If another
configuration error blocks publication, the previous Deployment can retain the
projection. Do not rely on declaration removal to stop access.

## Reference: upstream client certificates

Use the native
[`load_balancer` filter](https://github.com/praxis-proxy/praxis/blob/main/docs/filters/http/traffic_management/load_balancer.md)
with a client certificate and private key accepted by your upstream. This
reference assumes an existing router and upstream configuration. Replace the
demo's terminal `static_response` filter when building that pipeline. Create
the Secret from your local PEM files:

```bash
kubectl -n file-demo create secret tls upstream-client \
  --cert=./client.crt --key=./client.key
```

Add this entry under the chain's `spec.filterChains[].filters`:

```yaml
- name: backend
  inlineFilter:
    type: load_balancer
    files:
      - name: client-cert
        secretRef:
          name: upstream-client
          key: tls.crt
      - name: client-key
        secretRef:
          name: upstream-client
          key: tls.key
    config:
      clusters:
        - name: backend
          endpoints: ["api.example.com:443"]
          tls:
            sni: api.example.com
            verify: true
            client_cert:
              cert_path: "praxis://files/client-cert"
              key_path: "praxis://files/client-key"
```

Replace `api.example.com` with your upstream hostname and keep a preceding
router that selects cluster `backend`. `client-cert` and `client-key` are
reference names; `upstream-client` and its keys identify the source. Both files
share one read-only Secret projection, and their contents remain unchanged.

## Check the configuration

After applying your Proxy manifest, inspect its conditions:

```bash
kubectl -n file-demo get proxies.praxis.io file-demo -o yaml
```

For the current `metadata.generation`, expect `Accepted=True`,
`ResolvedRefs=True`, `Programmed=True` with reason `ConfigPublished`, and
`Ready=True` with reason `DeploymentReady`. Check each condition's
`observedGeneration` and read the message of any false condition before testing
traffic. A missing token declaration can leave `Programmed=True` alongside
`ResolvedRefs=False`; correct the declaration before proceeding.

For token references, also inspect the Deployment:

```bash
kubectl -n file-demo get deployment file-demo -o yaml
kubectl -n file-demo rollout status deployment/file-demo --timeout=120s
```

Check that `spec.template.spec.serviceAccountName` is `praxis-caller`, that the
projected token has the requested audience and lifetime, and that the container
has a read-only mount at `/var/run/praxis/service-account-tokens/backend-auth`.
Successful conditions and rollout confirm configuration and workload updates.
Test authentication with your receiver separately, including use of the
updated token after rotation.

## Reference rules

| Declaration or URI | Result |
| --- | --- |
| `configMapRef` with `name` and `key` | Mount that ConfigMap entry as a file. |
| `secretRef` with `name` and `key` | Mount that Secret entry as a file; use this for credentials and private keys. |
| Either source with `key` omitted | Mount the whole source; `praxis://files/<name>` resolves to its directory. |
| `serviceAccountTokenRef` with `name` | Resolve to a named token file from the consuming Proxy's inventory. No `key`, namespace or token-parameter overrides. |
| `praxis://files` | Resolve to the consuming chain's Secret/ConfigMap file root. Token-only files lists cannot use this URI; mixed lists retain the source root. |

Keep Secret/ConfigMap sources in the declaring Proxy's or Policy's namespace.
A Policy declaring either source kind must also be in the Proxy's namespace;
token-only Policies can cross namespaces. Set exactly one of `secretRef`,
`configMapRef` or `serviceAccountTokenRef` per reference, with unique DNS-label
alias names such as `api-keys` (up to 63 characters). Projection declaration
names are also unique DNS labels. Group related source files in shared Secrets
or ConfigMaps to reduce mounts.

URIs must occupy an entire string value. Appending `/key` or embedding a URI
inside a larger string is not supported; select the key in the declaration.
Source file contents are never scanned or rewritten. Policy documents without
reference values are published byte-for-byte after validation.

## Updates and troubleshooting

- Source data updates reach mounts asynchronously. Content-only updates do not
  roll Pods; the consuming filter must reread or reload the file. Attribute
  files are loaded at startup, so rebuild the consuming filter to apply changes.
- Changes to mounted sources, selected keys or generated Policy document paths
  trigger a rollout. Policy document edits that preserve those paths and mounts
  update in place.
- Missing sources or required keys report `ResolvedRefs=False`. Correct the
  dependency; source creation, key updates, deletion and recreation trigger
  rechecks for affected inline and Policy consumers. Unresolved references
  also retry every 30 seconds. Source metadata edits recheck dependencies
  without changing the Pod template. Missing token declarations
  also report `ResolvedRefs=False`, but allow otherwise valid publication as
  described under [Missing declarations and account changes](#missing-declarations-and-account-changes).
- Generated Policy documents have a combined limit of 1 MiB per Proxy, including
  separate copies for consuming chains. The native configuration has its own
  1 MiB limit. Oversize reports `Programmed=False` with reason
  `ConfigMapSizeLimitExceeded`; the previous publication is retained.

See the [file dependency design](../design/core-file-dependencies.md) for mount
layout and rollout details.

## Clean up the demo

When you have finished with the demo, remove its namespace and resources:

```bash
kubectl delete namespace file-demo
```
