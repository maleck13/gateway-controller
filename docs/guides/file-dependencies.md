# File dependencies for filters and Policies

Declare files from Kubernetes Secrets or ConfigMaps and refer to them with
`praxis://files/<name>`. The controller resolves the paths and mounts the files
read-only; you do not edit the generated Deployment.

These examples extend an existing `Proxy` in namespace `default`, with a filter
chain named `inference`. Keep its image, listeners and remaining filters. Use a
runtime that supports the native filter configuration shown below.

## Inline filter: upstream client certificate

Use the native
[`load_balancer` filter](https://github.com/praxis-proxy/praxis/blob/main/docs/filters/http/traffic_management/load_balancer.md)
with a client certificate and private key accepted by your upstream. Create the
Secret from your local PEM files:

```bash
kubectl -n default create secret tls upstream-client \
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

## Referenced Policy: attribute file

The Policy example uses the policy engine's
[`global.attribute_files` support](https://github.com/praxis-proxy/policy/blob/main/docs/content/apl/attributes.md)
to load static data for policy rules. Save this as `policy-files.yaml`:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: policy-attributes
  namespace: default
data:
  attributes.yaml: |
    data:
      org:
        default_region: eu
---
apiVersion: praxis.io/v1alpha1
kind: Policy
metadata:
  name: gateway-policy
  namespace: default
spec:
  files:
    - name: attributes
      configMapRef:
        name: policy-attributes
        key: attributes.yaml
  document: |
    engine_settings:
      dispatch: policy
    global:
      attribute_files:
        - "praxis://files/attributes"
```

```bash
kubectl apply -f policy-files.yaml
```

Add the Policy reference under the Proxy chain's `filters`:

```yaml
- name: gateway-policy
  ref:
    group: praxis.io
    kind: Policy
    name: gateway-policy
```

Add your authentication and authorization rules to `spec.document` as needed;
this example only loads the attribute file. Declare dependencies on the Policy
itself, not on the referencing filter entry. The controller publishes the
document, sets the native policy filter's `config_path`, and resolves its file
references for each consuming chain. The stored Policy retains its URIs.

## Reference rules

| Declaration or URI | Result |
| --- | --- |
| `configMapRef` with `name` and `key` | Mount that ConfigMap entry as a file. |
| `secretRef` with `name` and `key` | Mount that Secret entry as a file; use this for credentials and private keys. |
| Either source with `key` omitted | Mount the whole source; `praxis://files/<name>` resolves to its directory. |
| `praxis://files` | Resolve to the consuming chain's file root; declare the required sources in `files`. |

Keep each source in the declaring Proxy's or Policy's namespace. A Policy that
declares files must also be in the Proxy's namespace; cross-namespace Policy
files are not supported yet. Set exactly one source per reference, with unique
DNS-label reference names such as `api-keys`. Group related files in shared
Secrets or ConfigMaps to reduce mounts.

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
  dependency and allow reconciliation to retry.
- Generated Policy documents have a combined limit of 1 MiB per Proxy, including
  separate copies for consuming chains. The native configuration has its own
  1 MiB limit. Oversize reports `Programmed=False` with reason
  `ConfigMapSizeLimitExceeded`; the previous publication is retained.

Inspect the Proxy's conditions:

```bash
kubectl -n default get proxies.praxis.io my-proxy -o yaml
```

See the [file dependency design](../design/core-file-dependencies.md) for mount
layout and rollout details.
