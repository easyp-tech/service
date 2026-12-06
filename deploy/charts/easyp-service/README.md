# easyp-service

Helm chart for EasyP Service — a gRPC code generation service for Protobuf schemas.

The service is licensed under the Elastic License 2.0; see `LICENSE` at the
repository root. Running without a licence key is free and puts the service in
community mode.

## Requirements

- Kubernetes 1.25+
- A PostgreSQL database the pod can reach. The chart does not deploy one, and
  the service applies its own migrations at startup (serialised across replicas
  by a Postgres advisory lock, so concurrent starts are safe).
- Optional: Traefik for ingress, cert-manager for certificates,
  Prometheus Operator for `ServiceMonitor` and `PrometheusRule`,
  stakater/Reloader for certificate rotation.

## Install

The chart refuses to install without a database DSN. Bring a secret:

```bash
kubectl create secret generic easyp-env \
  --from-literal=DB_POSTGRES_DSN='postgres://user:pass@host:5432/easyp?sslmode=require'

helm install easyp ./charts/easyp-service \
  --set secrets.existingSecret=easyp-env \
  --set tls.enabled=false
```

Released versions are published to the OCI registry alongside the image, so a
checkout is not required:

```bash
helm install easyp oci://ghcr.io/easyp-tech/charts/easyp-service \
  --version 1.3.3 \
  --set secrets.existingSecret=easyp-env \
  --set tls.enabled=false
```

That gets you a running service with no transport security and no writes
enabled — enough to confirm it works, not enough to expose.

## Secrets

The pod loads credentials with `envFrom`, so **the keys of the secret are the
environment variable names**:

| Key | Required | Notes |
|-----|----------|-------|
| `DB_POSTGRES_DSN` | yes | |
| `REGISTRY_S3_ACCESS_KEY_ID` | when S3 is configured | must be set together with the secret key |
| `REGISTRY_S3_SECRET_ACCESS_KEY` | when S3 is configured | |
| `LICENSE_KEY` | no | absent ⇒ community mode |
| `AUTH_WRITE_TOKENS` | no | absent ⇒ all writes rejected |

`AUTH_WRITE_TOKENS` holds sha256 digests, never tokens:
`ci=<64 hex>,release=<64 hex>`. Mint one with `easyp-svc auth new-token --name ci`;
the digest is safe to store, the token is not.

`secrets.create=true` renders a secret from `secrets.data`, but those values end
up in Helm release history and in `helm get values`. It exists for throwaway
clusters; bring your own secret anywhere else.

## Licence

The token is a secret and arrives through the secret above. The keys it is
verified against are not, and live in values:

```yaml
config:
  license:
    publicKeys:
      "2026-08": "<64 hex characters>"
```

They render into the `license.public_keys` section of the config file the
service reads — not into an environment variable. The chart ships easyp.tech's
own published key as the default, so an installation with a `LICENSE_KEY` needs
no further configuration.

More than one entry is allowed, which is how a signing key gets rotated without
every deployment having to change key on the same day: issue under the new key
id while the old one is still accepted, then drop the old entry.

These keys are the trust anchor — whoever sets them decides which authority may
issue licences for this installation. Replacing the default means you issue your
own licences; clearing it (`--set config.license.publicKeys=null`) means no token
is honoured at all.

Without a key, `LICENSE_KEY` is ignored and the service runs in community mode.
A key that is not 64 hex characters fails `helm install` rather than producing a
pod that starts and quietly serves community.

## Transport security

`tls.enabled` makes the gRPC listener serve TLS. Supplying a CA for client
certificates turns it into mutual TLS, and that is what keeps the listener
private: the ingress controller is then the only party holding a certificate
that gets in.

Traefik expresses the mutual-TLS backend leg through a `ServersTransport`
referenced by annotations on the Service. Other controllers need their own
mechanism — nginx, for example, uses `nginx.ingress.kubernetes.io/proxy-ssl-secret`
— and the chart does not template those.

**Rotation requires a pod restart.** The service reads its key pair once, at
startup. `reloader.enabled` adds the stakater/Reloader annotation so a changed
secret triggers a rollout; without that controller installed, renewal means
`kubectl rollout restart`.

## Memory

Peak memory is not a guess — it follows from two settings you can change:

```
maxConcurrentGenerations × maxOutputSize × 2  ≤  resources.limits.memory
        16              ×    64 MiB     × 2  =  2 GiB   ≤  4 GiB
```

A plugin's output is read into memory in one piece, and the same bytes exist a
second time once marshalled into the gRPC response — hence the factor of two.
Everything else the pod does comes out of the remaining headroom.

The chart refuses the install when that product exceeds the limit. It is worth
refusing because the failure is otherwise unreadable: the pod is OOMKilled,
which looks like a crash and not like overload. Nothing is logged,
`easyp_pool_generations_rejected_total` does not move, and the saturation alerts
stay quiet. That combination shipped once, at 16 × 64 MiB against a 1Gi limit,
where the buffers alone accounted for the whole limit.

Raising `config.registry.maxOutputSize` or
`config.workerPool.maxConcurrentGenerations` therefore means raising the memory
limit with it. Leaving `resources.limits.memory` unset skips the check entirely,
for clusters that set limits by namespace policy.

CPU is sized alongside: four cores for sixteen concurrent plugin processes. With
fewer, each process runs proportionally slower and generations start reaching
`generationTimeoutSeconds` — which surfaces as `DeadlineExceeded` and reads as a
broken plugin, rather than as the `ResourceExhausted` the limiter returns when it
is genuinely the load.

## Storage

Plugin archives are downloaded on demand and unpacked into
`config.registry.pluginsDir`. Once the unpacked total passes
`config.registry.cacheMaxBytes` (20 GiB by default) the least recently used
plugins are removed. Only local files go: the archive in object storage stays,
so an evicted plugin is one download away rather than lost.

Whatever the cache is written to must exceed `cacheMaxBytes`, and the chart
refuses the install otherwise: eviction begins at the limit, so storage sized
exactly to it is already full by the time the cache first needs room. A full
volume fails generation with an I/O error that names nothing useful. The
defaults leave 5 GiB of headroom.

That check applies to both storage paths — `persistence.size` with a volume,
`persistence.ephemeralSizeLimit` without one. It once applied only to the first,
which meant disabling persistence quietly removed the ceiling while
`cacheMaxBytes` stayed where it was.

Running without persistence needs one more number raised. An emptyDir counts
against the pod's `resources.limits.ephemeral-storage`, so that limit and
`ephemeralSizeLimit` sit over the same bytes and the lower one decides; the
shipped figures assume a volume, where only logs and the writable layer are
charged. The chart refuses the combination rather than letting the kubelet evict
the pod well short of the limit the operator set.

A plugin used within the last few minutes is never evicted, even if that means
overshooting the limit: removing a binary out from under a running process would
fail the request in a way that looks like a corrupt artifact. Watch
`easyp_plugin_cache_bytes` against the limit, and
`easyp_plugin_cache_evictions_total` for churn.

Plugin claims belong to the StatefulSet, not to the Helm release, so `helm
uninstall` does not delete them; filling a cache again costs more than the disk
it sits on. With `persistence.retentionPolicy.whenDeleted=Delete`, Kubernetes
removes them together with the StatefulSet.

## Replicas and scaling

The service runs as a StatefulSet, used only because `volumeClaimTemplates`
is the built-in way to give each pod a ReadWriteOnce volume that outlives the
pod. Nothing else about a StatefulSet matters here: plugin metadata and the
audit log are in Postgres, plugin archives are in object storage, the pods are
interchangeable, and no client talks to a specific pod. Where each pod keeps
its plugin cache:

- `persistence.enabled=true` (the default): a claim of its own,
  `plugins-<release>-easyp-service-<ordinal>`, so the cache is still warm after
  a restart.
- `persistence.enabled=false`: an emptyDir, so the cache starts cold whenever
  the pod is replaced.

Pods never share a volume, and the chart does not offer ReadWriteMany. The lock
that serialises unpacking a plugin lives inside one process, so two pods that
miss the same plugin at the same moment on a shared volume can corrupt it, and
each of them would enforce `cacheMaxBytes` against files the other is also
counting. `persistence.accessMode` therefore takes `ReadWriteOnce` or
`ReadWriteOncePod` and nothing else. In return, scaling out needs only ordinary
block storage: no NFS and no RWX storage class.

Running more than one pod requires object storage. A new pod's volume is empty
and the plugins reach it from S3; without S3 the plugin files exist only on the
volume of the first pod. The chart refuses to render more than one replica, or
an autoscaler whose `maxReplicas` is above one, unless
`config.registry.s3.bucket` is set:

~~~shell
helm upgrade --install easyp oci://ghcr.io/easyp-tech/charts/easyp-service \
  --set secrets.existingSecret=easyp-env \
  --set config.registry.s3.endpoint=https://minio.example.internal \
  --set config.registry.s3.bucket=plugin-archives \
  --set replicaCount=3
~~~

Disk use is pods × `persistence.size`, and a new pod downloads the plugins it
is asked for. `persistence.retentionPolicy.whenScaled` decides what happens to
a pod's claim when the StatefulSet shrinks: `Retain`, the default, keeps the
warm cache for the next scale-up; `Delete` keeps an autoscaler from leaving
unused disks behind. Kubernetes honours the policy from 1.27 onwards; older
clusters ignore it and keep the claims.

### Rolling updates

The StatefulSet controller deletes a pod before it creates the replacement, so
the old pod has released its ReadWriteOnce claim by the time the new one mounts
it. With one replica that is a short outage; with more, the remaining pods keep
serving. Pods are started and replaced in parallel
(`podManagementPolicy: Parallel`): the only shared state is the database, and
migrations already take an advisory lock there.

The chart used to deploy a Deployment instead, and on ReadWriteOnce storage
that needed `strategy: Recreate`. A rolling Deployment starts the new pod
first, and when the scheduler places it on a different node it hangs on a
Multi-Attach error indefinitely.

### Scaling on load with an HPA

`autoscaling.enabled=true` adds a HorizontalPodAutoscaler that scales on CPU
by default, because every generation runs the plugin as a process inside this
container. The cluster needs metrics-server; without it the HPA shows
`<unknown>` targets and the replica count never changes. While autoscaling is
on, the StatefulSet is rendered without `replicas`, so `helm upgrade` does not
override the number the HPA has chosen and `replicaCount` has no effect.

Limits in the service apply per pod: the worker pool, the cap on concurrent
generations and the per-client rate limit. Adding pods adds capacity, and it
also raises what one client can consume: requests spread over N pods may use
up to N times `rateLimit`. The Community limit on registered plugins is
different, because it counts rows in the database, so it holds for the whole
deployment.

<a id="upgrading-from-a-release-that-rendered-a-deployment"></a>

### Moving from the Deployment-based chart

Before the StatefulSet, the chart deployed a Deployment with a single claim,
either its own `<release>-easyp-service-plugins` or the one named in
`persistence.existingClaim`. Neither is used now. Each pod gets a claim from
the StatefulSet's template, `plugins-<release>-easyp-service-<ordinal>`, and a
release that still sets `persistence.existingClaim` fails to render, so the
upgrade stops before any pod starts on an empty volume. The chart's own old
claim is annotated `helm.sh/resource-policy: keep`; Helm leaves it in place,
nothing mounts it any more, and the notes printed after `helm upgrade` point it
out.

What the old claim is worth depends on object storage. With S3 configured it
holds nothing that cannot be fetched again: upgrade, let the new claims fill on
demand, and delete the old claim once the pods are serving. Without S3 it holds
the only copy of every plugin. In that case, before upgrading, bind its
PersistentVolume to a claim with the name the StatefulSet will look for, so
that replica 0 starts on the existing data instead of a new empty claim:

~~~shell
NS=default                               # namespace of the release
OLD_CLAIM=easyp-easyp-service-plugins     # or the claim existingClaim pointed at
NEW_CLAIM=plugins-easyp-easyp-service-0   # what the StatefulSet expects for pod 0

PV=$(kubectl -n "$NS" get pvc "$OLD_CLAIM" -o jsonpath='{.spec.volumeName}')
CLASS=$(kubectl get pv "$PV" -o jsonpath='{.spec.storageClassName}')
CAPACITY=$(kubectl get pv "$PV" -o jsonpath='{.spec.capacity.storage}')

# Make the volume survive the loss of its claim, stop the pod using it, and
# delete the old claim.
kubectl patch pv "$PV" --type=merge -p '{"spec":{"persistentVolumeReclaimPolicy":"Retain"}}'
kubectl -n "$NS" scale deployment easyp-easyp-service --replicas=0
kubectl -n "$NS" delete pvc "$OLD_CLAIM"

# The volume is now Released; clear its claimRef so a new claim can bind it.
kubectl patch pv "$PV" --type=merge -p '{"spec":{"claimRef":null}}'
kubectl -n "$NS" create -f - <<JSON
{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
 "metadata": {"name": "$NEW_CLAIM"},
 "spec": {"accessModes": ["ReadWriteOnce"], "storageClassName": "$CLASS",
          "volumeName": "$PV", "resources": {"requests": {"storage": "$CAPACITY"}}}}
JSON

# Upgrade with the volume's actual size, so the chart's cacheMaxBytes check is
# made against the disk that is really there.
helm upgrade easyp oci://ghcr.io/easyp-tech/charts/easyp-service --version <chart version> \
  --reuse-values --set persistence.existingClaim=null --set persistence.size="$CAPACITY"
~~~

If the upgrade already happened and pod 0 came up on a new, empty claim, the
same steps apply with two changes: scale `statefulset/easyp-easyp-service` to
zero instead of the Deployment, and delete the empty
`plugins-easyp-easyp-service-0` together with the old claim before creating
the replacement. Scale back to one replica at the end.

`--reuse-values` is fine for this upgrade, with one caveat. It does not merge
the new chart's defaults; it uses the previous release's values in their place,
so keys introduced since then, such as `autoscaling` and
`persistence.retentionPolicy`, are missing rather than defaulted. The templates
treat a missing `autoscaling` as off and a missing retention policy as Retain,
so the release comes back as it was. The caveat is enabling autoscaling in the
same upgrade: `--set autoscaling.enabled=true` supplies that one key without
`minReplicas` or `maxReplicas`, and the chart refuses it and names the missing
keys. For that, use `--reset-then-reuse-values` (Helm 3.14 or later), which
starts from the new defaults and applies the old release's values on top.

Anything that referred to `deploy/<release>-easyp-service`, such as `kubectl
rollout` and `kubectl logs` invocations, dashboards, or alerts built on
`kube_deployment_*` metrics, has to refer to the StatefulSet instead
(`statefulset/<release>-easyp-service`, `kube_statefulset_*`).

### Growing the plugin volumes

Kubernetes does not allow changes to a StatefulSet's claim templates, so
`helm upgrade` with a larger `persistence.size` is rejected. If the storage
class supports volume expansion, grow the claims directly and then let Helm
recreate the StatefulSet object around the running pods:

~~~shell
NS=default
SIZE=50Gi

# Expand every pod's claim.
kubectl -n "$NS" get pvc -l app.kubernetes.io/instance=easyp -o name \
  | xargs -I{} kubectl -n "$NS" patch {} --type=merge \
      -p "{\"spec\":{\"resources\":{\"requests\":{\"storage\":\"$SIZE\"}}}}"

# Remove only the StatefulSet object; --cascade=orphan leaves pods and claims.
kubectl -n "$NS" delete sts easyp-easyp-service --cascade=orphan

# Helm creates it again from the new template and it adopts the running pods.
helm upgrade easyp oci://ghcr.io/easyp-tech/charts/easyp-service --reuse-values \
  --set persistence.size="$SIZE"
~~~

If the extra space is meant for the cache, raise `config.registry.cacheMaxBytes`
in the same upgrade.

## Behind an ingress: `config.server.trustedProxies`

`ingress.enabled: true` requires it, and the chart refuses the install without
it.

Every request then reaches the pod from the ingress controller's address. The
rate limiter and the per-caller concurrency limiter key on who is calling, so
with nothing configured they see one caller: 10 requests per second and two
concurrent requests shared by every client at once, and no protection against
any individual one. The audit log records the ingress as the actor for the same
reason. Nothing about that fails visibly — hence the refusal rather than a note.

Set it to the pod CIDR of the node pool your ingress controller runs in:

```yaml
config:
  server:
    trustedProxies:
      - 10.42.0.0/16
```

`X-Forwarded-For` and `X-Real-IP` are then believed for connections from that
range and ignored from anywhere else, so a client cannot pick its own identity
to escape a limit. Keep the range tight: whatever is listed here can claim to be
any caller.

## Network policy

On by default. This pod's job is executing third-party binaries, so where it may
connect is stated rather than inherited.

Outbound is limited to DNS plus `networkPolicy.egressPorts` — 5432, 443 and 4317,
covering PostgreSQL, object storage and OTLP. **If your database, object storage
or collector listens elsewhere, add the port**, or the pod goes quiet in a way
that reads as a hang rather than a refusal. That is the first thing to check
after a fresh install stalls.

Inbound, gRPC is restricted to `networkPolicy.ingressNamespaceSelector` when set,
and open cluster-wide when it is not. Set it once you know which namespace your
ingress controller runs in — the mutual-TLS leg is what actually protects the
listener, but two locks are better than one.

## MCP

Off by default. `mcp.enabled: true` makes the container listen on `ports.mcp`
(8083), publishes it on the Service, and enables it in the rendered config —
all three together, so the port is never half-open. The endpoint is read-only
HTTP for AI tooling (plugin catalog, `easyp.yaml` schema) and exposes nothing
the anonymous gRPC reads do not, but it bypasses the gRPC interceptor chain:
no TLS, no rate limit, no audit. Enable it inside a trusted network or behind
an ingress that terminates TLS in front of it.

## Alerting

`prometheusRule.enabled` ships eleven alerts. It defaults to off only because it
needs the Prometheus Operator CRDs and would otherwise fail the install where
they are absent — turn it on wherever you actually run this.

The licence ones matter most, because a lapsed licence breaks nothing loudly:
the tier drops to community, audit stops being written, and the plugin limit
starts refusing registrations, all silently. `EasypLicenceExpiringSoon` fires
two weeks out (`prometheusRule.licenceExpiryWarningDays`) and
`EasypLicenceInGrace` once the token is running on borrowed time. Installations
with no licence at all are excluded rather than alerted on forever.

The rest cover capacity (`EasypGenerationsRejected`,
`EasypGenerationQueueSaturated`, `EasypPluginCacheAtLimit`), the audit pipeline
(`EasypAuditEventsLost`, `EasypAuditMaintenanceStale`) and failures
(`EasypGenerationErrorRate`, `EasypPanics`, `EasypAuthFailures`). Thresholds are
values, not template edits.

## Shutdown timing

Three values have to line up, and the chart refuses to install if they do not:

```
generationTimeoutSeconds  <  forceShutdownAfterSeconds  <  terminationGracePeriodSeconds
        120                          150                            180
```

A generation the service accepted must be able to finish; the process must then
be able to exit on its own; and Kubernetes must wait for both rather than
reaching for SIGKILL first. Raise `generationTimeoutSeconds` and the other two
have to follow.

## Configuration reference

Non-secret settings come from `config.*` in `values.yaml`, which the chart
renders into a ConfigMap mounted at `/etc/easyp/config.yml` — the same config
file `docker compose` and a local run use. Secrets do *not* go there: they
arrive as environment variables from the secret, and the environment beats the
file on every startup path.

Since chart 0.2.0. Before that the settings were forty environment variables
written out by hand in `deployment.yaml`, a second partial copy of the config
structure that had drifted: `db.driver`, `license.cache_ttl` and `license.file`
could not be set through the chart at all, and `worker_pool.max_retries`
disagreed with the compose configs for months without anyone choosing it.

To see what an install resolves to, defaults and origins included:

```sh
helm template my-release . --set … \
  | awk '/^  config\.yml: \|$/{f=1;next} f&&/^(---|[^ ])/{exit} f{sub(/^    /,"");print}' \
  > /tmp/config.yml
DB_POSTGRES_DSN=… easyp-svc config print --cfg /tmp/config.yml --origin
```

Two things are easy to get wrong when setting them by hand:

- Ports default to **23410–23413** in the service, not 8080–8083. The chart
  always sets them explicitly.
- The OTLP endpoint key is `telemetry.otlp_endpoint`, and its variable is
  `TELEMETRY_OTLP_ENDPOINT`. The standard `OTEL_EXPORTER_OTLP_ENDPOINT` is
  read as an alias, but the canonical name wins when both are set.

Anything the chart does not model can still be set through `extraEnv`, which
overrides the file.

## Values

See `values.yaml`; every key is commented. The install-time checks in
`_helpers.tpl` reject combinations that would otherwise fail confusingly at
runtime — missing DSN, plaintext router against a TLS listener, an access mode
that would let pods share one plugin cache, several pods with no object storage
to fill their caches, grace period shorter than the generation timeout, an ingress
with no trusted proxies, peak generation buffers larger than the memory limit.
