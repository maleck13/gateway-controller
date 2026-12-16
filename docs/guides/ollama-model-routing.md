# Route requests to Ollama models

Run two CPU-only Ollama backends behind a controller-managed Praxis Proxy.
You will create API keys for a default user and a finance user, send Chat
Completions requests and check that only the finance user can access Qwen.

| Model | Ollama Deployment and Service | Who can use it |
| --- | --- | --- |
| `llama3.2:1b` | `ollama` | Both users |
| `qwen2.5:0.5b` | `ollama-qwen` | Finance user only |

The client chooses a model; Praxis routes the request to its backend.
This example uses two pods to make routing visible, although one Ollama pod
can serve multiple models. No GPU or storage provisioner is needed.

## Before you start

This walkthrough uses a local kind cluster and sibling checkouts of
[gateway-controller](https://github.com/praxis-proxy/gateway-controller) and
[Praxis AI](https://github.com/praxis-proxy/ai):

```text
your-workspace/
  gateway-controller/
  ai/
```

You need Docker, `kubectl`, OpenSSL, `shasum` and `curl` with
`--fail-with-body` support, plus internet access for builds and model downloads.
For controller build prerequisites, see [Getting started](../getting-started.md#prerequisites).

Together, the Ollama pods request 2 CPUs and 4 GiB memory, in addition to the
controller and Praxis. Each pod has a 2 CPU / 4 GiB limit. These are example
budgets, not measured minimums; CPU inference can be slow.

From `gateway-controller/`, create the cluster and install the controller:

```bash
make kind-up CONTAINER_ENGINE=docker KIND_EXPERIMENTAL_PROVIDER=docker
kubectl config use-context kind-gateway-controller-dev
```

Skip cluster creation if you already have this kind cluster and controller.
Check your context and the Proxy CRD:

```bash
kubectl config current-context
kubectl get crd proxies.praxis.io
kubectl -n gateway-controller-system get deployment
```

The supporting manifests are in
[`examples/ollama-model-routing/`](../../examples/ollama-model-routing/).
They assume the DNS domain is `cluster.local`.

## 1. Build the Praxis AI image

From `gateway-controller/`, build the sibling AI runtime and load it into kind:

```bash
cd ../ai
make container CONTAINER_ENGINE=docker IMAGE=praxis-ai VERSION=ollama-demo
KIND_EXPERIMENTAL_PROVIDER=docker ../gateway-controller/bin/kind load docker-image \
  praxis-ai:ollama-demo --name gateway-controller-dev
```

Use the repository's kind binary as shown; older versions can fail to load
images into newer kind nodes. The AI image includes the routing filters,
API-key plugin and `praxis` binary alias required by the controller.
A core-only Praxis image cannot run this example.

For another cluster, build for its node architecture, publish the image to a
registry its nodes can access and update `spec.image` in `proxy.yaml`.

## 2. Start Ollama and download the models

Enter the resources directory from `ai/`. Run all remaining commands from here:

```bash
cd ../gateway-controller/examples/ollama-model-routing
kubectl apply -f namespace.yaml
kubectl apply -f ollama.yaml
kubectl -n ollama-demo rollout status deployment/ollama --timeout=180s
kubectl -n ollama-demo rollout status deployment/ollama-qwen --timeout=180s
kubectl -n ollama-demo exec deployment/ollama -- ollama pull llama3.2:1b
kubectl -n ollama-demo exec deployment/ollama-qwen -- ollama pull qwen2.5:0.5b
```

Wait for both downloads to finish. Readiness checks only the server's TCP
port, not whether a model is available. Model storage is `emptyDir`:
repeat the affected pod's pull after pod replacement. Ollama uses the floating
`latest` image tag.

## 3. Create the API keys and policy

Keep this shell open for the requests in step 5. These commands generate two
random keys and store their SHA-256 verifiers and groups in a Kubernetes Secret:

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

The raw keys stay in shell variables. Generate them again if lost; repeating
these commands replaces both users' verifiers once the update propagates.
`secret.yaml.example` contains placeholders only; do not apply it.

The policy reads each user's group from the Secret, so callers cannot choose
their group through request headers or the body. This rule in `policy.yaml`
restricts Qwen to finance:

```yaml
- cel:
    expr: "has(claim.group) && claim.group == 'finance'"
```

Keep the Secret, Policy and Proxy in `ollama-demo`.

## 4. Create the proxy

```bash
kubectl apply -f proxy.yaml
kubectl -n ollama-demo wait --for=condition=Ready proxy/ollama-proxy --timeout=240s
kubectl -n ollama-demo get policy,proxy,deploy,svc
```

The controller creates the Praxis Deployment, Service and configuration.
Edit `proxy.yaml` rather than those generated resources.

`Ready=True` confirms workload readiness; the next step checks inference.

## 5. Send requests

In a **separate terminal**, start a port-forward and leave it running:

```bash
kubectl -n ollama-demo port-forward service/ollama-proxy 18080:8080
```

Return to the shell holding your API keys. Request Llama as the default user,
then Qwen as the finance user:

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

Both should return text in `choices[0].message.content`; the `model` field
should identify the requested model. CPU inference can take time to start.
The finance key can also request Llama.

### Check model access

Request Qwen with the default key; expect **HTTP 403**:

```bash
curl -i --max-time 30 \
  http://127.0.0.1:18080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H "X-API-Key: $ollama_default_api_key" \
  -d '{"model":"qwen2.5:0.5b","messages":[{"role":"user","content":"Hello"}]}'
```

Repeat that last request without the `X-API-Key` header, or with
`X-API-Key: deliberately-invalid`, to check that both return **HTTP 401**.

### Try streaming (optional)

Use the finance key with `stream: true` and `--no-buffer`:

```bash
curl --fail-with-body --no-buffer --max-time 360 \
  http://127.0.0.1:18080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H "X-API-Key: $ollama_finance_api_key" \
  -d '{"model":"qwen2.5:0.5b","messages":[{"role":"user","content":"Count from one to five."}],"stream":true}'
```

The policy protects access through Praxis. The Ollama Services themselves
remain unauthenticated inside the cluster; use network isolation with an
enforcing CNI if other cluster workloads must not bypass the proxy.
Services use ClusterIP and the port-forward binds locally by default.

## Troubleshooting

| Symptom | What to check |
| --- | --- |
| Ollama pod pending | Run `kubectl -n ollama-demo describe pod` for scheduling or image-pull events. |
| Praxis `ImagePullBackOff` | Load the AI image into the correct kind cluster with the exact tag in `proxy.yaml`. |
| Unknown filter at startup | Check that `spec.image` selects the AI runtime. |
| Unexpected HTTP 401 | Use the shell that generated the keys. Allow time for Secret projection and the policy's refresh. |
| HTTP 403 for Qwen | Use the finance key; its Secret record must contain `group: finance`. |
| Unresolved Secret reference | Check that `model-api-keys` has a `keys.yaml` entry in `ollama-demo`. |
| Missing model | Repeat the download for the affected backend. |
| Ollama `OOMKilled` | Raise that deployment's memory limit if the cluster has capacity. |
| Proxy not ready | Run `kubectl -n ollama-demo describe proxy ollama-proxy` and `kubectl -n ollama-demo logs deployment/ollama-proxy`. |

To see which backend received a request:

```bash
kubectl -n ollama-demo logs deployment/ollama --tail=20
kubectl -n ollama-demo logs deployment/ollama-qwen --tail=20
```

## Configuration details (optional)

<details>
<summary>Routing, Secret refresh and cluster settings</summary>

For `POST /v1/chat/completions`, the filter chain:

1. Authenticates the API key, checks model access and strips `X-API-Key`.
2. Extracts the body's model into `X-Model`, replacing any client-supplied value.
3. Selects the configured model candidate and forwards to its Ollama cluster.

The model and request path remain unchanged upstream. Routing uses the requested
model, not prompt analysis. With multiple candidates for one model, static
routing chooses the first eligible candidate in order; it does not probe health
or retry another candidate after failure. Other paths return 404; other methods
on the chat path return 405. Model discovery is not exposed.

Other models pass the policy's wildcard route but still need a routing candidate.
An unlisted model returns 404, even with a forged `X-Model` header. To check:

```bash
curl -i --max-time 30 \
  http://127.0.0.1:18080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H "X-API-Key: $ollama_default_api_key" \
  -H 'X-Model: llama3.2:1b' \
  -d '{"model":"unpublished-model","messages":[{"role":"user","content":"Hello"}]}'
```

The policy mounts the Secret's `keys.yaml` read-only through `spec.files` and
`praxis://files/api-key-records`; verifier records are not copied into generated
policy documents. The resolver maps `user` to the subject ID and exposes `group`
as `claim.group`. A missing group also denies Qwen access.

The key directory refreshes on requests every five seconds and fails closed if
reload failures leave it stale for over 30 seconds. Secret projection adds
propagation delay, so 30 seconds is not a revocation deadline.

Each cluster's `trusted_private_endpoints` entry permits only its configured
Ollama hostname to resolve to a private address. Endpoint trailing dots avoid
DNS search-list expansion. Change the endpoint and trust entries together
if your cluster uses a DNS domain other than `cluster.local`.
`read_timeout_ms: 300000` allows five minutes per upstream read, including
waiting for the first response while a CPU loads its model.

The controller uses `IfNotPresent`, allowing the locally loaded,
non-`latest` Praxis image tag.

</details>

## Clean up

Stop the port-forward, then remove the example namespace:

```bash
kubectl delete namespace ollama-demo
```

Delete the locally generated `keys.yaml` and `secret.yaml`, then clear the
variables in the original shell:

```bash
unset ollama_default_api_key ollama_finance_api_key
unset ollama_default_key_hash ollama_finance_key_hash
```

## Further reading

- [Intelligent routing](https://github.com/praxis-proxy/ai/blob/main/docs/filters/routing/intelligent_route.md)
- [Model parsing](https://github.com/praxis-proxy/ai/blob/main/docs/filters/routing/model_to_header.md)
- [Controller file dependencies](file-dependencies.md)
- [API-key policy pattern](../../local/templates/charts/api-key-auth/README.md)
- [Ollama Chat Completions](https://docs.ollama.com/api/openai-compatibility#local-server-usage)

The original example passed local schema and native runtime validation.
Dummy-upstream checks covered authentication, group restrictions, header
spoofing, key stripping and streaming. Kubernetes Secret projection and live
Ollama inference with this policy have not been tested.
