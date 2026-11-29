# Shell shared by up.sh and stress.sh, sourced from the repository's root. Every command names the
# kind-abom context, so your current kubectl context is left as it was.
# shellcheck shell=bash

cluster=abom
context=kind-$cluster
# shellcheck disable=SC2034 # read by the scripts that source this
here=infra/tests/kind

k() { kubectl --context "$context" "$@"; }
h() { helm --kube-context "$context" "$@"; }
apply() { k apply -f - >/dev/null; }

die() {
  echo "$(basename "$0"): $*" >&2
  exit 1
}

need() {
  local tool
  for tool in "$@"; do
    command -v "$tool" >/dev/null || die "$tool is not installed"
  done
}

# valid refuses a value that is not what its name says it is, before it reaches a manifest or a flag.
valid() {
  local name=$1 value=$2 pattern=$3
  [[ "$value" =~ $pattern ]] || die "$name is $value, which is not $4"
}

# rendered applies a manifest file with what jq's program sets in each object, so a value is never
# spliced into YAML by hand.
rendered() {
  local file=$1 program=$2
  shift 2
  k create --dry-run=client -o json -f "$file" |
    jq -s "$@" "{apiVersion: \"v1\", kind: \"List\", items: [.[] | if .kind == \"List\" then .items[] else . end | $program]}" |
    apply
}

# built builds the Dockerfile's target into an image tagged by its content, so the cluster rolls what
# changed and only that, loads it into the cluster, and sets tag to that tag.
built() {
  local name=$1 target=$2
  docker build -f infra/docker/Dockerfile ${target:+--target "$target"} -t "$name:build" .
  tag=dev-$(docker image inspect -f '{{.Id}}' "$name:build" | cut -d: -f2 | cut -c1-12)
  docker tag "$name:build" "$name:$tag"
  kind load docker-image "$name:$tag" --name "$cluster"
}
