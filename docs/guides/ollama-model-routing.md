# Model routing through a controller-managed Praxis AI proxy

Send Chat Completions requests to two CPU-only Ollama backends through a
`praxis.io/v1alpha1` Proxy managed by gateway-controller. A Secret-backed
API-key policy authenticates two users; CEL restricts the Qwen model to finance.

| Requested model | Ollama Deployment and Service | Praxis cluster |
| --- | --- | --- |
| `llama3.2:1b` | `ollama` | `ollama-llama` |
| `qwen2.5:0.5b` | `ollama-qwen` | `ollama-qwen` |

One Ollama pod can serve several downloaded models. This example uses two pods
so each model request selects a different backend.

## How routing works

For `POST /v1/chat/completions`, the proxy runs:

1. `policy` authenticates `X-API-Key`, reads the user's group from the Secret's
   record, applies CEL authorization for the requested model and strips the key
   before forwarding.
2. `model_to_header` extracts the JSON body's model into `X-Model`, replacing
   any client-supplied value.
3. `intelligent_route` matches that model to a static candidate and selects
   its cluster. An unlisted model returns HTTP 404.
4. `load_balancer` selects the endpoint in that cluster and forwards the request.

The client chooses the model. The router chooses a backend serving that model;
it does not choose a model by analysing the prompt. With multiple candidates for
one model, static routing chooses the first eligible candidate in configured
order. It does not probe health or retry another candidate after upstream failure.
Both the model and `/v1/chat/completions` remain unchanged upstream.

Authenticated requests receive 404 on other paths and 405 for other methods
on the chat path.
This example does not expose model discovery.

## Prerequisites

The supporting manifests are in
[`examples/ollama-model-routing/`](../../examples/ollama-model-routing/).

- Local sibling checkouts of [gateway-controller](https://github.com/praxis-proxy/gateway-controller)
  and [Praxis AI](https://github.com/praxis-proxy/ai). The commands below depend
  on their directory names and relative paths.
- A Kubernetes cluster with gateway-controller and `proxies.praxis.io` installed.
- `kubectl` using the intended context, `curl` with `--fail-with-body` support,
  plus Docker and kind for the local build.
- OpenSSL and `shasum` to generate an API key and its SHA-256 verifier.
- Capacity for two Ollama pods requesting 1 CPU and 2 GiB memory each, plus
  controller and Praxis capacity. Each Ollama pod has a 2 CPU / 4 GiB limit.
  These are example budgets, not measured minimums; CPU inference can be slow.
- Internet access for images, model downloads and the Praxis AI image build.
- The manifests assume the Kubernetes DNS domain is `cluster.local`.

Clone both repositories into the same parent directory, or use existing
checkouts with this layout. These commands require Git:

```bash
git clone https://github.com/praxis-proxy/gateway-controller.git
git clone https://github.com/praxis-proxy/ai.git
```

```text
your-workspace/
  gateway-controller/
  ai/
```

From that parent directory, enter the controller checkout:

```bash
cd gateway-controller
```

For a new local kind cluster, run:

```bash
make kind-up CONTAINER_ENGINE=docker KIND_EXPERIMENTAL_PROVIDER=docker
kubectl config use-context kind-gateway-controller-dev
```

Skip those commands if the controller is already installed. Check the context:

```bash
kubectl config current-context
kubectl get crd proxies.praxis.io
kubectl -n gateway-controller-system get deployment
```

This uses `Proxy` because the `AIGateway` facade currently renders
Chat Completions as a static 501 response.

## 1. Build and load the Praxis AI runtime

`model_to_header` and `intelligent_route` are registered by Praxis AI.
A core-only Praxis runtime cannot run this chain.

From `gateway-controller/`, switch to the sibling `ai/` checkout. Build the
image named in `proxy.yaml` and load it into the kind cluster:

```bash
cd ../ai
make container CONTAINER_ENGINE=docker IMAGE=praxis-ai VERSION=ollama-demo
KIND_EXPERIMENTAL_PROVIDER=docker ../gateway-controller/bin/kind load docker-image \
  praxis-ai:ollama-demo --name gateway-controller-dev
```

Use the repository's kind binary (v0.33.0), rather than an older kind on PATH.
Older kind versions can fail to detect the newer node's containerd snapshotter.
The standard build includes the routing filters and the Policy Engine's
API-key plugin. The image supplies the `praxis`
binary alias the controller invokes. The controller uses `IfNotPresent`,
so it can use this locally loaded, non-`latest` tag. Build for the cluster
node architecture. For a different cluster, publish the AI image to a registry
its nodes can access and change `spec.image` in `proxy.yaml`.

## 2. Start Ollama and download both models

From the `ai/` checkout used in step 1, enter the example resources directory.
Run the remaining commands from there:

```bash
cd ../gateway-controller/examples/ollama-model-routing
kubectl apply -f namespace.yaml
kubectl apply -f ollama.yaml
kubectl -n ollama-demo rollout status deployment/ollama --timeout=180s
kubectl -n ollama-demo rollout status deployment/ollama-qwen --timeout=180s
kubectl -n ollama-demo exec deployment/ollama -- ollama pull llama3.2:1b
kubectl -n ollama-demo exec deployment/ollama-qwen -- ollama pull qwen2.5:0.5b
kubectl -n ollama-demo exec deployment/ollama -- ollama list
kubectl -n ollama-demo exec deployment/ollama-qwen -- ollama list
```

Both pulls must finish before testing inference. Pod readiness checks only
that the server accepts TCP connections. Model storage is `emptyDir`:
repeat the affected pod's pull after pod replacement. No storage provisioner
or GPU is required. Ollama uses the floating `latest` image tag.

## 3. Create the API-key Secret and Policy

Run these commands in a shell you will also use for the authenticated curl
requests. They generate separate random API keys for two users, keep the keys
in shell variables and store their SHA-256 verifiers and groups in the Secret:

```bash
umask 077
ollama_default_api_key=$(openssl rand -hex 32)
ollama_finance_api_key=$(openssl rand -hex 32)
ollama_default_key_hash=$(printf '%s' "$ollama_default_api_key" | shasum -a 256 | cut -d ' ' -f 1)
ollama_finance_key_hash=$(printf '%s' "$ollama_finance_api_key" | shasum -a 256 | cut -d ' ' -f 1)
cat > keys.yaml <<EOF
keys:
  - hash: "sha256:$ollama_default_key_hash"
    user: default-user
    group: default
  - hash: "sha256:$ollama_finance_key_hash"
    user: finance-user
    group: finance
EOF

kubectl -n ollama-demo create secret generic model-api-keys \
  --from-file=keys.yaml=keys.yaml --dry-run=client -o yaml > secret.yaml
kubectl apply -f secret.yaml
kubectl apply -f policy.yaml
```

`secret.yaml.example` shows the Secret's shape; generate `secret.yaml` with
the commands above instead of applying the placeholders. The raw keys are held
only in this shell session. Repeating these commands replaces both users'
verifiers and invalidates their previous keys once the update propagates.
If a key is lost, generate a replacement and
update its verifier in the Secret.

The policy's `spec.files` reference mounts the Secret's `keys.yaml` entry
read-only. The controller resolves `praxis://files/api-key-records` to that
file; it does not copy verifier records into the generated policy document.
The API-key resolver maps `user` to the subject ID and retains `group` as a
verified claim. CEL reads it as `claim.group`; a request header or body field
cannot supply that value.

| User | Group | llama3.2:1b | qwen2.5:0.5b |
| --- | --- | --- | --- |
| default-user | default | Allowed | HTTP 403 |
| finance-user | finance | Allowed | Allowed |

The finance-only model's CEL rule is:

```yaml
- cel:
    expr: "has(claim.group) && claim.group == 'finance'"
```

Missing or incorrect keys return HTTP 401. A valid key without a finance group
receives HTTP 403 for Qwen, including records with no group. Other models match
the policy's wildcard route and continue to `intelligent_route`, whose
published-model list remains the routing allowlist.

The directory refreshes on requests every five seconds and fails closed if
reload failures leave it stale for over 30 seconds. Secret projection adds
propagation delay; that 30-second setting is not a revocation deadline.
Keep the Secret, Policy and Proxy in `ollama-demo`.

## 4. Create the proxy

```bash
kubectl apply -f proxy.yaml
kubectl -n ollama-demo wait --for=condition=Ready proxy/ollama-proxy --timeout=240s
kubectl -n ollama-demo get policy,proxy,deploy,svc
```

The controller creates the Praxis Deployment, Service and configuration.
Edit `proxy.yaml` rather than those generated resources.

Each cluster's `trusted_private_endpoints` entry permits only its configured
Ollama hostname to resolve to a private address. Endpoint trailing dots avoid
DNS search-list expansion. Change the endpoint and trust entries together
if your cluster uses a DNS domain other than `cluster.local`.
`read_timeout_ms: 300000` allows five minutes per upstream read, including
waiting for the first response while a CPU loads its model.

`Ready=True` reports workload readiness. Test inference separately.

## 5. Test authentication, group authorization and streaming

Keep this running in a separate terminal:

```bash
kubectl -n ollama-demo port-forward service/ollama-proxy 18080:8080
```

In the shell that holds `ollama_default_api_key` and `ollama_finance_api_key`,
first check that missing and incorrect credentials both return HTTP 401:

```bash
curl -i --max-time 30 \
  http://127.0.0.1:18080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"llama3.2:1b","messages":[{"role":"user","content":"Hello"}]}'

curl -i --max-time 30 \
  http://127.0.0.1:18080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'X-API-Key: deliberately-invalid' \
  -d '{"model":"qwen2.5:0.5b","messages":[{"role":"user","content":"Hello"}]}'
```

Then use the default user's key for Llama and the finance user's key for Qwen:

```bash
curl --fail-with-body --max-time 360 \
  http://127.0.0.1:18080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H "X-API-Key: $ollama_default_api_key" \
  -d '{"model":"llama3.2:1b","messages":[{"role":"user","content":"Say hello in one sentence."}],"stream":false}'

curl --fail-with-body --max-time 360 \
  http://127.0.0.1:18080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H "X-API-Key: $ollama_finance_api_key" \
  -d '{"model":"qwen2.5:0.5b","messages":[{"role":"user","content":"Say hello in one sentence."}],"stream":false}'
```

Both requests should succeed with generated text in `choices[0].message.content`.
The finance key can also request Llama. To verify the group restriction,
request Qwen with the default key; expect HTTP 403:

```bash
curl -i --max-time 30 \
  http://127.0.0.1:18080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H "X-API-Key: $ollama_default_api_key" \
  -d '{"model":"qwen2.5:0.5b","messages":[{"role":"user","content":"Hello"}]}'
```

For allowed requests, the response's `model` field should identify the requested
model. Ollama logs can help confirm which pod
received each request:

```bash
kubectl -n ollama-demo logs deployment/ollama --tail=20
kubectl -n ollama-demo logs deployment/ollama-qwen --tail=20
```

Test a streaming response:

```bash
curl --fail-with-body --no-buffer --max-time 360 \
  http://127.0.0.1:18080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H "X-API-Key: $ollama_finance_api_key" \
  -d '{"model":"qwen2.5:0.5b","messages":[{"role":"user","content":"Count from one to five."}],"stream":true}'
```

An unlisted model should return 404 even if the caller supplies an allowed
`X-Model` header:

```bash
curl -i --max-time 30 \
  http://127.0.0.1:18080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H "X-API-Key: $ollama_default_api_key" \
  -H 'X-Model: llama3.2:1b' \
  -d '{"model":"unpublished-model","messages":[{"role":"user","content":"Hello"}]}'
```

The policy protects access through Praxis. The Ollama Services themselves
remain unauthenticated inside the cluster; use network isolation with an
enforcing CNI if other cluster workloads must not bypass the proxy.
Services use ClusterIP and the port-forward binds locally by default.

## Troubleshooting and cleanup

- Pending Ollama pod: use `kubectl -n ollama-demo describe pod` to inspect
  scheduling and image-pull events.
- Praxis `ImagePullBackOff`: verify the AI image was loaded into this kind
  cluster, with exactly the tag in `proxy.yaml`.
- Unknown filter at Praxis startup: verify `spec.image` selects the AI runtime.
- Unexpected 401: use the shell that generated the keys and allow time for
  Secret projection and the policy's directory refresh.
- HTTP 403 for Qwen: use the finance key and check that its Secret record has
  `group: finance`. Request headers cannot change the authenticated group.
- Unresolved Secret reference: create `model-api-keys` with a `keys.yaml` entry
  in `ollama-demo` before applying the Proxy.
- Missing model: repeat the pull for the selected backend.
- Ollama `OOMKilled`: inspect pod status and raise that deployment's memory
  limit if the cluster has capacity.
- Proxy not ready: run `kubectl -n ollama-demo describe proxy ollama-proxy`
  and `kubectl -n ollama-demo logs deployment/ollama-proxy`.

Stop the port-forward and delete only the example namespace to clean up:

```bash
kubectl delete namespace ollama-demo
```

Delete the locally generated `keys.yaml` and `secret.yaml` when finished, then
clear the key variables in the original shell:

```bash
unset ollama_default_api_key ollama_finance_api_key
unset ollama_default_key_hash ollama_finance_key_hash
```

## Sources and verification

The original example was checked against the local controller API and renderer,
Praxis AI's filter
registration and Containerfile, and its static intelligent-routing example:

- [Intelligent routing](https://github.com/praxis-proxy/ai/blob/main/docs/filters/routing/intelligent_route.md)
- [Model parsing](https://github.com/praxis-proxy/ai/blob/main/docs/filters/routing/model_to_header.md)
- [Controller file dependencies](file-dependencies.md)
- [CEL policy configuration](https://github.com/praxis-proxy/policy/blob/main/docs/content/apl/pdp.md)
- [Model policy routes](https://github.com/praxis-proxy/policy/blob/main/docs/content/guides/llm-routes.md)
- [API-key policy pattern](../../local/templates/charts/api-key-auth/README.md)
- [Controller setup](../getting-started.md)
- [Ollama CPU containers](https://docs.ollama.com/docker)
- [Ollama Chat Completions](https://docs.ollama.com/api/openai-compatibility#local-server-usage)
- [llama3.2:1b](https://ollama.com/library/llama3.2:1b)
- [qwen2.5:0.5b](https://ollama.com/library/qwen2.5:0.5b)

During that verification, all YAML documents parsed, and Proxy and Policy fields
and required properties matched their local v1alpha1 CRD schemas. The equivalent
native configuration passed the local Praxis AI binary's configuration validation.

Local checks with dummy upstreams verified the two-user access matrix, HTTP 401
for missing and incorrect keys, HTTP 403 for missing-group access to Qwen,
and no upstream calls for denied requests. Forged group/user attributes and
X-Model headers could not bypass authorization. Allowed requests had X-API-Key
stripped, streaming followed the same group restrictions, and an unlisted model
returned 404. These checks used public fixture credentials. Kubernetes Secret
projection and live Ollama inference with this policy have not been tested.
