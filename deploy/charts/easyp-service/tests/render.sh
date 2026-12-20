#!/usr/bin/env bash
#
# Render-time checks for the chart.
#
# These exist because a template is code that nothing else compiles. Two of the
# defects they cover shipped: a number rendered in scientific notation, which
# only showed up as a CrashLoopBackOff in a live cluster, and a values.yaml key
# with no corresponding env var, which showed up as a setting that silently did
# nothing. Both are visible in `helm template` output, if anyone looks.
#
# Usage: deploy/charts/easyp-service/tests/render.sh

set -euo pipefail

CHART="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# Resolved from the chart rather than from the caller's directory, and named so
# that moving the chart again is one edit here instead of a count of `..`.
REPO="$(cd "$CHART/../../.." && pwd)"

# Enough to get past the install-time guards, so each case below can change one
# thing without also having to satisfy the database and TLS preflight.
BASE=(
  --set secrets.create=true
  --set secrets.data.DB_POSTGRES_DSN=postgres://localhost/easyp
  --set tls.enabled=false
)

KEY_A="2e80e973708c58959e9cb575856094e9fa94bfeec29692b249df502750e1fb3a"
KEY_B="3f91fa84819d69a6afadc686967105fa0ba5caffd3a7a3ca35ae613861f20c4b"

failures=0

pass() { printf '  ok    %s\n' "$1"; }
fail() { printf '  FAIL  %s\n' "$1"; failures=$((failures + 1)); }

render() {
  helm template test "$CHART" "${BASE[@]}" "$@"
}

# renders_with <description> -- <helm args...>: the template must render, and
# its output is left in $out for the caller to inspect.
expect_render() {
  local what="$1"; shift

  if ! out="$(render "$@" 2>&1)"; then
    fail "$what: helm template failed"$'\n'"$out"
    return 1
  fi

  return 0
}

# config_yml prints the service configuration out of a rendered ConfigMap.
#
# The chart used to configure the service through forty environment variables
# written out by hand in deployment.yaml; it now renders the same config file
# every other deployment uses, so the checks below look inside that file.
config_yml() {
  awk '/^  config\.yml: \|$/ {found = 1; next}
       found && /^(---|[^ ])/ {exit}
       found {sub(/^    /, ""); print}' <<<"$1"
}

expect_failure() {
  local what="$1" wanted="$2"; shift 2

  if out="$(render "$@" 2>&1)"; then
    fail "$what: expected helm template to fail, but it rendered"
    return
  fi

  if ! grep -qF "$wanted" <<<"$out"; then
    fail "$what: failed, but the message does not mention '$wanted'"$'\n'"$out"
    return
  fi

  pass "$what"
}

echo "== chart lint =="

# Passed the base values on purpose: linting the raw defaults only proves the
# install-time guards fire, which they are supposed to do.
if out="$(helm lint "$CHART" "${BASE[@]}" 2>&1)"; then
  pass "helm lint"
else
  fail "helm lint"$'\n'"$out"
fi

echo
echo "== licence public keys =="

# The setting must reach the container. Declaring it in values.yaml and
# rendering nothing is how it shipped the first time.
if expect_render "two keys reach the config file" \
  --set "config.license.publicKeys.2026-08=$KEY_A" \
  --set "config.license.publicKeys.2026-09=$KEY_B"; then

  cfg="$(config_yml "$out")"

  if grep -qF "\"2026-08\": \"$KEY_A\"" <<<"$cfg" && grep -qF "\"2026-09\": \"$KEY_B\"" <<<"$cfg"; then
    pass "two keys reach the config file"
  else
    fail "two keys reach the config file: both key ids expected under license.public_keys"$'\n'"$cfg"
  fi
fi

# Clearing the map must actually clear it — that is how an installation opts out
# of trusting easyp.tech and verifies against its own key only.
if expect_render "clearing the keys removes the section" \
  --set "config.license.publicKeys=null"; then

  if grep -q "public_keys" <<<"$(config_yml "$out")"; then
    fail "clearing the keys removes the section: license.public_keys rendered anyway"
  else
    pass "clearing the keys removes the section"
  fi
fi

# The defaults carry easyp.tech's own published key, so a customer holding a
# licence token needs nothing else. It must survive rendering: dropping it turns
# every Enterprise licence into a silent community downgrade.
#
# Kept in step with keys/ in the licence registry by hand. If this fails after a
# key rotation, that is the check doing its job — update both.
EXPECTED_DEFAULT_KEYS=(
  "2026-08:81322461987167d5cfd529e9cb8b96f4797f12fce6be4399a0866e250c9b6bb5"
  "2026-12:2335a181c00604ddf81160f2eeea1e193d101b1a5b6f4a42eee02e37b6fd1795"
)

if expect_render "the defaults ship the published public keys"; then
  cfg="$(config_yml "$out")"
  missing=""
  for entry in "${EXPECTED_DEFAULT_KEYS[@]}"; do
    kid="${entry%%:*}"
    key="${entry#*:}"
    grep -qF "\"$kid\": \"$key\"" <<<"$cfg" || missing="$missing $kid"
  done
  if [ -z "$missing" ]; then
    pass "the defaults ship the published public keys"
  else
    fail "the defaults ship the published public keys: missing under license.public_keys:$missing"
  fi
fi

# A private half is 128 hex characters. One reaching values.yaml would be
# published to every customer, and git history does not forget.
if expect_render "no private key reaches the rendered output"; then
  if grep -qE '\b[0-9a-fA-F]{128}\b' <<<"$out"; then
    fail "no private key reaches the rendered output: found a 128-hex-character string"
  else
    pass "no private key reaches the rendered output"
  fi
fi

# The MCP endpoint is opt-in. Off (the default), nothing may publish the port:
# not the container, not the Service, not the config file — a port that is
# closed in one place and open in another is worse than either.
if expect_render "mcp off by default: no listener, no service port, no config section"; then
  policy="$(awk '/^kind: NetworkPolicy/,/^---/' <<<"$out")"
  if grep -qE '^\s+- name: mcp$' <<<"$out"; then
    fail "mcp off by default: the rendered output still names an mcp port"
  elif grep -qE '^\s+- port: mcp$' <<<"$policy"; then
    fail "mcp off by default: NetworkPolicy still allows port mcp"
  elif grep -qE '^mcp:$' <<<"$(config_yml "$out")"; then
    fail "mcp off by default: config.yml still carries an mcp section"
  else
    pass "mcp off by default: no listener, no service port, no config section"
  fi
fi

if expect_render "mcp.enabled publishes the port, NetworkPolicy rule and the config" \
  --set mcp.enabled=true; then
  policy="$(awk '/^kind: NetworkPolicy/,/^---/' <<<"$out")"
  if ! grep -qE '^\s+- name: mcp$' <<<"$out"; then
    fail "mcp.enabled publishes the port, NetworkPolicy rule and the config: no mcp port in the rendered output"
  elif ! grep -qE '^\s+- port: mcp$' <<<"$policy"; then
    fail "mcp.enabled publishes the port, NetworkPolicy rule and the config: NetworkPolicy does not allow port mcp"
  elif ! grep -qE '^  enabled: true$' <<<"$(config_yml "$out")"; then
    fail "mcp.enabled publishes the port, NetworkPolicy rule and the config: config.yml does not enable mcp"
  else
    pass "mcp.enabled publishes the port, NetworkPolicy rule and the config"
  fi
fi

if expect_render "grpc Service sets appProtocol h2c only when tls is disabled"; then
  svc="$(awk '/^kind: Service$/,/^---/' <<<"$out")"
  if grep -qE '^\s+appProtocol: h2c$' <<<"$svc"; then
    pass "grpc Service sets appProtocol h2c when tls is disabled"
  else
    fail "grpc Service sets appProtocol h2c when tls is disabled: missing appProtocol: h2c"
  fi
fi

if expect_render "grpc Service omits appProtocol h2c when tls is enabled" \
  --set tls.enabled=true \
  --set tls.serverSecret=easyp-tls; then
  svc="$(awk '/^kind: Service$/,/^---/' <<<"$out")"
  if grep -qE '^\s+appProtocol: h2c$' <<<"$svc"; then
    fail "grpc Service omits appProtocol h2c when tls is enabled: appProtocol: h2c still rendered"
  else
    pass "grpc Service omits appProtocol h2c when tls is enabled"
  fi
fi

expect_failure "a key that is not 64 hex characters is rejected" "64 hex characters" \
  --set "config.license.publicKeys.2026-08=deadbeef"

expect_failure "a non-hex key is rejected" "64 hex characters" \
  --set "config.license.publicKeys.2026-08=zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"

# A separator inside a key id would decode into a different map than the one
# written down, because the encoding is "<kid>:<hex>,<kid>:<hex>".
expect_failure "a key id containing a colon is rejected" "must not contain" \
  --set-string "config.license.publicKeys.bad=$KEY_A" \
  --set-json "config.license.publicKeys={\"a:b\":\"$KEY_A\"}"

echo
echo "== numbers survive rendering =="

# Helm parses YAML numbers as float64, so a large integer passed through `quote`
# comes out as 6.7108864e+07 and the service refuses to start. Templates must
# force these back to integers.
if expect_render "large byte counts render as integers" \
  --set config.registry.cacheMaxBytes=21474836480 \
  --set config.registry.maxOutputSize=67108864; then

  if grep -qE 'e\+[0-9]' <<<"$out"; then
    fail "large byte counts render as integers: found scientific notation"$'\n'"$(grep -E 'e\+[0-9]' <<<"$out")"
  else
    pass "large byte counts render as integers"
  fi
fi

expect_failure "a volume smaller than the cache limit is rejected" "must exceed config.registry.cacheMaxBytes" \
  --set persistence.size=10Gi

expect_failure "an unreadable volume size is rejected" "cannot read" \
  --set persistence.size=25TB

echo
echo "== the cache ceiling holds on both storage paths =="

# This guard once sat behind persistence.enabled, so turning persistence off
# removed the ceiling while cacheMaxBytes stayed where it was — and the
# ephemeral path is the one where an overrun fills the node's disk and the
# kubelet may evict a neighbouring pod instead of this one.
expect_failure "an emptyDir smaller than the cache limit is rejected" "must exceed config.registry.cacheMaxBytes" \
  --set persistence.enabled=false \
  --set persistence.ephemeralSizeLimit=10Gi \
  --set resources.limits.ephemeral-storage=30Gi

# An emptyDir counts against the pod's ephemeral-storage limit, so the two
# ceilings sit over the same bytes and the lower one decides. Contradictory,
# the pod is evicted well short of the number the operator set.
expect_failure "an ephemeral-storage limit below the emptyDir limit is rejected" "would evict the pod at the resource limit" \
  --set persistence.enabled=false

if expect_render "the emptyDir carries a size limit" \
     --set persistence.enabled=false \
     --set resources.limits.ephemeral-storage=30Gi; then
  if grep -qE 'sizeLimit: 25Gi' <<<"$out"; then
    pass "the emptyDir carries a size limit"
  else
    fail "the emptyDir carries a size limit: emptyDir rendered without sizeLimit"$'\n'"$(grep -A2 emptyDir <<<"$out")"
  fi
fi

# The scheduler places pods on what it was told to reserve; storage it does not
# know about is storage it will happily overcommit.
if expect_render "ephemeral storage is declared" ; then
  if grep -qE 'ephemeral-storage:' <<<"$out"; then
    pass "ephemeral storage is declared"
  else
    fail "ephemeral storage is declared: no ephemeral-storage in resources"
  fi
fi

echo
echo "== trusted proxies =="

# Behind an ingress every request arrives from the controller's address. Without
# this set, one rate-limit bucket serves every caller and the audit log names the
# ingress rather than the client — neither of which fails visibly, which is why
# the chart refuses the combination instead of warning about it.
expect_failure "an ingress without trusted proxies is rejected" "trustedProxies" \
  --set ingress.enabled=true --set ingress.host=easyp.example.com \
  --set tls.enabled=false

if expect_render "trusted proxies reach the container" \
     --set 'config.server.trustedProxies[0]=10.42.0.0/16' \
     --set 'config.server.trustedProxies[1]=10.43.0.0/16'; then
  cfg="$(config_yml "$out")"
  # -e, because the pattern starts with a dash and would otherwise be read as an
  # option by some greps.
  if grep -qF -e '- "10.42.0.0/16"' <<<"$cfg" && grep -qF -e '- "10.43.0.0/16"' <<<"$cfg"; then
    pass "trusted proxies reach the container"
  else
    fail "trusted proxies reach the container: server.trusted_proxies not rendered as expected"$'\n'"$cfg"
  fi
fi

# The default is empty, and that has to stay a real absence rather than an empty
# list: an empty CIDR list means "the peer is the client", which is correct for
# a listener reached directly.
if expect_render "no trusted proxies renders no key"; then
  if grep -q "trusted_proxies" <<<"$(config_yml "$out")"; then
    fail "no trusted proxies renders no key: the key appeared anyway"
  else
    pass "no trusted proxies renders no key"
  fi
fi

echo
echo "== message size limits =="

# 67108864 through `quote` alone renders as 6.7108864e+07 and the service
# refuses to start. That defect has shipped once already, on a different value.
if expect_render "message size limits render as integers"; then
  cfg="$(config_yml "$out")"
  bad="$(grep -E '^\s*max_(recv|send)_msg_size: [0-9.]+e\+[0-9]+' <<<"$cfg" || true)"
  if [[ -n "$bad" ]]; then
    fail "message size limits render as integers: scientific notation"$'\n'"$bad"
  elif grep -qE '^\s*max_send_msg_size: 67108864$' <<<"$cfg"; then
    pass "message size limits render as integers"
  else
    fail "message size limits render as integers: 67108864 not found"$'\n'"$cfg"
  fi
fi

# The service rejects a send limit below the plugin output cap, so a chart that
# renders that combination would produce a pod that never starts.
if expect_render "send limit covers the plugin output cap"; then
  cfg="$(config_yml "$out")"
  send="$(grep -E '^\s*max_send_msg_size:' <<<"$cfg" | grep -oE '[0-9]+' | tail -1)"
  outmax="$(grep -E '^\s*max_output_size:' <<<"$cfg" | grep -oE '[0-9]+' | tail -1)"
  if [[ -n "$send" && -n "$outmax" && "$send" -ge "$outmax" ]]; then
    pass "send limit covers the plugin output cap"
  else
    fail "send limit covers the plugin output cap: send=$send output=$outmax"
  fi
fi

echo
echo "== the rendered configuration =="

# The chart renders a config file now, so the service itself can be asked
# whether it is one it would start on. This is the check the forty
# hand-maintained environment variables could not have: the names had to be
# right, and nothing but a deploy would say whether they were.
#
# Skipped rather than failed without a Go toolchain, so the chart stays testable
# on a machine that only has helm.
if ! command -v go >/dev/null 2>&1; then
  printf '  skip  the service accepts the rendered config (no go toolchain)\n'
elif expect_render "the service accepts the rendered config"; then
  rendered="$(mktemp)"
  config_yml "$out" >"$rendered"

  # The DSN is deliberately absent from the ConfigMap — it is a credential and
  # arrives from the secret — so it is supplied here the way the pod gets it.
  if verdict="$(cd "$REPO" && DB_POSTGRES_DSN='postgres://u:p@h:5432/easyp?sslmode=require' \
       go run ./cmd/easyp-svc config validate --cfg "$rendered" 2>&1)"; then
    pass "the service accepts the rendered config"
  else
    fail "the service accepts the rendered config"$'\n'"$verdict"
  fi

  # Which of the chart's numbers actually differ from the ones compiled into the
  # binary. Anything beyond the list below is drift between values.yaml and
  # internal/config — which is exactly how worker_pool.max_retries came to say 2
  # here and 3 in the compose configs, unnoticed, for months.
  #
  # Expected, and each for a reason:
  #   server.port.*        the chart uses 8080-8083, the binary defaults to 23410+
  #   db.postgres          from the secret, above
  #   license.public_keys  easyp.tech's published verification key
  # `|| true`, because the good outcome here is grep matching nothing, and under
  # `set -e` an empty match in a command substitution ends the script — silently,
  # as a clean exit partway through the suite.
  changed="$(cd "$REPO" && DB_POSTGRES_DSN='postgres://u:p@h:5432/easyp?sslmode=require' \
       go run ./cmd/easyp-svc config print --cfg "$rendered" --changed 2>/dev/null \
       | grep -E '^[a-z_]+:|^    [a-z_]+:|^  [a-z_]+:' \
       | grep -vE '^(server|db|license):$|^  port:$|^    (grpc|metric|health|mcp):|^  postgres:|^  public_keys:' || true)"

  if [[ -z "$changed" ]]; then
    pass "values.yaml has not drifted from the binary's defaults"
  else
    fail "values.yaml has not drifted from the binary's defaults: unexpected overrides"$'\n'"$changed"$'\n'"Either the chart or internal/config changed without the other; reconcile them, or extend the expected list above with the reason."
  fi

  rm -f "$rendered"
fi

echo
echo "== memory budget =="

# Plugin output is buffered whole, so peak memory tracks
# maxConcurrentGenerations × maxOutputSize (twice over, once marshalled). The
# defaults shipped as 16 × 64 MiB against a 1Gi limit — the buffers alone were
# the entire limit. An OOMKill presents as a crash, not as overload, so the
# arithmetic is only visible here.
if expect_render "the default resources cover peak buffers"; then
  pass "the default resources cover peak buffers"
fi

expect_failure "concurrency beyond the memory limit is rejected" "exceeds resources.limits.memory" \
  --set config.workerPool.maxConcurrentGenerations=64

expect_failure "a raised output cap beyond the memory limit is rejected" "exceeds resources.limits.memory" \
  --set config.registry.maxOutputSize=268435456

# Limits are optional. A namespace that sets them by policy must still be able
# to install, so the guard has nothing to check and stays out of the way.
if expect_render "no memory limit skips the check" \
     --set 'resources.limits=null' \
     --set config.workerPool.maxConcurrentGenerations=64; then
  pass "no memory limit skips the check"
fi

echo
echo "== network policy =="

# On by default because this pod executes third-party binaries. The check is that
# the defaults produce a policy at all, and that the ports the service genuinely
# needs are in it — a NetworkPolicy missing 5432 is a pod that cannot reach its
# database, which presents as a hang rather than an error.
# cert-manager is the path a real cluster takes to TLS, and it was rendered by
# nothing here: the whole template could have been broken and every check
# still passed. The secret the Certificate writes has to be the one the
# deployment mounts, or the pod waits on a volume nobody fills.
if expect_render "cert-manager issues the certificates the pod mounts" \
  --set certManager.enabled=true \
  --set certManager.issuerRef.name=test-issuer \
  --set tls.enabled=true; then
  if ! grep -q "kind: Certificate" <<<"$out"; then
    fail "cert-manager issues the certificates the pod mounts: no Certificate rendered"
  else
    secrets="$(grep -E "^  secretName: " <<<"$out" | awk '{print $2}' | sort -u)"
    mounted="$(grep -E "^ +secretName: " <<<"$out" | awk '{print $2}' | sort -u)"
    unfilled=""

    for name in $mounted; do
      grep -qx "$name" <<<"$secrets" || unfilled="$unfilled $name"
    done

    if [[ -n "$unfilled" ]]; then
      fail "cert-manager issues the certificates the pod mounts: nothing issues$unfilled"
    else
      pass "cert-manager issues the certificates the pod mounts"
    fi
  fi
fi

echo

if expect_render "the defaults ship a network policy"; then
  if grep -q "kind: NetworkPolicy" <<<"$out"; then
    missing=""
    for port in 5432 443 4317 53; do
      grep -qE "port: $port$" <<<"$out" || missing="$missing $port"
    done

    if [[ -n "$missing" ]]; then
      fail "the defaults ship a network policy: egress is missing port(s)$missing"
    else
      pass "the defaults ship a network policy"
    fi
  else
    fail "the defaults ship a network policy: none rendered"
  fi
fi

# The object storage port is taken from the endpoint. A RustFS or MinIO on :9000
# used to be dropped by the policy unless someone also listed the port by hand,
# and every upload check and download then hung until it timed out.
s3_args=(
  --set config.registry.s3.bucket=easyp-plugins
  --set secrets.data.REGISTRY_S3_ACCESS_KEY_ID=a
  --set secrets.data.REGISTRY_S3_SECRET_ACCESS_KEY=b
)

for case in "http://rustfs.easyp.svc:9000=9000" "http://minio=80" "https://storage.example.com=443"; do
  endpoint="${case%=*}" want="${case##*=}"

  if expect_render "the network policy lets the pod reach $endpoint" \
    "${s3_args[@]}" --set "config.registry.s3.endpoint=$endpoint"; then
    policy="$(awk '/^kind: NetworkPolicy/,/^---/' <<<"$out")"
    count="$(grep -cE "^ +- port: $want$" <<<"$policy")"

    if [[ "$count" == 1 ]]; then
      pass "the network policy lets the pod reach $endpoint"
    else
      fail "the network policy lets the pod reach $endpoint: port $want listed $count times"
    fi
  fi
done

echo
echo "== install paths a customer actually takes =="

# Every check above runs with BASE, and BASE carries --set tls.enabled=false.
# That is convenient — it gets past the TLS preflight so a case can vary one
# thing — and it is also why this suite was blind to the two defects that made
# the chart uninstallable on its documented path: nothing here had TLS on, and
# the cert-manager case above never enabled ingress. These checks deliberately
# do not use BASE.

# The DSN is the one thing every path needs; TLS is what each case decides.
DSN=(
  --set secrets.create=true
  --set secrets.data.DB_POSTGRES_DSN=postgres://localhost/easyp
)

raw() { helm template test "$CHART" "$@"; }

raw_render() {
  local what="$1"; shift
  if ! out="$(raw "$@" 2>&1)"; then
    fail "$what: helm template failed"$'\n'"$out"
    return 1
  fi
  return 0
}

raw_failure() {
  local what="$1" wanted="$2"; shift 2
  if out="$(raw "$@" 2>&1)"; then
    fail "$what: expected helm template to fail, but it rendered"
    return
  fi
  if ! grep -qF "$wanted" <<<"$out"; then
    fail "$what: failed, but the message does not mention '$wanted'"$'\n'"$out"
    return
  fi
  pass "$what"
}

# values.yaml claimed for a long time that a DSN was the only mandatory input.
# It is not: tls.enabled defaults to true, so TLS material is a third decision.
# The check is that the refusal names it — an installer who supplies a DSN and
# nothing else has to be told which of the three ways out to take.
raw_failure "an install with only a DSN is refused, and the message names TLS" \
  "tls.enabled requires either tls.serverSecret or certManager.enabled" \
  "${DSN[@]}"

# The full production shape: cert-manager issues both certificates, the ingress
# terminates outside, and the router reaches the pod over mutual TLS. This is
# the path the chart's own values.yaml documents, and until v0.14.0 it did not
# render at all — an unconditional guard demanded a Secret the chart was about
# to create itself, and it fired before the check that knew better.
if raw_render "the documented production path renders (cert-manager + ingress + mTLS)" \
  "${DSN[@]}" \
  --set certManager.enabled=true \
  --set certManager.issuerRef.name=test-issuer \
  --set ingress.enabled=true \
  --set ingress.host=easyp.example.com \
  --set 'config.server.trustedProxies={10.0.0.0/8}'; then

  problems=""
  grep -q "kind: ServersTransport" <<<"$out" || problems="$problems no-ServersTransport"
  [[ "$(grep -c "kind: Certificate" <<<"$out")" == "2" ]] \
    || problems="$problems expected-two-Certificates"

  # Every secret something references has to be one a Certificate writes.
  # A ServersTransport pointing at a name nobody issues renders and applies
  # cleanly, and shows up as the router failing every request to a listener
  # that is working fine.
  issued="$(grep -E "^  secretName: " <<<"$out" | awk '{print $2}' | sort -u)"
  while read -r name; do
    [[ -z "$name" ]] && continue
    grep -qx "$name" <<<"$issued" || problems="$problems unissued:$name"
  done < <(grep -E "^    - .*-client-tls$|^    - .*-server-tls$" <<<"$out" | awk '{print $2}' | sort -u)

  if [[ -n "$problems" ]]; then
    fail "the documented production path renders (cert-manager + ingress + mTLS):$problems"
  else
    pass "the documented production path renders (cert-manager + ingress + mTLS)"
  fi
fi

# The hole the deleted guard was covering, and the reason its replacement tests
# certManager.enabled as well as clientCertificate.enabled.
# clientCertificate.enabled defaults to true, but certificates.yaml is gated on
# certManager.enabled — so this combination would otherwise pass validation and
# render a ServersTransport pointing at a Secret nobody creates.
raw_failure "an ingress with no client certificate on either side is refused" \
  "the gRPC listener demands a client certificate" \
  "${DSN[@]}" \
  --set tls.serverSecret=byo-server-tls \
  --set ingress.enabled=true \
  --set ingress.host=easyp.example.com \
  --set 'config.server.trustedProxies={10.0.0.0/8}'

# The other supported shape: the operator brings the certificates.
raw_render "bring-your-own server certificate renders" \
  "${DSN[@]}" --set tls.serverSecret=byo-server-tls \
  && pass "bring-your-own server certificate renders"

echo
echo "== alerting rules =="

# A PromQL typo renders as valid YAML and then never fires. promtool is the only
# thing that reads the expressions rather than the shape around them.
promtool_check() {
  local file="$1"

  if command -v promtool >/dev/null 2>&1; then
    promtool check rules "$file"
    return
  fi

  # Having the docker command is not the same as having a daemon to talk to,
  # and the difference showed: with Docker Desktop stopped this reported
  # "promtool rejected the rules" three times over, which sends the reader to
  # look for a PromQL error that does not exist. An unreachable daemon is the
  # same situation as no docker at all — the rules went unchecked — so it says
  # so.
  if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
    docker run --rm -v "$file:/rules.yaml:ro" --entrypoint promtool \
      prom/prometheus:latest check rules /rules.yaml
    return
  fi

  return 2
}

# `promtool check rules` reads the expressions, and that is not the same as
# knowing they can fire. EasypGenerationErrorRate passed it in every CI run for
# months while being incapable of producing an alert: the numerator carried
# {plugin, error_type}, the denominator carried neither, and a vector division
# matches on the full label set — so the two sides never had a series in common.
# Valid PromQL, valid YAML, dead rule.
#
# `promtool test rules` is the one that would have caught it. It wants a test
# file and the rules file it names, so this mounts a directory rather than a
# single file.
promtool_unit_test() {
  local dir="$1"

  if command -v promtool >/dev/null 2>&1; then
    promtool test rules "$dir/test.yaml"
    return
  fi

  if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
    docker run --rm -v "$dir:/t:ro" --entrypoint promtool \
      prom/prometheus:latest test rules /t/test.yaml
    return
  fi

  return 2
}

# The X's are required: BSD mktemp accepts a template without them and GNU
# mktemp refuses, so this ran on a laptop and failed the Chart job on every CI
# run until someone read past the checks that had already passed.
rules_yaml="$(mktemp -t easyp-rules.XXXXXX)"
unit_dir="$(mktemp -d -t easyp-ruletest.XXXXXX)"
trap 'rm -f "$rules_yaml"; rm -rf "$unit_dir"' EXIT

if out="$(render --set prometheusRule.enabled=true --show-only templates/prometheusrule.yaml 2>&1)"; then
  # PrometheusRule wraps the rule groups under spec:. promtool wants them at the
  # top level, so drop everything above it and remove one level of indent.
  awk '/^spec:/{f=1;next} f{sub(/^  /,"");print}' <<<"$out" > "$rules_yaml"

  # mktemp creates the file 0600, and the promtool fallback bind-mounts it into
  # a container that runs as nobody. Docker Desktop masks ownership on the way
  # into its VM, so this only ever failed on Linux — with "permission denied" on
  # a file the runner had just written itself.
  chmod 0644 "$rules_yaml"

  if check="$(promtool_check "$rules_yaml" 2>&1)"; then
    pass "promtool accepts the rules ($(grep -c 'alert:' "$rules_yaml") alerts)"
  elif [[ $? -eq 2 ]]; then
    echo "  SKIP  promtool: no promtool, and no docker daemon to borrow one from"
  else
    fail "promtool rejected the rules"$'\n'"$check"
  fi
else
  fail "the alerting rules do not render"$'\n'"$out"
fi

# The error-rate alert has to be able to fire. Feeding it the exact label sets
# the service emits is the only way to know: the two counters are declared in
# different packages — internal/adapters/metrics/metrics.go for the errors,
# internal/core/pool.go for the jobs — so nothing but a query brings them
# together, and adding a label to either one silently kills the rule again.
#
# The expected annotations are spelled out because promtool compares the whole
# alert. That couples this test to the rule's wording, which is the intent:
# editing the summary should be a decision, not a side effect.
if [[ -s "$rules_yaml" ]]; then
  cp "$rules_yaml" "$unit_dir/rules.yaml"

  cat > "$unit_dir/test.yaml" <<'UNITTEST'
rule_files:
  - rules.yaml

evaluation_interval: 1m

tests:
  - interval: 1m
    input_series:
      - series: 'easyp_generation_errors_total{job="easyp",instance="pod-a",plugin="grpc/go:v1.5.1",error_type="permanent"}'
        values: '0+2x30'
      - series: 'easyp_pool_jobs_total{job="easyp",instance="pod-a"}'
        values: '0+10x30'
    alert_rule_test:
      # 2 errors/min over 10 jobs/min is 20%, well past the 5% default, and
      # 20m clears the rule's `for: 10m`.
      - eval_time: 20m
        alertname: EasypGenerationErrorRate
        exp_alerts:
          - exp_labels:
              severity: warning
              job: easyp
              instance: pod-a
            exp_annotations:
              runbook_url: "https://easyp.tech/docs/api-service/runbooks#easypgenerationerrorrate"
              summary: "More than 0.05 of EasyP generations are failing"
              description: "A plugin is broken, or its binary does not match the checksum recorded for it."
UNITTEST

  chmod 0644 "$unit_dir/rules.yaml" "$unit_dir/test.yaml"
  chmod 0755 "$unit_dir"

  if check="$(promtool_unit_test "$unit_dir" 2>&1)"; then
    pass "the generation error-rate alert can actually fire"
  elif [[ $? -eq 2 ]]; then
    echo "  SKIP  promtool: no promtool, and no docker daemon to borrow one from"
  else
    fail "the generation error-rate alert can actually fire"$'\n'"$check"
  fi
fi

# Zero means no licence at all, which is the community default. Without this
# guard in the expression the expiry alert fires forever on every install that
# has no licence.
if grep -q 'easyp_license_expiry_timestamp_seconds > 0' "$rules_yaml"; then
  pass "the expiry alert ignores installs with no licence"
else
  fail "the expiry alert ignores installs with no licence: guard missing from the expression"
fi

# An alert that arrives with no procedure attached is where the time goes, so
# every one carries a runbook_url. The anchors are derived from alert names and
# the headings are written by hand, which is exactly the pair that drifts apart
# without something comparing them.
# The runbooks are published rather than committed, so the headings live in the
# docs site. When that repository is checked out beside this one the anchors are
# still compared; in this repository's own CI it is not, and the check reports a
# skip rather than a pass it did not earn.
runbooks="$REPO/../docs-fumadocs/content/docs/api-service/runbooks.mdx"

# The URL the chart actually ships has to name the runbooks page. Checking
# anchors against a file this script picks proves nothing about what a
# customer's alerts link to: 0.3.1 went out pointing at .spec/RUNBOOKS.md,
# deleted days later, and all 43 checks here still passed.
base_url="$(grep -oE 'runbookBaseUrl: .*' "$CHART/values.yaml" | awk '{print $2}')"

if [[ "$base_url" != */api-service/runbooks ]]; then
  fail "runbookBaseUrl points at '$base_url', which is not the runbooks page — the alerts would link somewhere else"
else
  pass "runbookBaseUrl names the runbooks page"
fi

# has_heading <alert>: the page carries a section named after it. Service alerts
# are H2 and host alerts H3, so both levels count.
has_heading() {
  grep -qiE "^#{2,3} $1\$" "$runbooks"
}

missing=""

while read -r alert; do
  if ! grep -q "runbook_url:.*#${alert,,}\"" "$rules_yaml"; then
    missing+=" $alert(no url)"
    continue
  fi

  if [[ -f "$runbooks" ]] && ! has_heading "$alert"; then
    missing+=" $alert(no heading)"
  fi
done < <(grep -oE '^\s*- alert: \w+' "$rules_yaml" | awk '{print $3}')

if [[ ! -f "$runbooks" ]]; then
  printf '  skip  every alert links to a runbook section that exists (docs-fumadocs not checked out)\n'
fi

if [[ -z "$missing" ]]; then
  pass "every alert carries a runbook_url anchored on its own name"
else
  fail "every alert carries a runbook_url anchored on its own name:$missing"
fi

echo "== image tag =="

# The default image tag is Chart.appVersion, and it has to be a tag the release
# workflow can actually produce. It was "0.9.0" while the registry only ever
# holds "v0.9.0", so a default install pulled a tag that has never existed. Two
# things hid it: the chart is installed nowhere, and `helm template` renders a
# wrong tag as readily as a right one.
release_pattern="$(grep -oE "v\[0-9\]\+\\\\?\.\[0-9\]\+\\\\?\.\[0-9\]\+" "$REPO/.github/workflows/release.yml" | head -1)"
app_version="$(grep -E '^appVersion:' "$CHART/Chart.yaml" | sed 's/^appVersion: *//; s/"//g')"

if [[ -z "$release_pattern" ]]; then
  fail "the release tag pattern is still in release.yml (it moved, so this check is blind)"
elif [[ "$app_version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  pass "the default image tag ($app_version) is shaped like a published release"
else
  fail "the default image tag is shaped like a published release: Chart.appVersion is '$app_version', releases are tagged v0.0.0"
fi

heading() { printf '\n== %s ==\n' "$1"; }

# pick KIND [NAME]: from rendered output on stdin, print every document of that
# kind, or only the one whose metadata.name is NAME. A comment after a value
# (`kind: StatefulSet # ...`) is fine: awk sees it as extra fields.
pick() {
  awk -v want_kind="$1" -v want_name="${2:-}" '
    function emit() {
      if (kind == want_kind && (want_name == "" || name == want_name)) printf "%s", doc
      doc = ""; kind = ""; name = ""; in_meta = 0
    }
    /^---/       { emit(); next }
                 { doc = doc $0 "\n" }
    /^kind:/     { kind = $2 }
    /^metadata:/ { in_meta = 1; next }
    /^[^ #]/     { in_meta = 0 }
    in_meta && name == "" && /^  name:/ { name = $2 }
    END          { emit() }'
}

heading "the StatefulSet and its headless Service"

# A rolling update on ReadWriteOnce claims only works when the old pod is gone
# before its replacement asks for the volume. A StatefulSet works in that order;
# a Deployment starts the new pod first, and if that pod lands on another node
# it waits for the volume forever. The emptyDir path renders a different
# volumes block, so both storage modes are checked.
rolls() {
  local what="$1: a StatefulSet with RollingUpdate, no Deployment"; shift
  expect_render "$what" "$@" || return 0
  local workload
  workload="$(pick StatefulSet <<<"$out")"
  if [[ -n "$(pick Deployment <<<"$out")" ]]; then
    fail "$what: a Deployment is rendered"
  elif [[ -z "$workload" ]]; then
    fail "$what: no StatefulSet is rendered"
  elif ! grep -A1 '^  updateStrategy:' <<<"$workload" | grep -q 'type: RollingUpdate'; then
    fail "$what: updateStrategy is not RollingUpdate"
  else
    pass "$what"
  fi
}

rolls "claim per pod" --set persistence.enabled=true
rolls "emptyDir" --set persistence.enabled=false --set resources.limits.ephemeral-storage=30Gi

# The API server accepts a serviceName that matches no Service, and the pods
# then get no DNS records. The name must resolve to a Service the chart renders,
# and that Service must be headless.
#
# That Service shares the main Service's selector labels, which is what the
# ServiceMonitor matches on. A metrics port on it would make every pod two
# scrape targets and double every sum taken over them, so gRPC is all it lists.
if expect_render "serviceName resolves to a headless Service"; then
  governing="$(pick StatefulSet <<<"$out" | awk '$1 == "serviceName:" {print $2; exit}')"
  headless="$(pick Service "$governing" <<<"$out")"

  if [[ -z "$governing" ]]; then
    fail "serviceName resolves to a headless Service: the StatefulSet has no serviceName"
  elif [[ -z "$headless" ]]; then
    fail "serviceName resolves to a headless Service: nothing is called '$governing'"
  elif ! grep -qE '^  clusterIP: None( |$)' <<<"$headless"; then
    fail "serviceName resolves to a headless Service: '$governing' has a cluster IP"
  else
    pass "serviceName resolves to a headless Service"

    ports="$(awk '/^  ports:/ {on = 1} on && /^  [a-zA-Z]/ && !/^  ports:/ {on = 0} on' <<<"$headless")"
    names="$(grep -oE 'name: [a-z0-9-]+' <<<"$ports" | tr '\n' ' ')"
    if [[ "$names" == "name: grpc " ]]; then
      pass "the headless Service publishes gRPC and nothing else"
    else
      fail "the headless Service publishes gRPC and nothing else: its ports are '${names:-none}'"
    fi
  fi
fi

heading "a claim per replica"

object_storage=(--set config.registry.s3.bucket=plugins)

# Shared storage is not something to count on: many clusters offer no
# ReadWriteMany class at all, others only a network filesystem too slow to run
# plugin binaries from, and pods must not share a cache in any case. Each pod
# gets a ReadWriteOnce claim of its own from volumeClaimTemplates instead,
# under the volume name the container mounts.
if expect_render "three replicas get three claims from one template" "${object_storage[@]}" --set replicaCount=3; then
  workload="$(pick StatefulSet <<<"$out")"
  claims="$(sed -n '/^  volumeClaimTemplates:/,$p' <<<"$workload")"
  issues=""
  [[ -z "$(pick PersistentVolumeClaim <<<"$out")" ]] || issues+="; a standalone PersistentVolumeClaim is rendered"
  grep -qE '^  replicas: 3$' <<<"$workload" || issues+="; replicas is not 3"
  [[ -n "$claims" ]] || issues+="; there are no volumeClaimTemplates"
  grep -q 'name: plugins' <<<"$claims" || issues+="; no claim template is named plugins, the volume the container mounts"
  grep -A1 'accessModes:' <<<"$claims" | grep -qE -- '- ReadWriteOnce$' || issues+="; the claims are not ReadWriteOnce"
  ! grep -q 'persistentVolumeClaim:' <<<"$workload" || issues+="; the pod template mounts a claim by name"

  if [[ -z "$issues" ]]; then
    pass "three replicas get three claims from one template"
  else
    fail "three replicas get three claims from one template$issues"
  fi
fi

# A shared volume is where the corruption happens, and everything looks fine
# until two pods miss the same plugin at the same moment. Refused outright.
for shared in ReadWriteMany ReadOnlyMany; do
  expect_failure "persistence.accessMode=$shared is refused" "use ReadWriteOnce or ReadWriteOncePod" --set "persistence.accessMode=$shared"
done

if expect_render "ReadWriteOncePod is accepted and reaches the claims" --set persistence.accessMode=ReadWriteOncePod; then
  if grep -qE -- '- ReadWriteOncePod$' <<<"$(pick StatefulSet <<<"$out")"; then
    pass "ReadWriteOncePod is accepted and reaches the claims"
  else
    fail "ReadWriteOncePod is accepted and reaches the claims: the claim template asks for something else"
  fi
fi

# existingClaim belongs to the Deployment-based chart. Helm passes over values no
# template reads, so ignoring it would start an upgrade on a new, empty claim
# while the named one, without S3 the only copy of the plugins, sat unmounted.
expect_failure "persistence.existingClaim is refused rather than ignored" "persistence.existingClaim is no longer supported" --set persistence.existingClaim=mine

# Each pod beyond the first starts with an empty cache, and only object storage
# fills it. What counts is the most pods there can be: replicaCount, or the
# HPA's ceiling once autoscaling is on.
without_s3() {
  local what="$1"; shift
  expect_failure "$what without object storage is refused" "requires config.registry.s3.bucket" "$@"
}

without_s3 "two replicas on claims" --set replicaCount=2
without_s3 "two replicas on emptyDir" --set replicaCount=2 --set persistence.enabled=false --set resources.limits.ephemeral-storage=30Gi
without_s3 "an autoscaler allowed up to six replicas" --set autoscaling.enabled=true

if expect_render "an autoscaler capped at one replica needs no object storage" --set autoscaling.enabled=true --set autoscaling.minReplicas=1 --set autoscaling.maxReplicas=1; then
  pass "an autoscaler capped at one replica needs no object storage"
fi

expect_failure "a retention action other than Retain or Delete is refused" "accepts Retain or Delete" --set persistence.retentionPolicy.whenScaled=Keep

heading "autoscaling"

hpa_on=("${object_storage[@]}" --set autoscaling.enabled=true)

# An HPA with nothing to measure, bounds the wrong way round, or a utilisation
# target with no request to measure it against is accepted by the API server
# and then never scales. Each is refused at render time instead.
expect_failure "autoscaling with no target is refused" "autoscaling is enabled with no target" "${hpa_on[@]}" --set autoscaling.targetCPUUtilizationPercentage=null
expect_failure "minReplicas above maxReplicas is refused" "is below autoscaling.minReplicas" "${hpa_on[@]}" --set autoscaling.minReplicas=7
expect_failure "a CPU target without a CPU request is refused" "resources.requests.cpu" "${hpa_on[@]}" --set resources.requests.cpu=null

# With the HPA in charge, a replica count on the StatefulSet would be applied
# again by every helm upgrade, scaling back to replicaCount until the HPA
# noticed. The HPA has to point at the StatefulSet by name and carry the
# defaults from values.yaml.
if expect_render "the HPA, not the StatefulSet, holds the replica count" "${hpa_on[@]}"; then
  workload="$(pick StatefulSet <<<"$out")"
  hpa="$(pick HorizontalPodAutoscaler <<<"$out")"
  workload_name="$(awk '$1 == "name:" {print $2; exit}' <<<"$workload")"
  target="$(grep -A3 '^  scaleTargetRef:' <<<"$hpa")"
  what="the HPA, not the StatefulSet, holds the replica count"

  if [[ -z "$hpa" ]]; then
    fail "$what: no HorizontalPodAutoscaler is rendered"
  elif grep -qE '^  replicas:' <<<"$workload"; then
    fail "$what: the StatefulSet still sets replicas"
  elif ! grep -q 'kind: StatefulSet' <<<"$target" || ! grep -qE "name: ${workload_name}([,} ]|$)" <<<"$target"; then
    fail "$what: scaleTargetRef is not the StatefulSet ${workload_name}"$'\n'"$target"
  elif ! grep -qE '^  minReplicas: 2$' <<<"$hpa" || ! grep -qE '^  maxReplicas: 6$' <<<"$hpa"; then
    fail "$what: the bounds are not the values.yaml defaults, 2 and 6"
  elif ! grep -A3 '^  metrics:' <<<"$hpa" | grep 'name: cpu' | grep -q 'averageUtilization: 70'; then
    fail "$what: no CPU target at 70%"$'\n'"$(grep -A3 '^  metrics:' <<<"$hpa")"
  else
    pass "$what"
  fi
fi

heading "upgrading a 1.0.4 release with --reuse-values"

# --reuse-values gives the templates the previous release's values in place of
# this chart's defaults, so every key added since 1.0.4 is missing rather than
# defaulted, and a template that reads one carelessly stops the upgrade with a
# nil pointer. helm template has no --reuse-values; a copy of the chart whose
# values.yaml is the 1.0.4 one shows the templates what that upgrade would.
chart_1_0_4="$(mktemp -d -t easyp-chart-1.0.4.XXXXXX)"
cp -R "$CHART/." "$chart_1_0_4/"
cp "$CHART/tests/values-1.0.4.yaml" "$chart_1_0_4/values.yaml"

# on_1_0_4 CHECK ARGS...: run expect_render or expect_failure against that copy.
on_1_0_4() {
  local CHART="$chart_1_0_4"
  "$@"
}

if on_1_0_4 expect_render "1.0.4 values: one replica on a claim, no HPA, no retention field"; then
  workload="$(pick StatefulSet <<<"$out")"
  issues=""
  [[ -n "$workload" ]] || issues+="; no StatefulSet"
  grep -qE '^  replicas: 1$' <<<"$workload" || issues+="; replicas is not 1"
  grep -q '^  volumeClaimTemplates:' <<<"$workload" || issues+="; no claim template, though 1.0.4 had persistence on"
  [[ -z "$(pick HorizontalPodAutoscaler <<<"$out")" ]] || issues+="; an HPA nobody asked for"
  ! grep -q 'persistentVolumeClaimRetentionPolicy' <<<"$workload" || issues+="; a retention policy the 1.0.4 values never set"

  if [[ -z "$issues" ]]; then
    pass "1.0.4 values: one replica on a claim, no HPA, no retention field"
  else
    fail "1.0.4 values: one replica on a claim, no HPA, no retention field$issues"
  fi
fi

# Turning autoscaling on in the same upgrade brings the one key and none of its
# bounds. The refusal has to name what is missing, not render an HPA without it.
on_1_0_4 expect_failure "1.0.4 values plus autoscaling.enabled=true: the missing bounds are named" \
  "without autoscaling.minReplicas and autoscaling.maxReplicas" \
  --set autoscaling.enabled=true "${object_storage[@]}"

on_1_0_4 without_s3 "1.0.4 values with two replicas" --set replicaCount=2

# One retention key given and the other missing: the missing one must come out
# as Retain, which is also what Kubernetes would choose, never as an empty value
# the API server rejects.
if on_1_0_4 expect_render "1.0.4 values plus one retention key: the other is Retain" --set persistence.retentionPolicy.whenScaled=Delete; then
  policy="$(pick StatefulSet <<<"$out" | grep -A2 '^  persistentVolumeClaimRetentionPolicy:')"
  if grep -q 'whenDeleted: Retain' <<<"$policy" && grep -q 'whenScaled: Delete' <<<"$policy"; then
    pass "1.0.4 values plus one retention key: the other is Retain"
  else
    fail "1.0.4 values plus one retention key: the other is Retain: got '$(tr '\n' ' ' <<<"$policy")'"
  fi
fi

rm -rf "$chart_1_0_4"

echo
if [[ $failures -gt 0 ]]; then
  echo "$failures check(s) failed"
  exit 1
fi

echo "all checks passed"
